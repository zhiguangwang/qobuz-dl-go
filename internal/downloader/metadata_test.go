package downloader

import (
	"bytes"
	"context"
	"encoding/binary"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Tags and cover art are written in a single rewrite: the Vorbis Comment must
// land right after STREAMINFO, the stale PICTURE block must be replaced (not
// duplicated), and the audio data must survive untouched.
func TestWriteFLACMeta_TagsAndCoverInOnePass(t *testing.T) {
	// A PADDING block sits between STREAMINFO and PICTURE so that inserting the
	// Vorbis Comment after STREAMINFO is distinguishable from appending it at
	// the end — with a single block both would produce the same file.
	flac := append([]byte("fLaC"), 0x00, 0x00, 0x00, 0x22) // STREAMINFO, not last, len 34
	flac = append(flac, make([]byte, 34)...)
	flac = append(flac, 0x01, 0x00, 0x00, 0x02, 0x00, 0x00) // PADDING, not last, len 2
	flac = append(flac, 0x86, 0x00, 0x00, 0x03)             // PICTURE, last, len 3
	flac = append(flac, "old"...)
	audio := []byte{0xff, 0xf8, 0x00, 0x00}
	flac = append(flac, audio...)

	tmp := tempFile(t, "*.flac")
	if err := os.WriteFile(tmp, flac, 0644); err != nil {
		t.Fatal(err)
	}

	cover := []byte("JPEGDATA")
	if err := writeFLACMeta(tmp, vendorName, vorbisTags{"TITLE": {"One Pass"}}, cover); err != nil {
		t.Fatalf("writeFLACMeta: %v", err)
	}

	out, err := os.ReadFile(tmp)
	if err != nil {
		t.Fatal(err)
	}
	blocks, tail := walkFLAC(t, out)

	var types []byte
	for _, b := range blocks {
		types = append(types, b.blockType)
	}
	const typePadding = 1
	if want := []byte{typeStreamInfo, typeVorbisComment, typePadding, typePicture}; !bytes.Equal(types, want) {
		t.Fatalf("block types = %v, want %v", types, want)
	}
	if !strings.Contains(string(blocks[1].data), "TITLE=One Pass") {
		t.Error("TITLE tag missing from Vorbis Comment block")
	}
	if !bytes.HasSuffix(blocks[3].data, cover) {
		t.Error("new cover not found in PICTURE block")
	}
	if bytes.Contains(blocks[3].data, []byte("old")) {
		t.Error("stale PICTURE block was not replaced")
	}
	if !bytes.Equal(tail, audio) {
		t.Errorf("audio data = %q, want %q", tail, audio)
	}
}

// walkFLAC parses an encoded FLAC into its metadata blocks and trailing audio,
// failing the test unless exactly the final block carries the last-block flag.
func walkFLAC(t *testing.T, data []byte) ([]flacBlock, []byte) {
	t.Helper()
	if len(data) < 4 || string(data[:4]) != "fLaC" {
		t.Fatal("output is not a FLAC file")
	}
	var blocks []flacBlock
	pos := 4
	for pos+4 <= len(data) {
		isLast := data[pos]&0x80 != 0
		bType := data[pos] & 0x7F
		n := int(data[pos+1])<<16 | int(data[pos+2])<<8 | int(data[pos+3])
		pos += 4
		if pos+n > len(data) {
			t.Fatalf("block %d overruns end of file", len(blocks))
		}
		blocks = append(blocks, flacBlock{blockType: bType, data: data[pos : pos+n]})
		pos += n
		if isLast {
			return blocks, data[pos:]
		}
	}
	t.Fatal("no block carries the last-block flag")
	return nil, nil
}

// ---- FLAC tagging tests ----

func TestWriteFLACTags_RoundTrip(t *testing.T) {
	// Create a minimal valid FLAC file (just header + STREAMINFO block)
	flac := makeFakeFLAC()
	tmp := tempFile(t, "*.flac")
	if err := os.WriteFile(tmp, flac, 0644); err != nil {
		t.Fatal(err)
	}

	tags := vorbisTags{
		"TITLE":       {"Test Track"},
		"ARTIST":      {"Test Artist"},
		"ALBUM":       {"Test Album"},
		"TRACKNUMBER": {"3"},
		"DATE":        {"2024-04-01"},
	}
	if err := writeFLACMeta(tmp, vendorName, tags, nil); err != nil {
		t.Fatalf("writeFLACMeta: %v", err)
	}

	// Read back and verify the Vorbis Comment block is present
	data, err := os.ReadFile(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if string(data[:4]) != "fLaC" {
		t.Fatal("output is not a FLAC file")
	}

	// Walk blocks looking for VORBIS_COMMENT (type 4)
	found := false
	pos := 4
	for pos < len(data) {
		if pos+4 > len(data) {
			break
		}
		header := data[pos]
		isLast := (header & 0x80) != 0
		bType := header & 0x7F
		length := int(data[pos+1])<<16 | int(data[pos+2])<<8 | int(data[pos+3])
		pos += 4
		if bType == 4 {
			found = true
			// Check that "TITLE=Test Track" is in the block
			block := string(data[pos : pos+length])
			if !contains(block, "TITLE=Test Track") {
				t.Errorf("TITLE tag not found in Vorbis Comment block")
			}
			if !contains(block, "ARTIST=Test Artist") {
				t.Errorf("ARTIST tag not found in Vorbis Comment block")
			}
		}
		pos += length
		if isLast {
			break
		}
	}
	if !found {
		t.Error("no VORBIS_COMMENT block found in output")
	}
}

func TestWriteFLACTags_NotFLAC(t *testing.T) {
	tmp := tempFile(t, "*.flac")
	os.WriteFile(tmp, []byte("not a flac file"), 0644)
	err := writeFLACMeta(tmp, vendorName, vorbisTags{"TITLE": {"x"}}, nil)
	if err == nil {
		t.Error("expected error for non-FLAC file")
	}
}

// ---- ID3 tagging tests ----

func TestWriteID3v23_HasHeader(t *testing.T) {
	// A minimal fake MP3 (just some bytes)
	tmp := tempFile(t, "*.mp3")
	os.WriteFile(tmp, []byte("\xff\xfb\x90\x00test audio data"), 0644)

	tags := map[string]string{
		"TIT2": "My Track",
		"TPE1": "My Artist",
		"TALB": "My Album",
		"TRCK": "1/10",
	}
	if err := writeID3v23(tmp, tags, false, nil, ""); err != nil {
		t.Fatalf("writeID3v23: %v", err)
	}

	data, err := os.ReadFile(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) < 3 || string(data[:3]) != "ID3" {
		t.Error("output does not start with ID3 header")
	}
	if data[3] != 0x03 {
		t.Errorf("expected ID3v2.3 (0x03), got 0x%02x", data[3])
	}
}

func TestWriteID3v23_SkipsExistingID3(t *testing.T) {
	// Write a file with a fake existing ID3 header to verify it gets replaced
	tmp := tempFile(t, "*.mp3")
	// Fake ID3: "ID3" + v2.3 + flags + syncsafe size 20 + 20 bytes of padding + audio
	fakeID3 := make([]byte, 30+12)
	copy(fakeID3, []byte{'I', 'D', '3', 0x03, 0x00, 0x00})
	// syncsafe 20 = 0 0 0 20
	fakeID3[6], fakeID3[7], fakeID3[8], fakeID3[9] = 0, 0, 0, 20
	copy(fakeID3[30:], []byte("\xff\xfbtest audio"))
	os.WriteFile(tmp, fakeID3, 0644)

	if err := writeID3v23(tmp, map[string]string{"TIT2": "New"}, false, nil, ""); err != nil {
		t.Fatalf("writeID3v23: %v", err)
	}
	data, _ := os.ReadFile(tmp)
	if string(data[:3]) != "ID3" {
		t.Error("expected ID3 header")
	}
	// Audio should still be present
	if !containsBytes(data, []byte("\xff\xfbtest audio")) {
		t.Error("audio data was lost")
	}
}

// ---- Format helpers tests ----

// The tag size in the ID3 header must cover the embedded image, which is
// written after the frames rather than copied into them: a player seeks
// 10+size bytes to find the audio.
func TestWriteID3v23_SizeCoversEmbeddedCover(t *testing.T) {
	dir := t.TempDir()
	tmp := filepath.Join(dir, ".01.tmp")
	audio := []byte("\xff\xfbtest audio")
	os.WriteFile(tmp, audio, 0644)
	cover := []byte("JPEGDATA")
	os.WriteFile(filepath.Join(dir, "cover.jpg"), cover, 0644)

	if err := writeID3v23(tmp, map[string]string{"TIT2": "New"}, true, nil, dir); err != nil {
		t.Fatalf("writeID3v23: %v", err)
	}
	data, _ := os.ReadFile(tmp)
	size := int(data[6])<<21 | int(data[7])<<14 | int(data[8])<<7 | int(data[9])
	if 10+size > len(data) {
		t.Fatalf("tag size %d overruns the %d-byte file", size, len(data))
	}
	if tag := data[:10+size]; !bytes.HasSuffix(tag, cover) {
		t.Error("tag does not end with the cover image")
	}
	if got := data[10+size:]; !bytes.Equal(got, audio) {
		t.Errorf("audio after the tag = %q, want %q", got, audio)
	}
}

func TestFormatGenres(t *testing.T) {
	genres := []string{
		"Pop/Rock",
		"Pop/Rock→Rock",
		"Pop/Rock→Rock→Alternatif et Indé",
	}
	result := formatGenres(genres)
	if result != "Pop, Rock, Alternatif et Indé" {
		t.Errorf("unexpected genres: %q", result)
	}
}

func TestFormatGenres_Empty(t *testing.T) {
	result := formatGenres(nil)
	if result != "" {
		t.Errorf("expected empty, got %q", result)
	}
}

func TestFormatCopyright(t *testing.T) {
	tests := []struct{ in, want string }{
		{"(P) 2024 Label", "\u2117 2024 Label"},
		{"(C) 2024 Artist", "\u00a9 2024 Artist"},
		{"no symbols", "no symbols"},
		{"", ""},
	}
	for _, tt := range tests {
		if got := formatCopyright(tt.in); got != tt.want {
			t.Errorf("formatCopyright(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// flacTagAlbum is the album half of a Qobuz response, with the fields the
// tags are built from.
func flacTagAlbum() map[string]interface{} {
	return map[string]interface{}{
		"title":                 "My Album",
		"artist":                map[string]interface{}{"name": "Album Artist"},
		"release_date_original": "2024-01-15",
		"tracks_count":          float64(12),
		"genres_list":           []interface{}{"Pop/Rock"},
		"label":                 map[string]interface{}{"name": "Best Label"},
		"copyright":             "(P) 2024",
		"upc":                   "0002894316532",
		"release_type":          "album",
		"url":                   "https://www.qobuz.com/fr-fr/album/my-album/0002894316532",
		"media_count":           float64(2),
	}
}

func flacTagTrack() map[string]interface{} {
	return map[string]interface{}{
		"title":        "My Song",
		"track_number": float64(4),
		"media_number": float64(1),
		"performer":    map[string]interface{}{"name": "Performer"},
		"copyright":    "(P) 2024",
		"isrc":         "DEF058903920",
		"work":         "Sémiramide",
		"performers":   "Hans-Rudolf Müller, RecordingEngineer - Gioachino Rossini, Composer",
	}
}

// The same tags must come out whether the album arrives next to the track
// (album download) or inside it (a lone track, a playlist).
func TestBuildFLACTags(t *testing.T) {
	want := vorbisTags{
		"TITLE":          {"Sémiramide - My Song"},
		"TRACKNUMBER":    {"4"},
		"TRACKTOTAL":     {"12"},
		"DISCNUMBER":     {"1"},
		"DISCTOTAL":      {"2"},
		"ARTIST":         {"Performer"},
		"ALBUMARTIST":    {"Album Artist"},
		"ALBUM":          {"My Album"},
		"DATE":           {"2024-01-15"},
		"GENRE":          {"Pop/Rock", "Rock"},
		"LABEL":          {"Best Label"},
		"COPYRIGHT":      {"\u2117 2024"},
		"ALBUMCOPYRIGHT": {"\u2117 2024"},
		"UPC":            {"0002894316532"},
		"RELEASETYPE":    {"album"},
		"URL":            {"https://www.qobuz.com/fr-fr/album/my-album/0002894316532"},
		"ISRC":           {"DEF058903920"},
		"WORK":           {"Sémiramide"},
		"DESCRIPTION":    {"Hans-Rudolf Müller, RecordingEngineer - Gioachino Rossini, Composer"},
	}
	nested := flacTagTrack()
	nested["album"] = flacTagAlbum()
	tests := []struct {
		name         string
		track, album map[string]interface{}
		isTrack      bool
	}{
		{"album download", flacTagTrack(), flacTagAlbum(), false},
		{"lone track", nested, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildFLACTags(tt.track, tt.album, []string{"Pop/Rock", "Rock"}, tt.isTrack)
			for _, k := range slices.Sorted(maps.Keys(want)) {
				if !slices.Equal(got[k], want[k]) {
					t.Errorf("tag %s = %q, want %q", k, got[k], want[k])
				}
			}
			for k, v := range got {
				if _, ok := want[k]; !ok {
					t.Errorf("unexpected tag %s = %q", k, v)
				}
			}
		})
	}
}

// ALBUMARTIST is one comment per main artist of album.artists, in Qobuz's
// order and spelling; album.artist is only the fallback.
func TestBuildFLACTags_AlbumArtists(t *testing.T) {
	entry := func(name string, roles ...string) interface{} {
		rs := []interface{}{}
		for _, r := range roles {
			rs = append(rs, r)
		}
		return map[string]interface{}{"name": name, "roles": rs}
	}
	single := map[string]interface{}{"name": "Jay Z and Kanye West"}
	tests := []struct {
		name  string
		album map[string]interface{}
		want  []string
	}{
		{"every main artist, in order",
			map[string]interface{}{"artist": single, "artists": []interface{}{
				entry("João Gilberto", "main-artist"), entry("Stan Getz", "main-artist")}},
			[]string{"João Gilberto", "Stan Getz"}},
		{"main artist among other roles",
			map[string]interface{}{"artist": single, "artists": []interface{}{
				entry("Berliner Philharmoniker", "orchestra", "main-artist")}},
			[]string{"Berliner Philharmoniker"}},
		{"a name is not split",
			map[string]interface{}{"artist": single, "artists": []interface{}{
				entry("Tyler, The Creator", "main-artist"), entry("Simon & Garfunkel", "main-artist")}},
			[]string{"Tyler, The Creator", "Simon & Garfunkel"}},
		{"other roles are left out",
			map[string]interface{}{"artist": single, "artists": []interface{}{
				entry("MickeyG", "main-artist"), entry("Pump Fiction", "remixer"), entry("Mickey Bo", "main-artist")}},
			[]string{"MickeyG", "Mickey Bo"}},
		{"no main artist in the list",
			map[string]interface{}{"artist": single, "artists": []interface{}{entry("Pump Fiction", "remixer")}},
			[]string{"Jay Z and Kanye West"}},
		{"empty list", map[string]interface{}{"artist": single, "artists": []interface{}{}},
			[]string{"Jay Z and Kanye West"}},
		{"no list", map[string]interface{}{"artist": single}, []string{"Jay Z and Kanye West"}},
		{"nothing at all", map[string]interface{}{}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildFLACTags(map[string]interface{}{"title": "x"}, tt.album, nil, false)["ALBUMARTIST"]
			if !slices.Equal(got, tt.want) {
				t.Errorf("album download: ALBUMARTIST = %q, want %q", got, tt.want)
			}
			lone := map[string]interface{}{"title": "x", "album": tt.album}
			got = buildFLACTags(lone, nil, nil, true)["ALBUMARTIST"]
			if !slices.Equal(got, tt.want) {
				t.Errorf("lone track: ALBUMARTIST = %q, want %q", got, tt.want)
			}
		})
	}
}

// The two ways buildFLACTags is called differ only in where the album is:
// given next to the track, or inside it.
func TestBuildFLACTags_AlbumSource(t *testing.T) {
	track := map[string]interface{}{"title": "x", "album": map[string]interface{}{"title": "Inside"}}
	given := map[string]interface{}{"title": "Given"}
	for _, tt := range []struct {
		name    string
		isTrack bool
		want    string
	}{
		{"album download", false, "Given"},
		{"lone track", true, "Inside"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := buildFLACTags(track, given, nil, tt.isTrack)["ALBUM"]; !slices.Equal(got, []string{tt.want}) {
				t.Errorf("ALBUM = %q, want %q", got, tt.want)
			}
		})
	}
}

// COPYRIGHT is the track's notice and ALBUMCOPYRIGHT the album's, however the
// track was downloaded. An album download used to write the album's on every
// track, and a lone track its own.
func TestBuildFLACTags_Copyrights(t *testing.T) {
	tests := []struct {
		name                 string
		track, album         string
		wantTrack, wantAlbum []string
	}{
		{"both, and different", "(P) 1960 Geffen Records", "(C) 1961 Geffen Records (P) 2016 Geffen Records ",
			[]string{"\u2117 1960 Geffen Records"}, []string{"\u00a9 1961 Geffen Records \u2117 2016 Geffen Records"}},
		{"both, and the same", "2025 Café Records", "2025 Café Records",
			[]string{"2025 Café Records"}, []string{"2025 Café Records"}},
		{"none on the track", "", "(P) 1999 Album",
			[]string{"\u2117 1999 Album"}, []string{"\u2117 1999 Album"}},
		{"none on the album", "(P) 1999 Track", "", []string{"\u2117 1999 Track"}, nil},
		{"none at all", "", " ", nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			album := map[string]interface{}{"copyright": tt.album}
			check := func(flow string, tags vorbisTags) {
				if !slices.Equal(tags["COPYRIGHT"], tt.wantTrack) {
					t.Errorf("%s: COPYRIGHT = %q, want %q", flow, tags["COPYRIGHT"], tt.wantTrack)
				}
				if !slices.Equal(tags["ALBUMCOPYRIGHT"], tt.wantAlbum) {
					t.Errorf("%s: ALBUMCOPYRIGHT = %q, want %q", flow, tags["ALBUMCOPYRIGHT"], tt.wantAlbum)
				}
			}
			check("album download", buildFLACTags(map[string]interface{}{"title": "x", "copyright": tt.track}, album, nil, false))
			check("lone track", buildFLACTags(map[string]interface{}{"title": "x", "copyright": tt.track, "album": album}, nil, nil, true))
		})
	}
}

// A field Qobuz does not send must not become an empty or zero tag.
func TestBuildFLACTags_MissingFieldsLeaveNoTag(t *testing.T) {
	tags := buildFLACTags(map[string]interface{}{"title": "x"}, map[string]interface{}{}, nil, false)
	for _, k := range []string{"UPC", "RELEASETYPE", "URL", "DISCTOTAL", "DISCNUMBER", "ISRC", "WORK", "DESCRIPTION", "GENRE", "COPYRIGHT", "ALBUMCOPYRIGHT"} {
		if v, ok := tags[k]; ok {
			t.Errorf("tag %s = %q, want none", k, v)
		}
	}
}

func TestBuildFLACTags_WithVersion(t *testing.T) {
	track := map[string]interface{}{
		"title":   "Track",
		"version": "Remastered",
		"album":   map[string]interface{}{},
	}
	tags := buildFLACTags(track, nil, nil, true)
	if !slices.Equal(tags["TITLE"], []string{"Track (Remastered)"}) {
		t.Errorf("version not appended: %q", tags["TITLE"])
	}
}

// ---- URL parsing tests ----

func TestParseQobuzURL(t *testing.T) {
	tests := []struct {
		url      string
		wantType string
		wantID   string
	}{
		{"https://play.qobuz.com/album/abc123", "album", "abc123"},
		{"https://play.qobuz.com/track/xyz789", "track", "xyz789"},
		{"https://open.qobuz.com/artist/111222", "artist", "111222"},
		{"https://www.qobuz.com/us-en/album/some-title/abc999", "album", "abc999"},
		{"https://play.qobuz.com/playlist/pl001", "playlist", "pl001"},
		{"https://play.qobuz.com/label/lb001", "label", "lb001"},
	}
	for _, tt := range tests {
		gotType, gotID, err := parseQobuzURL(tt.url)
		if err != nil {
			t.Errorf("parseQobuzURL(%q): unexpected error: %v", tt.url, err)
			continue
		}
		if gotType != tt.wantType {
			t.Errorf("parseQobuzURL(%q) type = %q, want %q", tt.url, gotType, tt.wantType)
		}
		if gotID != tt.wantID {
			t.Errorf("parseQobuzURL(%q) id = %q, want %q", tt.url, gotID, tt.wantID)
		}
	}
}

func TestParseQobuzURL_Invalid(t *testing.T) {
	_, _, err := parseQobuzURL("https://spotify.com/track/123") // should fail: not qobuz.com
	if err == nil {
		t.Error("expected error for non-Qobuz URL")
	}
}

// ---- Smart discography filter tests ----

// TestQualifies pins the selection rule that decides which release survives
// smartDiscogFilter. It is the semantically risky part: getting it wrong
// silently swaps which album gets downloaded.
func TestQualifies(t *testing.T) {
	album := func(bd, sr float64, artist, title string) map[string]interface{} {
		return map[string]interface{}{
			"title":                 title,
			"artist":                map[string]interface{}{"name": artist},
			"maximum_bit_depth":     bd,
			"maximum_sampling_rate": sr,
		}
	}
	hires := groupQuality{bestBitDepth: 24, bestSampleRate: 96}
	withRemaster := groupQuality{bestBitDepth: 24, bestSampleRate: 96, hasRemaster: true}

	cases := []struct {
		name       string
		album      map[string]interface{}
		q          groupQuality
		isRemaster bool
		want       bool
	}{
		{"best quality, right artist", album(24, 96, "Pink Floyd", "Animals"), hires, false, true},
		{"lower bit depth", album(16, 96, "Pink Floyd", "Animals"), hires, false, false},
		{"lower sample rate", album(24, 44.1, "Pink Floyd", "Animals"), hires, false, false},
		{"other artist", album(24, 96, "Roger Waters", "Animals"), hires, false, false},
		{"remaster in a group that has one", album(24, 96, "Pink Floyd", "Animals"), withRemaster, true, true},
		{"non-remaster loses to remaster", album(24, 96, "Pink Floyd", "Animals"), withRemaster, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := qualifies(c.album, c.q, c.isRemaster, "Pink Floyd"); got != c.want {
				t.Errorf("qualifies() = %v, want %v", got, c.want)
			}
		})
	}
}

func TestSmartDiscogFilter_RemovesDuplicates(t *testing.T) {
	items := []map[string]interface{}{
		{
			"title":                 "Abbey Road",
			"artist":                map[string]interface{}{"name": "The Beatles"},
			"maximum_bit_depth":     float64(16),
			"maximum_sampling_rate": float64(44.1),
			"id":                    "1",
		},
		{
			"title":                 "Abbey Road (Remastered)",
			"artist":                map[string]interface{}{"name": "The Beatles"},
			"maximum_bit_depth":     float64(24),
			"maximum_sampling_rate": float64(96.0),
			"id":                    "2",
		},
	}
	filtered := smartDiscogFilter("The Beatles", items)
	if len(filtered) != 1 {
		t.Errorf("expected 1 item after filter, got %d", len(filtered))
	}
	// Should keep the hi-res remaster
	if filtered[0]["id"] != "2" {
		t.Errorf("expected hi-res version to win, got id=%v", filtered[0]["id"])
	}
}

func TestSmartDiscogFilter_ExcludesOtherArtists(t *testing.T) {
	items := []map[string]interface{}{
		{
			"title":                 "Solo Album",
			"artist":                map[string]interface{}{"name": "The Beatles"},
			"maximum_bit_depth":     float64(16),
			"maximum_sampling_rate": float64(44.1),
			"id":                    "1",
		},
		{
			"title":                 "Featured Album",
			"artist":                map[string]interface{}{"name": "Other Artist"},
			"maximum_bit_depth":     float64(16),
			"maximum_sampling_rate": float64(44.1),
			"id":                    "2",
		},
	}
	filtered := smartDiscogFilter("The Beatles", items)
	for _, f := range filtered {
		if nestedStr(f, "artist", "name") != "The Beatles" {
			t.Errorf("other artist slipped through: %v", f["title"])
		}
	}
}

// ---- truncateStr test ----

func TestTruncateStr(t *testing.T) {
	// Short string — should be padded to width
	s := truncateStr("Hi", 10)
	if len([]rune(s)) != 10 {
		t.Errorf("expected width 10, got %d: %q", len([]rune(s)), s)
	}
	// Exact length — no change
	s = truncateStr("1234567890", 10)
	if s != "1234567890" {
		t.Errorf("exact length case wrong: %q", s)
	}
	// Too long — should be truncated with ellipsis
	s = truncateStr("This is a long string", 10)
	if len([]rune(s)) != 10 {
		t.Errorf("truncated width expected 10, got %d: %q", len([]rune(s)), s)
	}
	if !strings.HasSuffix(s, "…") {
		t.Errorf("truncated string should end with ellipsis: %q", s)
	}
}

// ---- GetTitle test ----

func TestGetTitle(t *testing.T) {
	tests := []struct {
		name string
		item map[string]interface{}
		want string
	}{
		{"no work", map[string]interface{}{"title": "Song"}, "Song"},
		{"version", map[string]interface{}{"title": "Song", "version": "Live"}, "Song (Live)"},
		{"title already has the version", map[string]interface{}{"title": "Song (Live)", "version": "Live"}, "Song (Live)"},
		{"null work", map[string]interface{}{"title": "Song", "work": nil}, "Song"},
		{"blank work", map[string]interface{}{"title": "Song", "work": "  "}, "Song"},
		{"work goes in front", map[string]interface{}{"title": "Overture", "work": "Il Barbiere di Siviglia"}, "Il Barbiere di Siviglia - Overture"},
		{"version stays on the title", map[string]interface{}{"title": "Ouvertüre", "version": "Live", "work": "Die Zauberflöte"}, "Die Zauberflöte - Ouvertüre (Live)"},
		{"title already names the work", map[string]interface{}{"title": "Die ZAUBERFLÖTE: Ouvertüre", "work": "Die Zauberflöte"}, "Die ZAUBERFLÖTE: Ouvertüre"},
		{"work spelled differently", map[string]interface{}{
			"title": `Waltz No. 1 in E Flat, Op. 18 -"Grande valse brillante"`,
			"work":  `Waltz No.1 in E flat, Op.18 -'Grande valse brillante'`,
		}, `Waltz No. 1 in E Flat, Op. 18 -"Grande valse brillante"`},
		{"work spelled differently, non-ASCII", map[string]interface{}{
			"title": "Die Zauberflöte, K. 620 – “Ouvertüre”",
			"work":  "Die Zauberflöte K.620",
		}, "Die Zauberflöte, K. 620 – “Ouvertüre”"},
		{"a different number is a different work", map[string]interface{}{"title": "Waltz No. 2", "work": "Waltz No.1"}, "Waltz No.1 - Waltz No. 2"},
		{"work of punctuation only", map[string]interface{}{"title": "Song", "work": "-"}, "Song"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := getTitle(tt.item); got != tt.want {
				t.Errorf("getTitle(%v) = %q, want %q", tt.item, got, tt.want)
			}
		})
	}
}

