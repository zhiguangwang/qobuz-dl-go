package downloader

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhiguangwang/qobuz-dl-go/v2/internal/ledger"
)

// budgeted is a Downloader wired as the CLI wires it: every track request
// goes into a ledger, and the ledger is asked before each track whether
// limit requests were already made. It shares knownRun's directory and DB,
// so that a second run finds what the first left.
func (k *knownRun) budgeted(limit int, tweak func(*Options)) (*Downloader, *ledger.Ledger) {
	k.t.Helper()
	l, err := ledger.Open(filepath.Join(k.t.TempDir(), ledger.FileName))
	if err != nil {
		k.t.Fatal(err)
	}
	d, _ := newTestDownloader(k.t, k.q, func(o *Options) {
		o.Directory, o.NoDB, o.DBPath, o.NoCover, o.NoM3U = k.dir, false, k.dbPath, true, true
		o.Budget = func() error { return l.Check(limit) }
		if tweak != nil {
			tweak(o)
		}
	})
	d.Client.OnFileURL = l.Record
	return d, l
}

func wantOverBudget(t *testing.T, err error) {
	t.Helper()
	if !isOverBudget(err) {
		t.Errorf("err = %v, want the daily budget's", err)
	}
}

// TestIntegration_DailyBudget: once as many track requests as the budget
// allows were made, no further track is started, in any flow; what was
// started is finished; nothing counts as failed; and the next run, with room
// again, asks only for what is missing.
func TestIntegration_DailyBudget(t *testing.T) {
	ctx := context.Background()
	album := func(d *Downloader) error { return d.downloadAlbum(ctx, "alb1", d.Opts.Directory) }
	playlist := func(d *Downloader) error { return d.downloadPlaylist(ctx, playlistOf(101, 102, 103)) }

	t.Run("album", func(t *testing.T) {
		k := newKnownRun(t)
		d, l := k.budgeted(2, nil)
		var err error
		out := captureStdout(t, func() { err = album(d) })
		wantOverBudget(t, err)
		if got := trackFiles(t, k.dir); len(got) != 2 {
			t.Errorf("files = %v, want the first two tracks", got)
		}
		if got := k.q.count("/track/getFileUrl"); got != 2 || l.Used() != 2 {
			t.Errorf("%d links asked for, %d in the ledger; want 2 and 2", got, l.Used())
		}
		// Stopped, like a Ctrl+C: neither done nor missing tracks.
		for _, word := range []string{"Completed", "INCOMPLETE", "failed", "Skipping"} {
			if strings.Contains(out, word) {
				t.Errorf("a stopped album says %q:\n%s", word, out)
			}
		}

		// The next day: one request to name the folder again, one for the
		// track that is missing, and the album is whole.
		d, l = k.budgeted(2, nil)
		out = captureStdout(t, func() { err = album(d) })
		if err != nil || !strings.Contains(out, "Completed") {
			t.Errorf("second run: %v\n%s", err, out)
		}
		if got := trackFiles(t, k.dir); len(got) != 3 || l.Used() != 2 {
			t.Errorf("after the second run: files %v, %d requests; want 3 files, 2 requests", got, l.Used())
		}
	})

	t.Run("a track that was started is finished", func(t *testing.T) {
		k := newKnownRun(t)
		k.q.onlyQuality = 6 // every track needs a second request, below the quality asked for
		d, l := k.budgeted(1, func(o *Options) { o.QualityFallback = true })
		var err error
		captureStdout(t, func() { err = album(d) })
		wantOverBudget(t, err)
		if got := trackFiles(t, k.dir); len(got) != 1 {
			t.Errorf("files = %v, want the first track: its fallback goes out whatever the count", got)
		}
		if l.Used() < 2 {
			t.Errorf("%d requests in the ledger, want the fallback's counted too", l.Used())
		}
	})

	t.Run("what is on disk is not held back", func(t *testing.T) {
		k := newKnownRun(t)
		k.run(nil, album)
		d, l := k.budgeted(1, nil)
		l.Record("999", 27) // spent before the run starts
		var err error
		out := captureStdout(t, func() { err = album(d) })
		if err != nil || !strings.Contains(out, "Completed") || l.Used() != 1 {
			t.Errorf("an album wholly on disk under a spent budget: %v, %d requests\n%s", err, l.Used(), out)
		}
	})

	t.Run("nothing is written for an album that cannot start", func(t *testing.T) {
		k := newKnownRun(t)
		d, l := k.budgeted(1, nil)
		l.Record("999", 27)
		var err error
		captureStdout(t, func() { err = album(d) })
		wantOverBudget(t, err)
		// Not even a folder: it would be named after a format nobody was told.
		if got := relFiles(t, k.dir); len(got) != 0 {
			t.Errorf("files = %v, want none", got)
		}
		if l.Used() != 1 {
			t.Errorf("%d requests, want none beyond the one already there", l.Used())
		}
	})

	t.Run("metadata only", func(t *testing.T) {
		k := newKnownRun(t)
		d, l := k.budgeted(1, func(o *Options) { o.MetaOnly = true })
		l.Record("999", 27)
		var err error
		captureStdout(t, func() { err = album(d) })
		wantOverBudget(t, err)
		if got := relFiles(t, k.dir); len(got) != 0 {
			t.Errorf("files = %v, want none", got)
		}
	})

	t.Run("discography", func(t *testing.T) {
		k := newKnownRun(t)
		d, _ := k.budgeted(2, nil)
		albums := []map[string]interface{}{{"name": "Artist", "albums": map[string]interface{}{"items": []interface{}{
			map[string]interface{}{"id": "alb1"}, map[string]interface{}{"id": "alb2"}, map[string]interface{}{"id": "alb3"},
		}}}}
		var err error
		captureStdout(t, func() { err = d.downloadAlbumCollection(ctx, albums, "albums", "discography", false) })
		wantOverBudget(t, err)
		if got := k.q.count("/album/get"); got != 1 {
			t.Errorf("%d albums asked about, want 1: the ones after the stop are not started", got)
		}
	})

	t.Run("playlist", func(t *testing.T) {
		k := newKnownRun(t)
		d, _ := k.budgeted(2, func(o *Options) { o.Workers = 1 })
		var err error
		out := captureStdout(t, func() { err = playlist(d) })
		wantOverBudget(t, err)
		if got := trackFiles(t, k.dir); len(got) != 2 {
			t.Errorf("files = %v, want two tracks", got)
		}
		if got := k.q.count("/track/get"); got != 2 {
			t.Errorf("%d tracks looked up, want 2: the third was not started", got)
		}
		if strings.Contains(out, "failed") || strings.Contains(out, "Error") {
			t.Errorf("a stopped playlist reports a failure:\n%s", out)
		}

		// The next day the two on disk cost nothing, and the third fits.
		d, l := k.budgeted(1, nil)
		captureStdout(t, func() { err = playlist(d) })
		if got := trackFiles(t, k.dir); err != nil || len(got) != 3 || l.Used() != 1 {
			t.Errorf("second run: %v, files %v, %d requests; want all three for one request", err, got, l.Used())
		}
	})

	t.Run("csv", func(t *testing.T) {
		k := newKnownRun(t)
		k.q = newFakeQobuz(t, benchTracks(3))
		d, _ := k.budgeted(2, func(o *Options) { o.Workers = 1 })
		csv := writeCSV(t, "Track name,Artist name\nSong 1,A\nSong 2,A\nSong 3,A\n")
		report := filepath.Join(t.TempDir(), "failed.csv")
		var failed int
		var err error
		out := captureStdout(t, func() { failed, err = d.DownloadCSV(ctx, csv, report) })
		wantOverBudget(t, err)
		// The row that was not reached did not fail: it is in no report.
		if _, serr := os.Stat(report); failed != 0 || !os.IsNotExist(serr) {
			t.Errorf("%d rows reported as failed (report: %v), want none", failed, serr)
		}
		if !strings.Contains(out, "Stopped after 2/3 rows") {
			t.Errorf("the output does not say where it stopped:\n%s", out)
		}
	})

	t.Run("urls", func(t *testing.T) {
		k := newKnownRun(t)
		d, _ := k.budgeted(2, nil)
		urls := []string{
			"https://open.qobuz.com/track/101", "https://open.qobuz.com/track/102",
			"https://open.qobuz.com/track/103", "https://open.qobuz.com/album/alb1",
		}
		var err error
		out := captureStdout(t, func() { err = d.DownloadURLs(ctx, urls) })
		wantOverBudget(t, err)
		if got := k.q.count("/album/get"); got != 0 {
			t.Errorf("the URL after the stop was started: %d album/get", got)
		}
		if n := strings.Count(out, "daily budget reached"); n != 1 || strings.Contains(out, "Error") {
			t.Errorf("want the stop said once, and not as an error (said %d times):\n%s", n, out)
		}
	})

	t.Run("dry run", func(t *testing.T) {
		k := newKnownRun(t)
		d, l := k.budgeted(2, func(o *Options) { o.DryRun = true })
		var err error
		out := captureStdout(t, func() { err = album(d) })
		wantOverBudget(t, err)
		if l.Used() != 2 {
			t.Errorf("%d requests in a dry run with a budget of 2", l.Used())
		}
		if strings.Contains(out, "fail") {
			t.Errorf("the plan lists the track it did not reach as one that fails:\n%s", out)
		}
	})

	t.Run("dry run of loose tracks", func(t *testing.T) {
		k := newKnownRun(t)
		k.q = newFakeQobuz(t, benchTracks(3))
		d, _ := k.budgeted(2, func(o *Options) { o.DryRun, o.Workers = true, 1 })
		csv := writeCSV(t, "Track name,Artist name\nSong 1,A\nSong 2,A\nSong 3,A\n")
		var err error
		out := captureStdout(t, func() { _, err = d.DownloadCSV(ctx, csv, "") })
		wantOverBudget(t, err)
		// The row it did not reach is not a track Qobuz does not serve.
		if !strings.Contains(out, "2 to download") || !strings.Contains(out, "0 unavailable") {
			t.Errorf("want 2 to download and none unavailable:\n%s", out)
		}
	})

	// The track the budget stops gives back its turn: with a delay set, a
	// later album must not wait for ever for a track that never started.
	t.Run("with a delay", func(t *testing.T) {
		k := newKnownRun(t)
		d, _ := k.budgeted(2, func(o *Options) { o.Delay = time.Second })
		d.pace.sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
		captureStdout(t, func() {
			done := make(chan error, 1)
			go func() {
				// Each stopped flow twice: the second waits for the turn
				// the first was given.
				for range 2 {
					album(d) //nolint:errcheck
				}
				for range 2 {
					playlist(d) //nolint:errcheck
				}
				done <- d.downloadTrackByID(ctx, "103", k.dir)
			}()
			select {
			case err := <-done:
				wantOverBudget(t, err)
			case <-time.After(10 * time.Second):
				t.Error("the run after a budget stop never came back: a turn was not given up")
			}
		})
	})
}

// A budget error is told apart from a blocked account, and both stop a run.
func TestStopsRun(t *testing.T) {
	spent := &ledger.BudgetError{Used: 3, Limit: 3}
	wrapped := errors.Join(errors.New("track 1: no"), spent)
	if !isOverBudget(wrapped) || isBlocked(wrapped) || !stopsRun(wrapped) {
		t.Errorf("a spent budget: isOverBudget %v, isBlocked %v, stopsRun %v", isOverBudget(wrapped), isBlocked(wrapped), stopsRun(wrapped))
	}
	if plain := errors.New("HTTP 500"); isOverBudget(plain) || stopsRun(plain) {
		t.Error("any error stops the run")
	}
}
