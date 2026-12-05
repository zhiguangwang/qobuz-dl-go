package downloader

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// embeddedPicture is the image in a FLAC file's PICTURE block, nil without one.
func embeddedPicture(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	blocks, _ := walkFLAC(t, data)
	for _, b := range blocks {
		if b.blockType == typePicture {
			return b.data[len(flacPictureHeader(0)):]
		}
	}
	return nil
}

// --og-cover with --embed-art used to put the original in every track: the
// tagger embeds cover.jpg, and cover.jpg was the original. An original can be
// megabytes, paid once per track. The tracks now embed the 600 px image,
// fetched once for the tags alone, and cover.jpg is still the original.
func TestIntegration_OriginalCoverIsNotEmbedded(t *testing.T) {
	album := func(t *testing.T, d *Downloader, dir string) {
		if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
			t.Fatalf("downloadAlbum: %v", err)
		}
	}
	playlist := func(t *testing.T, d *Downloader, _ string) {
		items := []interface{}{}
		for _, tr := range threeTracks() {
			items = append(items, map[string]interface{}{"id": float64(tr.ID)})
		}
		pages := []map[string]interface{}{{"name": "P", "tracks": map[string]interface{}{"items": items}}}
		if err := d.downloadPlaylist(context.Background(), pages); err != nil {
			t.Fatalf("downloadPlaylist: %v", err)
		}
	}
	both := func(o *Options) { o.EmbedArt, o.OGCover, o.NoM3U = true, true, true }
	cases := []struct {
		name      string
		run       func(*testing.T, *Downloader, string)
		setup     func(*fakeQobuz)
		tweak     func(*Options)
		cover     []byte // cover.jpg, nil for none
		embedded  []byte // in every track, nil for none
		small     int    // requests for the 600 px image
		wantWarns string
	}{
		{"album", album, nil, both, fakeOrgCover, fakeSmallCover, 1, ""},
		// Tracks of one album, one after the other: one request between them.
		{"playlist", playlist, nil, both, fakeOrgCover, fakeSmallCover, 1, ""},
		// Without --og-cover cover.jpg is the 600 px image and is what is embedded.
		{"album, 600 px cover", album, nil, func(o *Options) { o.EmbedArt = true }, fakeSmallCover, fakeSmallCover, 1, ""},
		{"album, nothing embedded", album, nil, func(o *Options) { o.OGCover = true }, fakeOrgCover, nil, 0, ""},
		// The original is not embedded in its place.
		{"album, the 600 px image fails", album, func(q *fakeQobuz) { q.smallFails = true }, both, fakeOrgCover, nil, 1,
			"could not fetch the cover to embed"},
		{"album, no cover at all", album, nil, func(o *Options) { both(o); o.NoCover = true }, nil, nil, 0, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := newFakeQobuz(t, threeTracks())
			q.sizedCover = true
			if c.setup != nil {
				c.setup(q)
			}
			d, dir := newTestDownloader(t, q, c.tweak)
			out := captureStdout(t, func() { c.run(t, d, dir) })

			if c.wantWarns != "" && strings.Count(out, c.wantWarns) != 1 {
				t.Errorf("want %q once in the output, got:\n%s", c.wantWarns, out)
			}
			if got := q.count("/img/cover_600.jpg"); got != c.small {
				t.Errorf("%d requests for the 600 px cover, want %d", got, c.small)
			}
			var tracks int
			var cover bool
			for _, f := range relFiles(t, dir) {
				path := filepath.Join(dir, f)
				switch {
				case filepath.Base(f) == coverFile:
					cover = true
					if got, _ := os.ReadFile(path); !bytes.Equal(got, c.cover) {
						t.Errorf("%s holds %d bytes, want the %d of the cover asked for", f, len(got), len(c.cover))
					}
				case strings.HasSuffix(f, ".flac"):
					tracks++
					if got := embeddedPicture(t, path); !bytes.Equal(got, c.embedded) {
						t.Errorf("%s embeds %d bytes, want %d", f, len(got), len(c.embedded))
					}
				case strings.Contains(f, ".tmp"):
					t.Errorf("left behind: %s", f)
				}
			}
			if tracks != 3 {
				t.Errorf("%d tracks on disk, want 3", tracks)
			}
			if cover != (c.cover != nil) {
				t.Errorf("cover.jpg on disk: %v, want it there: %v", cover, c.cover != nil)
			}
		})
	}
}

// An album whose tracks are all on disk and in the DB has nothing to embed a
// cover in, so a second run does not ask for one.
func TestIntegration_NoEmbedCoverForAnAlbumOnDisk(t *testing.T) {
	q := newFakeQobuz(t, threeTracks())
	q.sizedCover = true
	d, dir := newTestDownloader(t, q, func(o *Options) {
		o.EmbedArt, o.OGCover = true, true
		o.NoDB, o.DBPath = false, filepath.Join(t.TempDir(), "db")
	})
	for range 2 {
		captureStdout(t, func() {
			if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
				t.Fatalf("downloadAlbum: %v", err)
			}
		})
		d.art = artCache{} // as a new run would start
	}
	if got := q.count("/img/cover_600.jpg"); got != 1 {
		t.Errorf("%d requests for the 600 px cover over two runs, want 1", got)
	}
}
