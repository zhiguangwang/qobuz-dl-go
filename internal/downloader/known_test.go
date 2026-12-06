package downloader

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// knownRun is a fake Qobuz, a download directory and a DB file that several
// Downloaders share, one per run, as the runs of a real user do.
type knownRun struct {
	t      *testing.T
	q      *fakeQobuz
	dir    string
	dbPath string
}

func newKnownRun(t *testing.T) *knownRun {
	return &knownRun{t, newFakeQobuz(t, threeTracks()), t.TempDir(), filepath.Join(t.TempDir(), "downloads.db")}
}

// run makes one run with a Downloader of its own and returns how many
// track/getFileUrl and track/get requests and audio downloads it cost.
func (k *knownRun) run(tweak func(*Options), fn func(d *Downloader) error) (links, metas, audio int) {
	k.t.Helper()
	d, _ := newTestDownloader(k.t, k.q, func(o *Options) {
		o.Directory, o.NoDB, o.DBPath, o.NoCover, o.NoM3U = k.dir, false, k.dbPath, true, true
		if tweak != nil {
			tweak(o)
		}
	})
	l, m, a := k.q.count("/track/getFileUrl"), k.q.count("/track/get"), int(k.q.fileHits.Load())
	if err := fn(d); err != nil {
		k.t.Fatalf("run: %v", err)
	}
	return k.q.count("/track/getFileUrl") - l, k.q.count("/track/get") - m, int(k.q.fileHits.Load()) - a
}

func (k *knownRun) want(what string, gotL, gotM, gotA, links, metas, audio int) {
	k.t.Helper()
	if gotL != links || gotM != metas || gotA != audio {
		k.t.Errorf("%s: %d track/getFileUrl, %d track/get, %d audio files; want %d, %d, %d",
			what, gotL, gotM, gotA, links, metas, audio)
	}
}

// idsOnly rewrites the DB as it was before it recorded anything but ids.
func (k *knownRun) idsOnly() {
	k.t.Helper()
	data, err := os.ReadFile(k.dbPath)
	if err != nil {
		k.t.Fatal(err)
	}
	var ids []string
	for _, line := range strings.Split(string(data), "\n") {
		if id, _, _ := strings.Cut(line, "\t"); id != "" && !strings.HasPrefix(id, albumPrefix) {
			ids = append(ids, id)
		}
	}
	if err := os.WriteFile(k.dbPath, []byte(strings.Join(ids, "\n")+"\n"), 0600); err != nil {
		k.t.Fatal(err)
	}
}

