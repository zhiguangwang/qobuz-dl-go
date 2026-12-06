package downloader

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// pacedEvents runs fn against a Downloader with a delay set and returns what
// reached Qobuz, in order, one letter each: A album/get, L track/getFileUrl,
// T track/get, S track/search, D an audio file, and s for a pause — which the test does not
// sit through, it only notes that it was asked for and how long.
func pacedEvents(t *testing.T, tracks int, tweak func(*Options), fn func(*Downloader, string)) (string, []time.Duration) {
	t.Helper()
	const delay = 10 * time.Second
	q := newFakeQobuz(t, benchTracks(tracks))
	d, dir := newTestDownloader(t, q, func(o *Options) {
		o.Delay = delay
		o.Workers = 3 // asked for, and overruled
		o.NoCover = true
		if tweak != nil {
			tweak(o)
		}
	})
	if d.Opts.Workers != 1 {
		t.Errorf("Workers = %d with a delay set, want 1", d.Opts.Workers)
	}
	var pauses []time.Duration
	d.pace.sleep = func(ctx context.Context, wait time.Duration) error {
		q.record("pause")
		q.mu.Lock()
		pauses = append(pauses, wait)
		q.mu.Unlock()
		return ctx.Err()
	}
	fn(d, dir)

	q.mu.Lock()
	defer q.mu.Unlock()
	var sb strings.Builder
	for _, u := range q.seenURLs {
		switch {
		case u == "pause":
			sb.WriteString(" s ")
		case strings.HasSuffix(u, "/album/get"):
			sb.WriteByte('A')
		case strings.HasSuffix(u, "/track/getFileUrl"):
			sb.WriteByte('L')
		case strings.HasSuffix(u, "/track/get"):
			sb.WriteByte('T')
		case strings.HasSuffix(u, "/track/search"):
			sb.WriteByte('S')
		case strings.HasPrefix(u, "/audio/"):
			sb.WriteByte('D')
		}
	}
	if peak := q.peakFlight.Load(); peak > 1 {
		t.Errorf("%d audio files were being served at once, want one at a time", peak)
	}
	for _, p := range pauses {
		// The clock runs between the draw and the wait, so only the top is exact.
		if p > delay*3/2 || p < delay/2-time.Second {
			t.Errorf("paused %v, want between %v and %v", p, delay/2, delay*3/2)
		}
	}
	return strings.TrimSpace(sb.String()), pauses
}

// TestIntegration_DelayBetweenTracks checks where the pauses of --delay
// fall: after a track is over and before the next one's first request, so
// that no link is asked for ahead of its download; before the next album;
// and after a track that asked for its link and then downloaded nothing.
func TestIntegration_DelayBetweenTracks(t *testing.T) {
	playlist := func(n int) []map[string]interface{} {
		items := make([]interface{}, n)
		for i := range items {
			items[i] = map[string]interface{}{"id": float64(101 + i)}
		}
		return []map[string]interface{}{{"name": "P", "tracks": map[string]interface{}{"items": items}}}
	}
	albums := []map[string]interface{}{{"name": "Artist", "albums": map[string]interface{}{"items": []interface{}{
		map[string]interface{}{"id": "alb1"}, map[string]interface{}{"id": "alb1"},
	}}}}
	withDB := func(o *Options) {
		o.NoDB, o.DBPath, o.NoM3U = false, filepath.Join(t.TempDir(), "downloads.db"), true
	}
	cases := []struct {
		name  string
		tweak func(*Options)
		run   func(*testing.T, *Downloader, string)
		want  string
	}{
		{"album", nil, func(t *testing.T, d *Downloader, dir string) {
			if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
				t.Fatal(err)
			}
		}, "ALD s LD s LD"},
		// The second time round every track is on disk: its link is asked
		// for and nothing is downloaded, and the pause is owed all the same.
		{"two albums", nil, func(t *testing.T, d *Downloader, dir string) {
			if err := d.downloadAlbumCollection(context.Background(), albums, "albums", "discography", false); err != nil {
				t.Fatal(err)
			}
		}, "ALD s LD s LD s AL s L s L"},
		{"playlist", nil, func(t *testing.T, d *Downloader, dir string) {
			if err := d.downloadPlaylist(context.Background(), playlist(3)); err != nil {
				t.Fatal(err)
			}
		}, "LTD s LTD s LTD"},
		{"single tracks", nil, func(t *testing.T, d *Downloader, dir string) {
			for _, id := range []string{"101", "102"} {
				if err := d.downloadTrackByID(context.Background(), id, dir); err != nil {
					t.Fatal(err)
				}
			}
		}, "LTD s LTD"},
		{"dry run", func(o *Options) { o.DryRun = true }, func(t *testing.T, d *Downloader, dir string) {
			captureStdout(t, func() {
				if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
					t.Error(err)
				}
			})
		}, "AL s L s L"},
		{"metadata only", func(o *Options) { o.MetaOnly = true }, func(t *testing.T, d *Downloader, dir string) {
			if err := d.downloadAlbumCollection(context.Background(), albums, "albums", "discography", false); err != nil {
				t.Fatal(err)
			}
		}, "AL s AL"},
		// With a DB, what is on disk is found with nothing asked of Qobuz,
		// and what asks nothing owes no pause: the album's own album/get
		// comes after the pause the last track left, and so does the first
		// entry of a playlist run again; the entries after it wait for
		// nothing.
		{"album again", withDB, func(t *testing.T, d *Downloader, dir string) {
			for range 2 {
				if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
					t.Fatal(err)
				}
			}
		}, "ALD s LD s LD s A"},
		{"playlist again", withDB, func(t *testing.T, d *Downloader, dir string) {
			for range 2 {
				if err := d.downloadPlaylist(context.Background(), playlist(3)); err != nil {
					t.Fatal(err)
				}
			}
		}, "LTD s LTD s LTD s"},
		{"single track again", withDB, func(t *testing.T, d *Downloader, dir string) {
			for range 3 {
				if err := d.downloadTrackByID(context.Background(), "101", dir); err != nil {
					t.Fatal(err)
				}
			}
		}, "LTD"},
		// A csv row is searched for before it is known to be on disk: that
		// is a request, and the rows stay spaced.
		{"csv again", withDB, func(t *testing.T, d *Downloader, dir string) {
			csv := writeCSV(t, "Track name,Artist name\nSong 1,A\nSong 2,A\n")
			for range 2 {
				if failed, err := d.DownloadCSV(context.Background(), csv, ""); err != nil || failed != 0 {
					t.Fatalf("DownloadCSV = %d, %v", failed, err)
				}
			}
		}, "SLTD s SLTD s S s S"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, _ := pacedEvents(t, 3, c.tweak, func(d *Downloader, dir string) { c.run(t, d, dir) })
			if got != c.want {
				t.Errorf("requests and pauses:\n got %s\nwant %s", got, c.want)
			}
		})
	}
}

