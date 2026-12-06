package downloader

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// flacComments returns the Vorbis comments of a FLAC file named name, in the
// order they are stored.
func flacComments(t *testing.T, path string, name string) []string {
	t.Helper()
	blocks, _, err := readFLACBlocks(path)
	if err != nil {
		t.Fatalf("read %s: %v", filepath.Base(path), err)
	}
	var out []string
	for _, b := range blocks {
		if b.blockType != typeVorbisComment {
			continue
		}
		for _, c := range vorbisComments(t, b.data) {
			if v, ok := strings.CutPrefix(c, name+"="); ok {
				out = append(out, v)
			}
		}
	}
	return out
}

// genreThenAudio returns the positions, in the order the server saw them, of
// the last genre/get and of the first audio request; -1 for one never made.
func (q *fakeQobuz) genreThenAudio() (lastGenre, firstAudio int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	lastGenre, firstAudio = -1, -1
	for i, u := range q.seenURLs {
		switch {
		case strings.HasSuffix(u, "/genre/get"):
			lastGenre = i
		case strings.HasSuffix(u, ".flac") && firstAudio < 0:
			firstAudio = i
		}
	}
	return lastGenre, firstAudio
}

func (q *fakeQobuz) genreRequests() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.Clone(q.genreReqs)
}

// The fake album is filed under genre 41, whose ancestry is 10 → 37 → 41.
var wantGenres = []string{"Pop/Rock", "Art Songs, Mélodies & Lieder", "Overtures"}

// One GENRE comment per level of the album's genre, broadest first, each
// name as genre/get gave it. The album's own genre arrives named, so only its
// two ancestors are asked for — once, however many albums or tracks follow —
// and before any audio.
func TestIntegration_GenrePerLevel(t *testing.T) {
	trackFile := func(dir string, n string) string {
		return filepath.Join(dir, "Test Artist - Test Album", n)
	}
	cases := []struct {
		name  string
		run   func(d *Downloader, dir string) error
		files []string
	}{
		{"album", func(d *Downloader, dir string) error {
			return d.downloadAlbum(context.Background(), "alb1", dir)
		}, []string{"1. First Song.flac", "2. Second Song.flac", "3. Third Song.flac"}},
		{"loose tracks", func(d *Downloader, dir string) error {
			ids := []string{"101", "102", "103"}
			for _, r := range d.downloadTrackBatch(context.Background(), len(ids), func(_ context.Context, i int) (string, error) { return ids[i], nil }, false, dir) {
				if r.err != nil {
					return r.err
				}
			}
			return nil
		}, []string{"01. First Song.flac", "02. Second Song.flac", "03. Third Song.flac"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := newFakeQobuz(t, threeTracks())
			d, dir := newTestDownloader(t, q, nil)
			if err := c.run(d, dir); err != nil {
				t.Fatal(err)
			}
			for _, f := range c.files {
				if got := flacComments(t, trackFile(dir, f), "GENRE"); !slices.Equal(got, wantGenres) {
					t.Errorf("%s: GENRE = %q, want %q", f, got, wantGenres)
				}
			}
			if got := q.genreRequests(); !slices.Equal(got, []string{"10", "37"}) {
				t.Errorf("genre/get asked for %q, want only the two ancestors, once each", got)
			}
			if c.name == "album" {
				// Loose tracks are resolved one by one, each ahead of its own
				// download; an album's genres are known before its first track.
				if g, a := q.genreThenAudio(); a < 0 || g > a {
					t.Errorf("genre/get (request %d) came after the first audio request (%d)", g, a)
				}
			}

			// A second run of the same downloader finds everything cached.
			os.RemoveAll(filepath.Join(dir, "Test Artist - Test Album"))
			if err := c.run(d, dir); err != nil {
				t.Fatal(err)
			}
			if got := q.genreRequests(); len(got) != 2 {
				t.Errorf("after a second run genre/get was asked %d times, want still 2: %q", len(got), got)
			}
			if got := flacComments(t, trackFile(dir, c.files[0]), "GENRE"); !slices.Equal(got, wantGenres) {
				t.Errorf("second run: GENRE = %q, want %q", got, wantGenres)
			}
		})
	}
}