// TestIntegration_LooseTrackOnDiskAsksNothing: a playlist run again asks
// Qobuz for nothing about the tracks it already has. The path of a loose
// track depends on the format its link reports, so each of them used to cost
// a track/getFileUrl and a track/get before it was found on disk; the DB now
// records where each went. Every case then shows one thing the record must
// not be trusted across.
func TestIntegration_LooseTrackOnDiskAsksNothing(t *testing.T) {
	playlist := func(d *Downloader) error { return d.downloadPlaylist(context.Background(), playlistOf(101, 102, 103)) }
	first := func(t *testing.T) *knownRun {
		k := newKnownRun(t)
		l, m, a := k.run(nil, playlist)
		k.want("first run", l, m, a, 3, 3, 3)
		return k
	}

	t.Run("run again", func(t *testing.T) {
		k := first(t)
		l, m, a := k.run(nil, playlist)
		k.want("second run", l, m, a, 0, 0, 0)
	})
	t.Run("a single track", func(t *testing.T) {
		k := first(t)
		// A track URL goes into the download directory itself, the
		// playlist went into its own folder: not the same file.
		byURL := func(d *Downloader) error { return d.downloadTrackByID(context.Background(), "102", d.Opts.Directory) }
		l, m, a := k.run(nil, byURL)
		k.want("first time by its URL", l, m, a, 1, 1, 1)
		l, m, a = k.run(nil, byURL)
		k.want("second time by its URL", l, m, a, 0, 0, 0)
	})
	t.Run("a file is gone", func(t *testing.T) {
		k := first(t)
		files := trackFiles(t, k.dir)
		if len(files) != 3 {
			t.Fatalf("files = %v", files)
		}
		if err := os.Remove(filepath.Join(k.dir, files[1])); err != nil {
			t.Fatal(err)
		}
		l, m, a := k.run(nil, playlist)
		k.want("with a file removed", l, m, a, 1, 1, 1)
		if got := trackFiles(t, k.dir); len(got) != 3 {
			t.Errorf("files after = %v, want the three back", got)
		}
	})
	t.Run("a DB of ids only", func(t *testing.T) {
		k := first(t)
		k.idsOnly()
		l, m, a := k.run(nil, playlist)
		k.want("the run that finds them the long way", l, m, a, 3, 3, 0)
		l, m, a = k.run(nil, playlist)
		k.want("the run after", l, m, a, 0, 0, 0)
	})
	t.Run("another directory", func(t *testing.T) {
		k := first(t)
		k.dir = t.TempDir()
		l, m, a := k.run(nil, playlist)
		k.want("into another directory", l, m, a, 3, 3, 3)
	})
	t.Run("another track format", func(t *testing.T) {
		k := first(t)
		l, m, a := k.run(func(o *Options) { o.TrackFormat = "{tracktitle}" }, playlist)
		k.want("under another track format", l, m, a, 3, 3, 3)
	})
	t.Run("another quality", func(t *testing.T) {
		k := first(t)
		l, m, _ := k.run(func(o *Options) { o.Quality = 6 }, playlist)
		if l != 3 || m != 3 {
			t.Errorf("at another quality: %d track/getFileUrl, %d track/get; want 3, 3", l, m)
		}
	})
	t.Run("dry run", func(t *testing.T) {
		k := first(t)
		var l, m, a int
		out := captureStdout(t, func() {
			l, m, a = k.run(func(o *Options) { o.DryRun = true }, func(d *Downloader) error {
				err := playlist(d)
				d.finishDryRun()
				return err
			})
		})
		k.want("dry run", l, m, a, 0, 0, 0)
		if n := strings.Count(out, "(already downloaded)"); n != 3 {
			t.Errorf("the plan names %d tracks as already downloaded, want 3:\n%s", n, out)
		}
	})
}

