package downloader

import (
	"context"
	"fmt"
	"sync"
)

// batchOutcome is how one entry of a track batch ended.
type batchOutcome int

const (
	notReached  batchOutcome = iota // cancelled before its turn
	fetched                         // downloaded now, or already on disk
	lookupError                     // the id could not be looked up
	notFound                        // the lookup found nothing to fetch
	failed                          // the track could not be prepared or downloaded
)

// batchResult is one entry's outcome and, unless fetched or notReached, why.
// The entry a spent daily budget stopped the batch at is notReached with the
// budget's error: see batchStopped.
type batchResult struct {
	outcome batchOutcome
	err     error
}

// batchStopped returns the daily budget's error if that is what ended the
// batch, nil otherwise.
func batchStopped(results []batchResult) error {
	for _, r := range results {
		if r.outcome == notReached && isOverBudget(r.err) {
			return r.err
		}
	}
	return nil
}

// downloadTrackBatch downloads n loose tracks into baseDir through the same
// two-stage pipeline as an album: one resolver goroutine looks up each id
// (idAt) and prepares its track in order, and d.Opts.Workers goroutines
// download. It returns one result per entry, in entry order.
//
// Playlists and CSV imports went one track at a time — --workers did not
// apply to them. The resolver stays single so that everything before the
// bytes stays sequential: two tracks of one album share a cover, and the
// cover must be on disk before either is tagged.
//
// idAt returns "" with no error when there is nothing to fetch for entry i.
// asks says that idAt asks Qobuz for the id (a CSV row is searched for): an
// entry then owes the pause after it even when nothing else is asked for it.
func (d *Downloader) downloadTrackBatch(ctx context.Context, n int, idAt func(ctx context.Context, i int) (string, error), asks bool, baseDir string) []batchResult {
	results := make([]batchResult, n)
	workers := max(1, d.Opts.Workers)

	p := d.newProgress(ctx)
	restore := d.withBars(p)
	defer restore()

	type readyTrack struct {
		i int
		t *looseTrack
	}
	ready := make(chan readyTrack, workers)

	// A track listed twice is fetched once. One at a time, the second found
	// the first already on disk; in the pool both were prepared before either
	// had finished, and the same track was downloaded once per mention. first
	// and repeats belong to the resolver until it closes ready.
	first := map[string]int{} // track id → the entry that fetches it
	repeats := map[int]int{}  // entry → the earlier entry with the same track

	// Each entry's result is written by exactly one goroutine — the resolver
	// or the worker it handed the entry to — and read after both are done.
	go func() {
		defer close(ready)
		for i := range n {
			if ctx.Err() != nil {
				return
			}
			// With a delay set: the entry before is over, and so is the
			// pause after it. The worker finishes an entry handed to it;
			// one that ends here is finished here.
			if d.pace.start(ctx, "") != nil {
				return
			}
			id, err := idAt(ctx, i)
			if ctx.Err() != nil {
				d.pace.release()
				return
			}
			if err == nil && id == "" {
				results[i] = batchResult{outcome: notFound}
				d.pace.finish()
				continue
			}
			if err != nil {
				results[i] = batchResult{lookupError, err}
				d.pace.finish()
				if isBlocked(err) {
					return // the entries left stay notReached
				}
				continue
			}
			if j, seen := first[id]; seen {
				repeats[i] = j
				fmt.Fprintf(d.termOut(), "\033[90mTrack %s is listed more than once, fetching it once\033[0m\n", id)
				d.pace.release() // nothing was asked for it: no pause
				continue
			}
			first[id] = i
			// Already downloaded, and the DB knows where: no link, no metadata.
			if d.skipKnownTrack(id, baseDir) {
				results[i] = batchResult{outcome: fetched}
				if asks {
					d.pace.finish()
				} else {
					d.pace.release()
				}
				continue
			}
			t, err := d.prepareTrack(ctx, id, baseDir, i+1)
			if ctx.Err() != nil {
				d.pace.release()
				return // stopping is not a failure to report
			}
			switch {
			case isOverBudget(err):
				// Not a failure of this entry: it was not reached, and the
				// cause is kept for whoever ends the run.
				results[i] = batchResult{notReached, err}
				d.pace.release()
				return
			case isBlocked(err):
				results[i] = batchResult{failed, err}
				d.pace.release()
				return // the entries left stay notReached
			case err != nil:
				results[i] = batchResult{failed, err}
				d.pace.finish()
				continue
			case t == nil:
				// Already downloaded, or a dry run: its link was asked for.
				results[i] = batchResult{outcome: fetched}
				d.pace.finish()
				continue
			}
			select {
			case ready <- readyTrack{i, t}:
			case <-ctx.Done():
				d.pace.release()
				return
			}
		}
	}()

	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for r := range ready {
				if ctx.Err() != nil {
					d.pace.release()
					continue
				}
				switch err := d.fetchTrack(ctx, r.t, p); {
				case ctx.Err() != nil:
					// stopped: left notReached
				case err != nil:
					results[r.i] = batchResult{failed, err}
				default:
					results[r.i] = batchResult{outcome: fetched}
				}
				d.pace.finish()
			}
		})
	}
	wg.Wait()
	if p != nil {
		p.Wait()
	}
	// A repeat ends as its track did: fetched, failed, or never reached.
	for i, j := range repeats {
		results[i] = results[j]
	}
	return results
}