// A level that cannot be named is not guessed at, least of all from
// genres_list: the album keeps its own genre, the user is told, and the
// genre that failed is not asked for again.
func TestIntegration_GenreLookupFails(t *testing.T) {
	q := newFakeQobuz(t, threeTracks()[:1])
	q.genreFail[37] = true
	d, dir := newTestDownloader(t, q, nil)

	out := captureStdout(t, func() {
		for range 2 { // twice: the second album must not ask or warn again
			os.Remove(filepath.Join(dir, "Test Artist - Test Album", "1. First Song.flac"))
			if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
				t.Errorf("downloadAlbum: %v", err)
			}
		}
	})
	path := filepath.Join(dir, "Test Artist - Test Album", "1. First Song.flac")
	if got := flacComments(t, path, "GENRE"); !slices.Equal(got, []string{"Overtures"}) {
		t.Errorf("GENRE = %q, want only the album's own genre", got)
	}
	if n := strings.Count(out, "Genre 37 could not be looked up"); n != 1 {
		t.Errorf("the failure was reported %d times, want once:\n%s", n, out)
	}
	if got := q.genreRequests(); !slices.Equal(got, []string{"10", "37"}) {
		t.Errorf("genre/get asked for %q, want 10 and 37 once each", got)
	}
}

// MP3 tags do not hold the levels, so nothing is asked for them; and a dry
// run asks what the real run asks and lists one GENRE line per level.
func TestIntegration_GenreOtherRuns(t *testing.T) {
	t.Run("mp3 asks nothing", func(t *testing.T) {
		q := newFakeQobuz(t, threeTracks()[:1])
		d, dir := newTestDownloader(t, q, func(o *Options) { o.Quality = 5 })
		if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
			t.Fatal(err)
		}
		if got := q.genreRequests(); len(got) != 0 {
			t.Errorf("genre/get asked for %q on an MP3 download", got)
		}
	})
	// The album opens with a track that exists only as MP3, so it is
	// announced as MP3; the FLAC tracks after it still hold every level.
	t.Run("flac tracks of an album that opens in mp3", func(t *testing.T) {
		q := newFakeQobuz(t, threeTracks())
		q.degraded[101], q.degradeAbove = "no-url", 5
		d, dir := newTestDownloader(t, q, func(o *Options) { o.QualityFallback = true })
		if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
			t.Fatal(err)
		}
		flacs, _ := filepath.Glob(filepath.Join(dir, "*", "*.flac"))
		if len(flacs) != 2 {
			t.Fatalf("FLAC tracks on disk: %q, want tracks 2 and 3", flacs)
		}
		for _, f := range flacs {
			if got := flacComments(t, f, "GENRE"); !slices.Equal(got, wantGenres) {
				t.Errorf("%s: GENRE = %q, want %q", filepath.Base(f), got, wantGenres)
			}
		}
	})
	t.Run("dry run", func(t *testing.T) {
		q := newFakeQobuz(t, threeTracks()[:1])
		d, dir := newTestDownloader(t, q, func(o *Options) { o.DryRun = true })
		out := captureStdout(t, func() {
			if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
				t.Errorf("downloadAlbum: %v", err)
			}
		})
		var got []string
		for _, line := range strings.Split(out, "\n") {
			if _, v, ok := strings.Cut(line, "tag     GENRE="); ok {
				got = append(got, v)
			}
		}
		if !slices.Equal(got, wantGenres) {
			t.Errorf("dry run lists GENRE %q, want %q\n%s", got, wantGenres, out)
		}
		if got := q.genreRequests(); !slices.Equal(got, []string{"10", "37"}) {
			t.Errorf("dry run asked genre/get for %q, want what a real run asks", got)
		}
	})
}

// The GENRE values are the names it is handed and nothing else: not the
// album's own genre, not genres_list, both of which the metadata holds.
func TestBuildFLACTags_GenreIsWhatItIsGiven(t *testing.T) {
	album := map[string]interface{}{
		"genre":       map[string]interface{}{"id": float64(133), "name": "Hip-Hop/Rap"},
		"genres_list": []interface{}{"Classique", "Classique→Musique symphonique"},
	}
	track := map[string]interface{}{"title": "x", "album": album}
	given := []string{"Symphonic Music", "Classical"}
	for _, isTrack := range []bool{false, true} {
		if got := buildFLACTags(track, album, given, isTrack)["GENRE"]; !slices.Equal(got, given) {
			t.Errorf("isTrack=%v: GENRE = %q, want %q", isTrack, got, given)
		}
		if got, ok := buildFLACTags(track, album, nil, isTrack)["GENRE"]; ok {
			t.Errorf("isTrack=%v: GENRE = %q with no genres given, want none", isTrack, got)
		}
	}
}