// ---- CleanFormatStr test ----

func TestCleanFormatStr(t *testing.T) {
	tests := []struct {
		format, fileFormat, want string
		wantNote                 bool // the swap discards the template, so it must be announced
	}{
		{"{artist} - {album}.flac", "FLAC", "{artist} - {album}", false},
		{"{artist} - {album}.mp3", "MP3", "{artist} - {album}", false},
		{"{artist} - {album} [{bit_depth}B]", "MP3", "{artist} - {album} ({year}) [MP3]", true},
		{"{artist} - {album}", "FLAC", "{artist} - {album}", false},
		{"{artist} - {album} [{sampling_rate}kHz]", "MP3", "{artist} - {album} ({year}) [MP3]", true},
		{"{artist} - {album} [{bit_depth}B]", "Unknown", "{artist} - {album}", true},
		// {bit_depth} is meaningful for FLAC: keep the template, say nothing.
		{"{artist}/{album} [{bit_depth}B]", "FLAC", "{artist}/{album} [{bit_depth}B]", false},
		// {format} works for every release, so it never triggers the swap.
		{"{artist}/{album} [{format}]", "MP3", "{artist}/{album} [{format}]", false},
	}
	for _, tt := range tests {
		var out bytes.Buffer
		got := cleanFormatStr(&out, tt.format, tt.fileFormat)
		if got != tt.want {
			t.Errorf("cleanFormatStr(%q, %q) = %q, want %q", tt.format, tt.fileFormat, got, tt.want)
		}
		if note := out.Len() > 0; note != tt.wantNote {
			t.Errorf("cleanFormatStr(%q, %q) wrote %q, wantNote = %v", tt.format, tt.fileFormat, out.String(), tt.wantNote)
		}
		if tt.wantNote && !strings.Contains(out.String(), "{format}") {
			t.Errorf("note for (%q, %q) does not point at {format}: %q", tt.format, tt.fileFormat, out.String())
		}
	}
}

