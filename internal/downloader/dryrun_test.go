package downloader

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
)

var (
	reANSI    = regexp.MustCompile(`\x1b\[[0-9;]*m`)
	reDryFile = regexp.MustCompile(`(?m)^\[dry-run\]\s+(?:write|fetch)\s+(.+)$`)
)

// plannedFiles returns the files a dry run's output says it would write,
// relative to root and slash-separated, like relFiles.
func plannedFiles(t *testing.T, out, root string) []string {
	t.Helper()
	var files []string
	for _, m := range reDryFile.FindAllStringSubmatch(reANSI.ReplaceAllString(out, ""), -1) {
		rel, err := filepath.Rel(root, m[1])
		if err != nil {
			t.Fatalf("planned path %q is not under %q", m[1], root)
		}
		files = append(files, filepath.ToSlash(rel))
	}
	sort.Strings(files)
	return files
}

func twoDiscTracks() []fakeTrack {
	return []fakeTrack{
		{ID: 101, Title: "Café", Number: 1, MediaNumber: 1, Performer: "Test Artist"},
		{ID: 102, Title: "Second Song", Number: 1, MediaNumber: 2, Performer: "Test Artist"},
	}
}

func playlistOf(ids ...int) []map[string]interface{} {
	items := make([]interface{}, len(ids))
	for i, id := range ids {
		items[i] = map[string]interface{}{"id": float64(id)}
	}
	return []map[string]interface{}{{"name": "P", "tracks": map[string]interface{}{"items": items}}}
}

// TestIntegration_DryRunPlanIsWhatARunWrites is the point of a dry run: the
// files it announces are the files the same run then leaves on disk, no more
// and no fewer — and getting there costs no audio, no cover, and no change
// to the disk, the download directory and the DB included.
func TestIntegration_DryRunPlanIsWhatARunWrites(t *testing.T) {
	twoDiscs := twoDiscTracks()
	cases := []struct {
		name   string
		tracks []fakeTrack
		tweak  func(*Options)
		run    func(*Downloader) error
	}{
		{"album", threeTracks(), nil, func(d *Downloader) error {
			return d.DownloadURLs(context.Background(), []string{"https://open.qobuz.com/album/alb1"})
		}},
		{"multi-disc album", twoDiscs, nil, func(d *Downloader) error {
			return d.DownloadURLs(context.Background(), []string{"https://open.qobuz.com/album/alb1"})
		}},
		{"subfolders in track format", threeTracks(), func(o *Options) { o.TrackFormat = "{artist}/{tracknumber}. {tracktitle}" }, func(d *Downloader) error {
			return d.DownloadURLs(context.Background(), []string{"https://open.qobuz.com/album/alb1"})
		}},
		{"mp3", threeTracks(), func(o *Options) { o.Quality = 5 }, func(d *Downloader) error {
			return d.DownloadURLs(context.Background(), []string{"https://open.qobuz.com/album/alb1"})
		}},
		{"album.json only", threeTracks(), func(o *Options) { o.MetaOnly = true }, func(d *Downloader) error {
			return d.DownloadURLs(context.Background(), []string{"https://open.qobuz.com/album/alb1"})
		}},
		{"album.json only, no folder", threeTracks(), func(o *Options) { o.MetaOnly, o.NoFolder = true, true }, func(d *Downloader) error {
			return d.DownloadURLs(context.Background(), []string{"https://open.qobuz.com/album/alb1"})
		}},
		{"single track", threeTracks(), nil, func(d *Downloader) error {
			return d.DownloadURLs(context.Background(), []string{"https://open.qobuz.com/track/102"})
		}},
		{"playlist", threeTracks(), nil, func(d *Downloader) error {
			defer d.finishDryRun() // HandleURL would fetch the pages first; DownloadURLs does this
			return d.downloadPlaylist(context.Background(), playlistOf(101, 102, 103))
		}},
		{"csv", threeTracks(), nil, func(d *Downloader) error {
			_, err := d.DownloadCSV(context.Background(), writeCSV(t, "Track name,Artist name\nFirst Song,A\nThird Song,A\n"), "")
			return err
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := newFakeQobuz(t, c.tracks)
			q.description = "<p>Recorded in a living room, one song a day.</p>"
			root := filepath.Join(t.TempDir(), "library") // does not exist yet
			db := filepath.Join(t.TempDir(), "downloads.db")
			opts := func(dry bool) func(*Options) {
				return func(o *Options) {
					o.Directory, o.NoDB, o.DBPath, o.DryRun = root, false, db, dry
					if c.tweak != nil {
						c.tweak(o)
					}
				}
			}

			d, _ := newTestDownloader(t, q, opts(true))
			var err error
			out := captureStdout(t, func() { err = c.run(d) })
			if err != nil {
				t.Fatalf("dry run: %v\n%s", err, out)
			}
			if got := q.fileHits.Load(); got != 0 {
				t.Errorf("the dry run downloaded %d audio files", got)
			}
			if got := q.count("/img/cover.jpg"); got != 0 {
				t.Errorf("the dry run fetched the cover %d times", got)
			}
			for _, p := range []string{root, db} {
				if _, err := os.Stat(p); err == nil {
					t.Errorf("the dry run created %s", p)
				}
			}
			planned := plannedFiles(t, out, root)
			if len(planned) == 0 {
				t.Fatalf("the dry run planned no files:\n%s", out)
			}

			d, _ = newTestDownloader(t, q, opts(false))
			captureStdout(t, func() { err = c.run(d) })
			if err != nil {
				t.Fatalf("real run: %v", err)
			}
			if written := relFiles(t, root); !slices.Equal(planned, written) {
				t.Errorf("planned:\n  %s\nwritten:\n  %s\noutput:\n%s",
					strings.Join(planned, "\n  "), strings.Join(written, "\n  "), out)
			}

			// With everything there, a second dry run has nothing left to do.
			d, _ = newTestDownloader(t, q, opts(true))
			out = captureStdout(t, func() { err = c.run(d) })
			again := plannedFiles(t, out, root)
			if err != nil || len(again) > 1 { // a playlist rewrites its M3U, an album its album.json
				t.Errorf("after a real run the dry run still plans %v (err %v)", again, err)
			}
			// album.json is the one file a run writes again.
			isAlbumJSON := func(f string) bool { return strings.HasSuffix(f, "/"+albumFile) }
			if slices.ContainsFunc(planned, isAlbumJSON) && !slices.ContainsFunc(again, isAlbumJSON) {
				t.Errorf("the second dry run does not plan to replace %s: %v", albumFile, again)
			}
			if !strings.Contains(out, "0 to download") {
				t.Errorf("summary does not say 0 to download:\n%s", out)
			}
		})
	}
}