// TestIntegration_NoDelayNoPause: without a delay there is no pacer at all.
func TestIntegration_NoDelayNoPause(t *testing.T) {
	q := newFakeQobuz(t, benchTracks(3))
	d, dir := newTestDownloader(t, q, nil)
	if d.pace != nil || d.Opts.Workers != 3 {
		t.Fatalf("pace = %v, Workers = %d; want none and 3", d.pace, d.Opts.Workers)
	}
	if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
		t.Fatal(err)
	}
}

// TestIntegration_DelayStopsOnCancel: a run stopped during a pause ends
// there, and a later album is not left waiting for the track cut short.
func TestIntegration_DelayStopsOnCancel(t *testing.T) {
	q := newFakeQobuz(t, benchTracks(3))
	d, dir := newTestDownloader(t, q, func(o *Options) { o.Delay = time.Hour; o.NoCover = true })
	ctx, cancel := context.WithCancel(context.Background())
	d.pace.sleep = func(ctx context.Context, _ time.Duration) error {
		cancel()
		return ctx.Err()
	}
	if err := d.downloadAlbum(ctx, "alb1", dir); err != context.Canceled {
		t.Fatalf("downloadAlbum = %v, want context.Canceled", err)
	}
	if n := q.fileHits.Load(); n != 1 {
		t.Errorf("served %d audio files, want 1: the pause after it was cut", n)
	}
	select {
	case d.pace.slot <- struct{}{}:
	default:
		t.Error("the pacer's slot is still held after the run stopped")
	}
}

func TestJitterDelay(t *testing.T) {
	const delay = 10 * time.Second
	var low, high bool
	for range 10000 {
		got := jitterDelay(delay)
		if got < delay/2 || got >= delay*3/2 {
			t.Fatalf("jitterDelay(%v) = %v, want within [%v, %v)", delay, got, delay/2, delay*3/2)
		}
		low = low || got < delay*3/4
		high = high || got > delay*5/4
	}
	if !low || !high {
		t.Errorf("10000 draws never reached both ends of the range (low %v, high %v)", low, high)
	}
}

// TestIntegration_WaitNamesTheTrackWaiting: during each pause of an album
// the pacer says which track is waiting, and it is the one whose link is
// asked for next. That is what puts the countdown on the right bar.
func TestIntegration_WaitNamesTheTrackWaiting(t *testing.T) {
	q := newFakeQobuz(t, benchTracks(3))
	d, dir := newTestDownloader(t, q, func(o *Options) { o.Delay = 10 * time.Second; o.NoCover = true })
	var waiting []string
	d.pace.sleep = func(ctx context.Context, _ time.Duration) error {
		for _, id := range []string{"101", "102", "103", ""} {
			if d.pace.remaining(id) > 0 {
				waiting = append(waiting, id)
			}
		}
		return nil
	}
	if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(waiting, ","); got != "102,103" {
		t.Errorf("tracks waiting during the pauses = %q, want 102,103", got)
	}
	if left := d.pace.remaining("103"); left != 0 {
		t.Errorf("after the run track 103 still waits %v", left)
	}
}

func TestCountdown(t *testing.T) {
	for left, want := range map[time.Duration]int{
		1: 1, time.Second: 1, time.Second + 1: 2, 4500 * time.Millisecond: 5, 0: 0,
	} {
		if got := countdown(left); got != want {
			t.Errorf("countdown(%v) = %d, want %d", left, got, want)
		}
	}
}