// ---- helpers ----

func makeFakeFLAC() []byte {
	// fLaC magic + minimal STREAMINFO block (type=0, last=true, length=34)
	streaminfo := make([]byte, 34) // 34 bytes of zeros is a valid (if empty) STREAMINFO
	header := []byte{
		0x80,             // last block, type 0 (STREAMINFO)
		0x00, 0x00, 0x22, // length = 34
	}
	flac := append([]byte("fLaC"), header...)
	flac = append(flac, streaminfo...)
	// One frame with both checksums right: a download is verified before
	// it is tagged. The zeroed STREAMINFO announces no sample count.
	return appendFakeFrame(flac, 0, 16, false)
}

func tempFile(t *testing.T, pattern string) string {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), pattern)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	return f.Name()
}

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && func() bool {
		for i := 0; i <= len(s)-len(sub); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	}())
}

func containsBytes(data, sub []byte) bool {
	if len(sub) == 0 {
		return true
	}
	for i := 0; i <= len(data)-len(sub); i++ {
		match := true
		for j := range sub {
			if data[i+j] != sub[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// suppress unused import
var _ = filepath.Join

// TestBuildFLACPictureBlock pins the field layout, and specifically that every
// uint32 is big-endian — the FLAC spec's byte order, and the opposite of the
// Vorbis Comment block right next to it in the same file.
func TestBuildFLACPictureBlock(t *testing.T) {
	img := bytes.Repeat([]byte{0xAB}, 300) // >255 so the length bytes disagree LE vs BE
	b := append(flacPictureHeader(len(img)), img...)

	be := binary.BigEndian
	if got := be.Uint32(b[0:4]); got != 3 {
		t.Errorf("picture_type = %d, want 3 (front cover)", got)
	}
	mimeLen := be.Uint32(b[4:8])
	if mimeLen != uint32(len("image/jpeg")) {
		t.Fatalf("mime_length = %d, want %d", mimeLen, len("image/jpeg"))
	}
	if got := string(b[8 : 8+mimeLen]); got != "image/jpeg" {
		t.Errorf("mime = %q, want %q", got, "image/jpeg")
	}

	// desc_length, then four zeroed image properties, then data_length.
	p := 8 + mimeLen
	if got := be.Uint32(b[p : p+4]); got != 0 {
		t.Errorf("desc_length = %d, want 0", got)
	}
	p += 4 + 16 // empty desc + width/height/depth/count
	if got := be.Uint32(b[p : p+4]); got != uint32(len(img)) {
		t.Errorf("data_length = %d, want %d", got, len(img))
	}
	if got := b[p+4:]; !bytes.Equal(got, img) {
		t.Errorf("image payload truncated: %d bytes, want %d", len(got), len(img))
	}
}

// makeFakeMP3 is the MP3 counterpart of makeFakeFLAC: an empty ID3v2.3 header
// followed by one MPEG1 Layer 3 frame header (128 kbps, 44.1 kHz, stereo).
func makeFakeMP3() []byte {
	out := []byte{'I', 'D', '3', 0x03, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}
	return append(out, 0xFF, 0xFB, 0x90, 0x00, 0x00, 0x00, 0x00, 0x00)
}

// A PICTURE block's length is 24 bits. A cover past that used to be written
// with a wrapped length, leaving a FLAC no decoder could parse; now it is left
// out with a warning and the rest of the tags still go in.
func TestTagFLACSkipsOversizedCover(t *testing.T) {
	dir := t.TempDir()
	tmp, final := filepath.Join(dir, ".01.tmp"), filepath.Join(dir, "01.flac")
	if err := os.WriteFile(tmp, makeFakeFLAC(), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cover.jpg"), make([]byte, maxFLACPicture+1), 0644); err != nil {
		t.Fatal(err)
	}
	var warn bytes.Buffer
	tags := map[string]interface{}{"title": "Big Cover"}
	if err := tagFLAC(&warn, vendorName, tmp, dir, final, tags, tags, nil, false, true, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(warn.String(), "could not embed cover") {
		t.Errorf("no warning for an oversized cover, got %q", warn.String())
	}
	out, err := os.ReadFile(final)
	if err != nil {
		t.Fatal(err)
	}
	blocks, _ := walkFLAC(t, out)
	for _, b := range blocks {
		if b.blockType == typePicture {
			t.Error("oversized cover was embedded")
		}
	}
	if !strings.Contains(string(blocks[1].data), "TITLE=Big Cover") {
		t.Error("tags missing after skipping the cover")
	}
}

// vorbisComments decodes a VORBIS_COMMENT block body into its "NAME=value"
// entries, in the order they are stored.
func vorbisComments(t *testing.T, data []byte) []string {
	t.Helper()
	le := binary.LittleEndian
	pos := 4 + int(le.Uint32(data)) // vendor
	n := int(le.Uint32(data[pos:]))
	pos += 4
	var out []string
	for i := 0; i < n; i++ {
		l := int(le.Uint32(data[pos:]))
		pos += 4
		out = append(out, string(data[pos:pos+l]))
		pos += l
	}
	if pos != len(data) {
		t.Fatalf("%d bytes left after %d comments", len(data)-pos, n)
	}
	return out
}

// A name may repeat: each value is a comment of its own, written whole. The
// values hold the separators a join would have used and a split would have
// cut at, and their order is neither alphabetical nor reversed, so sorting
// them shows too.
func TestVorbisTagsHoldSeveralValues(t *testing.T) {
	genres := []string{"Pop/Rock", "Art Songs, Mélodies & Lieder", "Classique→Musique symphonique"}
	tags := vorbisTags{}
	tags.set("TITLE", "Sémiramide")
	tags.set("GENRE", genres...)
	tags.set("ARTIST", "", "Café", "") // empty values are not comments
	tags.set("WORK", "", "")           // and a name with none is not a tag
	tags.set("ALBUM", "First")
	tags.set("ALBUM", "Second") // set replaces, it does not add

	want := []string{
		"ALBUM=Second",
		"ARTIST=Café",
		"GENRE=Pop/Rock",
		"GENRE=Art Songs, Mélodies & Lieder",
		"GENRE=Classique→Musique symphonique",
		"TITLE=Sémiramide",
	}
	if got := tags.lines(); !slices.Equal(got, want) {
		t.Errorf("lines:\n got %q\nwant %q", got, want)
	}
	if _, ok := tags["WORK"]; ok {
		t.Error("WORK is in the tags with no value")
	}

	// And they reach the file that way.
	tmp := tempFile(t, "*.flac")
	if err := os.WriteFile(tmp, makeFakeFLAC(), 0644); err != nil {
		t.Fatal(err)
	}
	if err := writeFLACMeta(tmp, vendorName, tags, nil); err != nil {
		t.Fatal(err)
	}
	blocks, _, err := readFLACBlocks(tmp)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range blocks {
		if b.blockType == typeVorbisComment {
			if got := vorbisComments(t, b.data); !slices.Equal(got, want) {
				t.Errorf("in the file:\n got %q\nwant %q", got, want)
			}
			return
		}
	}
	t.Fatal("no VORBIS_COMMENT block in the file")
}

// A map's order changes from one run to the next, so the writers sort: the
// same track must always be tagged with the same bytes.
func TestTagOrderIsSorted(t *testing.T) {
	names := []string{"ALBUM", "ALBUMARTIST", "ARTIST", "BARCODE", "COMPOSER", "COPYRIGHT", "DATE", "DISCNUMBER", "GENRE", "ISRC", "LABEL", "TITLE", "TRACKNUMBER", "URL", "WORK"}
	frames := []string{"TALB", "TCOM", "TCON", "TCOP", "TIT2", "TPE1", "TPE2", "TPOS", "TRCK", "TYER"}

	// position of each "NAME<sep>" in data, which must come out ascending
	inOrder := func(t *testing.T, data []byte, keys []string, sep string) {
		t.Helper()
		last := -1
		for _, k := range keys {
			at := bytes.Index(data, []byte(k+sep))
			if at < 0 {
				t.Fatalf("%s is missing", k)
			}
			if at < last {
				t.Fatalf("%s comes before the tag that sorts ahead of it", k)
			}
			last = at
		}
	}
	valued := func(keys []string) map[string]string {
		m := map[string]string{}
		for _, k := range keys {
			m[k] = "Café"
		}
		return m
	}

	t.Run("flac", func(t *testing.T) {
		tags := vorbisTags{}
		for _, k := range names {
			tags.set(k, "Café")
		}
		inOrder(t, buildVorbisComment(vendorName, tags), names, "=")
	})
	t.Run("mp3", func(t *testing.T) {
		tmp := tempFile(t, "*.mp3")
		os.WriteFile(tmp, []byte("\xff\xfb\x90\x00audio"), 0644)
		if err := writeID3v23(tmp, valued(frames), false, nil, ""); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(tmp)
		if err != nil {
			t.Fatal(err)
		}
		inOrder(t, data, frames, "")
	})
}

// flacVendor returns the vendor string of a FLAC file's VORBIS_COMMENT block.
func flacVendor(t *testing.T, path string) string {
	t.Helper()
	blocks, _, err := readFLACBlocks(path)
	if err != nil {
		t.Fatalf("read %s: %v", filepath.Base(path), err)
	}
	for _, b := range blocks {
		if b.blockType == typeVorbisComment {
			n := binary.LittleEndian.Uint32(b.data)
			return string(b.data[4 : 4+n])
		}
	}
	t.Fatalf("%s has no VORBIS_COMMENT block", filepath.Base(path))
	return ""
}

// The vendor string says which version tagged the file, in both flows: it is
// what tells the files tagged before a change to the tags from the rest.
func TestIntegration_VendorNamesTheVersion(t *testing.T) {
	cases := []struct {
		name, version, want string
	}{
		{"release", "v9.8.7", "qobuz-dl-go v9.8.7"},
		{"no version", "", "qobuz-dl-go"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := newFakeQobuz(t, threeTracks())
			d, dir := newTestDownloader(t, q, func(o *Options) { o.Version = c.version })
			if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
				t.Fatal(err)
			}
			if err := d.downloadTrackBatch(context.Background(), 1, func(context.Context, int) (string, error) { return "102", nil }, false, dir)[0].err; err != nil {
				t.Fatal(err)
			}
			album := filepath.Join(dir, "Test Artist - Test Album")
			for _, f := range []string{"1. First Song.flac", "02. Second Song.flac"} {
				if got := flacVendor(t, filepath.Join(album, f)); got != c.want {
					t.Errorf("%s: vendor = %q, want %q", f, got, c.want)
				}
			}
		})
	}
}