// TestIntegration_AlbumOnDiskAsksForNoLink: the folder of an album is named
// after the format a link reports, so an album wholly on disk still cost one
// track/getFileUrl per run. The DB remembers the format; it is used only
// when, with it, every track is found.
func TestIntegration_AlbumOnDiskAsksForNoLink(t *testing.T) {
	album := func(d *Downloader) error { return d.downloadAlbum(context.Background(), "alb1", d.Opts.Directory) }
	first := func(t *testing.T, tweak func(*Options)) *knownRun {
		k := newKnownRun(t)
		l, _, a := k.run(tweak, album)
		k.want("first run", l, 0, a, 3, 0, 3)
		return k
	}
	// The format is in the folder's name, as in the default folder format.
	named := func(o *Options) { o.FolderFormat = "{artist} - {album} [{bit_depth}B-{sampling_rate}kHz]" }

	t.Run("run again", func(t *testing.T) {
		k := first(t, named)
		before := relFiles(t, k.dir)
		albums := k.q.count("/album/get")
		l, _, a := k.run(named, album)
		k.want("second run", l, 0, a, 0, 0, 0)
		if got := k.q.count("/album/get") - albums; got != 1 {
			t.Errorf("second run asked for the album %d times, want 1", got)
		}
		if after := relFiles(t, k.dir); strings.Join(after, "\n") != strings.Join(before, "\n") {
			t.Errorf("the second run changed the files:\n%v\nwere\n%v", after, before)
		}
	})
	t.Run("a file is gone", func(t *testing.T) {
		k := first(t, named)
		files := trackFiles(t, k.dir)
		if err := os.Remove(filepath.Join(k.dir, files[2])); err != nil {
			t.Fatal(err)
		}
		// The format is asked for again, of the first track, then the link
		// of the one that is missing.
		l, _, a := k.run(named, album)
		k.want("with the last file removed", l, 0, a, 2, 0, 1)
		if got := trackFiles(t, k.dir); strings.Join(got, "\n") != strings.Join(files, "\n") {
			t.Errorf("files after = %v, want %v", got, files)
		}
	})
	t.Run("a DB of ids only", func(t *testing.T) {
		k := first(t, named)
		k.idsOnly()
		l, _, a := k.run(named, album)
		k.want("the run that asks for the format", l, 0, a, 1, 0, 0)
		l, _, a = k.run(named, album)
		k.want("the run after", l, 0, a, 0, 0, 0)
	})
	t.Run("a track the DB does not have", func(t *testing.T) {
		k := first(t, named)
		data, err := os.ReadFile(k.dbPath)
		if err != nil {
			t.Fatal(err)
		}
		var kept []string
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			if !strings.HasPrefix(line, "103\t") {
				kept = append(kept, line)
			}
		}
		if err := os.WriteFile(k.dbPath, []byte(strings.Join(kept, "\n")+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		// Its file is there, but only the DB says a file is a finished
		// download: the album is not whole, and is asked about as before.
		l, _, a := k.run(named, album)
		k.want("with a track missing from the DB", l, 0, a, 2, 0, 0)
	})
	t.Run("another quality", func(t *testing.T) {
		k := first(t, named)
		if l, _, _ := k.run(func(o *Options) { named(o); o.Quality = 6 }, album); l == 0 {
			t.Error("at another quality no link was asked for: the format remembered is another quality's")
		}
	})
	t.Run("dry run", func(t *testing.T) {
		k := first(t, named)
		var l, a int
		out := captureStdout(t, func() {
			l, _, a = k.run(func(o *Options) { named(o); o.DryRun = true }, func(d *Downloader) error {
				err := album(d)
				d.finishDryRun()
				return err
			})
		})
		k.want("dry run", l, 0, a, 0, 0, 0)
		if n := strings.Count(out, "(already downloaded)"); n != 3 {
			t.Errorf("the plan names %d tracks as already downloaded, want 3:\n%s", n, out)
		}
	})
	t.Run("a dry run records nothing", func(t *testing.T) {
		k := newKnownRun(t)
		captureStdout(t, func() {
			k.run(func(o *Options) { o.DryRun = true }, album)
		})
		if _, err := os.Stat(k.dbPath); !os.IsNotExist(err) {
			t.Errorf("a dry run left a DB behind (stat: %v)", err)
		}
	})
}

// TestDownloadDBLines: the three kinds of line, the old one among them, and
// that the last line about a track or an album is the one that counts.
func TestDownloadDBLines(t *testing.T) {
	path := filepath.Join(t.TempDir(), "downloads.db")
	lines := []string{
		"101",
		"102\tk1\t/music/Café/02. Two.flac",
		"103\tk1\t/old/03.flac",
		"103\tk2\t/new/03.flac",
		"102", // an id alone does not undo the place
		"album=alb1\tk1\tFLAC\t24\t96",
		"album=alb2\tk1\tMP3\t\t",
		"album=alb1\tk2\tFLAC\t16\t44.1",
		"  104  \r",
		"",
		"album=broken\tk1",
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]trackEntry{
		"101": {},
		"102": {"k1", "/music/Café/02. Two.flac"},
		"103": {"k2", "/new/03.flac"},
		"104": {},
	} {
		layout, p := db.location(id)
		if !db.has(id) || (trackEntry{layout, p}) != want {
			t.Errorf("track %s: has=%v, %q %q; want %+v", id, db.has(id), layout, p, want)
		}
	}
	if db.has("album=alb1") || db.has("105") {
		t.Error("an album line, or nothing at all, reads as a track")
	}
	for id, want := range map[string]albumEntry{
		"alb1": {"k2", "FLAC", "16", "44.1"},
		"alb2": {"k1", "MP3", "", ""},
	} {
		if got, ok := db.album(id); !ok || got != want {
			t.Errorf("album %s = %+v, %v; want %+v", id, got, ok, want)
		}
	}
	if _, ok := db.album("broken"); ok {
		t.Error("an album line cut short was read")
	}

	// What is written reads back, and a place replaces an id alone.
	if err := db.add("101", "k3", "/music/01.flac"); err != nil {
		t.Fatal(err)
	}
	if err := db.add("101", "", ""); err != nil { // already there: nothing to add
		t.Fatal(err)
	}
	if err := db.add("106", "k3", "/music/a\nb.flac"); err != nil { // not one line: the id alone
		t.Fatal(err)
	}
	if err := db.rememberAlbum("alb3", albumEntry{"k3", "FLAC", "24", "192"}); err != nil {
		t.Fatal(err)
	}
	again, err := openDB(path)
	if err != nil {
		t.Fatal(err)
	}
	if layout, p := again.location("101"); layout != "k3" || p != "/music/01.flac" {
		t.Errorf("track 101 after reopening: %q %q", layout, p)
	}
	if _, p := again.location("106"); !again.has("106") || p != "" {
		t.Errorf("track 106 after reopening: has=%v path=%q, want the id alone", again.has("106"), p)
	}
	if got, _ := again.album("alb3"); got != (albumEntry{"k3", "FLAC", "24", "192"}) {
		t.Errorf("album alb3 after reopening: %+v", got)
	}
}

// TestIntegration_EveryLinkIsToldToTheClientHook: the usage ledger hangs on
// api.Client.OnFileURL, so it sees a request only if nothing in the
// downloader asks for a link around the client. Each flow, with a quality
// fallback and a dry run among them: as many told as reached the server.
func TestIntegration_EveryLinkIsToldToTheClientHook(t *testing.T) {
	cases := []struct {
		name  string
		tweak func(*Options)
		setup func(*fakeQobuz)
		run   func(*Downloader, string) error
	}{
		{"album", nil, nil, func(d *Downloader, dir string) error {
			return d.downloadAlbum(context.Background(), "alb1", dir)
		}},
		{"album with a fallback", nil, func(q *fakeQobuz) { q.onlyQuality = 6 }, func(d *Downloader, dir string) error {
			return d.downloadAlbum(context.Background(), "alb1", dir)
		}},
		{"album with an expired link", nil, func(q *fakeQobuz) { q.gone[102] = 1 }, func(d *Downloader, dir string) error {
			return d.downloadAlbum(context.Background(), "alb1", dir)
		}},
		{"playlist", nil, nil, func(d *Downloader, dir string) error {
			return d.downloadPlaylist(context.Background(), playlistOf(101, 102, 103))
		}},
		{"dry run", func(o *Options) { o.DryRun = true }, nil, func(d *Downloader, dir string) error {
			return d.downloadAlbum(context.Background(), "alb1", dir)
		}},
		{"metadata only", func(o *Options) { o.MetaOnly = true }, nil, func(d *Downloader, dir string) error {
			return d.downloadAlbum(context.Background(), "alb1", dir)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := newFakeQobuz(t, threeTracks())
			if c.setup != nil {
				c.setup(q)
			}
			d, dir := newTestDownloader(t, q, func(o *Options) {
				o.NoCover, o.NoM3U, o.QualityFallback = true, true, true
				if c.tweak != nil {
					c.tweak(o)
				}
			})
			var mu sync.Mutex
			told := 0
			d.Client.OnFileURL = func(string, int) { mu.Lock(); told++; mu.Unlock() }
			captureStdout(t, func() {
				if err := c.run(d, dir); err != nil {
					t.Errorf("run: %v", err)
				}
			})
			if sent := q.count("/track/getFileUrl"); told != sent || sent == 0 {
				t.Errorf("the hook was told of %d requests, %d reached Qobuz", told, sent)
			}
		})
	}
}