// TestIntegration_DryRunReports covers what the plan says beyond file names.
func TestIntegration_DryRunReports(t *testing.T) {
	sameTitle := []fakeTrack{
		{ID: 101, Title: "Intro", Number: 1, Performer: "Test Artist"},
		{ID: 102, Title: "Intro", Number: 2, Performer: "Test Artist"},
	}
	cases := []struct {
		name   string
		tracks []fakeTrack
		setup  func(*fakeQobuz)
		tweak  func(*Options)
		want   []string
	}{
		{"tags and format of each track", threeTracks(), nil, nil, []string{
			"track     02. Second Song · id 102 · FLAC 24 bit / 96 kHz",
			"tag     TITLE=Second Song",
			"tag     ALBUM=Test Album",
			"tag     TRACKNUMBER=2",
			"3 to download, 0 already there, 0 unavailable, 0 name clashes",
			"1 folders to create, 1 other files to fetch",
		}},
		{"mp3 tags", threeTracks(), nil, func(o *Options) { o.Quality = 5 }, []string{
			"MP3 320 kbps", "/1. First Song.mp3", "tag     TIT2=First Song",
		}},
		{"a track without a link", threeTracks(), func(q *fakeQobuz) { q.noFileURLFor[102] = true }, nil, []string{
			"fail    at 7 - 24 bit, <96kHz", "2 to download, 0 already there, 1 unavailable",
		}},
		// Issue #23: the real run saves one of the two and says nothing.
		{"two tracks with one name", sameTitle, nil, func(o *Options) { o.TrackFormat = "{tracktitle}" }, []string{
			"clash", "track 101 already has this name", "1 to download, 0 already there, 0 unavailable, 1 name clashes",
		}},
		{"embedded art", threeTracks(), nil, func(o *Options) { o.EmbedArt = true }, []string{"embed   cover art"}},
		// The one cover of a multi-disc album sits above its "Disc N" folders.
		{"embedded art on a multi-disc album", twoDiscTracks(), nil, func(o *Options) { o.EmbedArt = true }, []string{
			"embed   cover art\n[dry-run] mkdir", "Disc 2", "embed   cover art\n[dry-run] summary",
		}},
		// With the original as cover.jpg, the tracks embed the 600 px one.
		{"embedded art beside an original cover", threeTracks(), func(q *fakeQobuz) { q.sizedCover = true },
			func(o *Options) { o.EmbedArt, o.OGCover = true, true }, []string{"cover_org.jpg", "embed   cover art (600 px, not cover.jpg)"}},
		{"embedded art without a cover", threeTracks(), nil, func(o *Options) { o.EmbedArt, o.NoCover = true, true }, []string{"embed   nothing"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := newFakeQobuz(t, c.tracks)
			if c.setup != nil {
				c.setup(q)
			}
			d, _ := newTestDownloader(t, q, func(o *Options) {
				o.DryRun = true
				if c.tweak != nil {
					c.tweak(o)
				}
			})
			out := reANSI.ReplaceAllString(captureStdout(t, func() {
				d.DownloadURLs(context.Background(), []string{"https://open.qobuz.com/album/alb1"}) //nolint:errcheck
			}), "")
			for _, w := range c.want {
				if !strings.Contains(out, w) {
					t.Errorf("output lacks %q:\n%s", w, out)
				}
			}
		})
	}
}

// A loose track already downloaded is skipped before its cover is looked at,
// so the plan must not announce a cover the run will not fetch.
func TestIntegration_DryRunSkipsWhatALooseTrackSkips(t *testing.T) {
	q := newFakeQobuz(t, threeTracks())
	root := t.TempDir()
	db := filepath.Join(t.TempDir(), "downloads.db")
	run := func(dry bool) (string, []string) {
		d, _ := newTestDownloader(t, q, func(o *Options) { o.Directory, o.NoDB, o.DBPath, o.DryRun = root, false, db, dry })
		out := captureStdout(t, func() {
			d.DownloadURLs(context.Background(), []string{"https://open.qobuz.com/track/102"}) //nolint:errcheck
		})
		return out, relFiles(t, root)
	}

	_, files := run(false)
	if len(files) != 2 {
		t.Fatalf("first run wrote %v, want the track and its cover", files)
	}
	if err := os.Remove(filepath.Join(root, "Test Artist - Test Album", coverFile)); err != nil {
		t.Fatal(err)
	}

	out, _ := run(true)
	planned := plannedFiles(t, out, root)
	_, files = run(false)
	if len(files) != 1 {
		t.Fatalf("the real run wrote %v: this test assumes it leaves the cover alone", files)
	}
	if len(planned) != 0 || !strings.Contains(out, "0 to download, 1 already there") {
		t.Errorf("the dry run plans %v for a run that writes nothing:\n%s", planned, out)
	}
}
