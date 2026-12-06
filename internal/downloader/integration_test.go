package downloader

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhiguangwang/qobuz-dl-go/v2/internal/api"
)

// Integration tests for the album/track download flow: a fake Qobuz API plus a
// file server, driven through the real Downloader. They cover what the unit
// tests cannot — that metadata, path building, the worker pool, tagging and
// the downloads DB actually fit together.

const qobuzBase = "https://www.qobuz.com/api.json/0.2/"

// rewriteTransport redirects Qobuz API calls to the test server. File URLs are
// already absolute test-server URLs, so they pass through untouched.
type rewriteTransport struct {
	target  string // e.g. srv.URL + "/api.json/0.2/"
	wrapped http.RoundTripper
}

func (rt *rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if raw := req.URL.String(); strings.HasPrefix(raw, qobuzBase) {
		u, err := url.Parse(rt.target + strings.TrimPrefix(raw, qobuzBase))
		if err != nil {
			return nil, err
		}
		req = req.Clone(req.Context())
		req.URL = u
		req.Host = u.Host
	}
	return rt.wrapped.RoundTrip(req)
}

// fakeTrack is the subset of a Qobuz track object the downloader reads.
type fakeTrack struct {
	ID          int
	Title       string
	Number      int
	MediaNumber int // 0 leaves media_number out of the track object
	Performer   string
}

// fakeQobuz serves album metadata, file URLs, audio bytes and cover art.
type fakeQobuz struct {
	srv    *httptest.Server
	tracks []fakeTrack

	// knobs for the failure-path tests
	noFileURLFor map[int]bool // track IDs that fail track/getFileUrl
	sampleOnly   map[int]bool // track IDs returned as unstreamable samples
	onlyQuality  int          // when set, every other format_id fails (quality fallback path)
	zeroRateFor  map[int]bool // track IDs served with sampling_rate 0 (nothing usable)
	// degraded answers 200 with a response that holds no full track — a
	// "preview", a "zero-rate" or a "no-url" one — for format_ids above
	// degradeAbove, and the normal response at or below it. "cut" is a
	// normal response whose audio sends 1 byte and hangs up, as the CDN did
	// for album 0060254736219.
	degraded     map[int]string
	degradeAbove int
	audioPad     int64         // extra audio bytes per file, for the memory benchmarks
	padFor       map[int]int64 // track ID → its own audioPad

	// knobs for the latency benchmarks (bench_test.go). apiDelay is added to
	// every API answer — a warm call to www.qobuz.com measured 145–320 ms,
	// median ~180 ms. audioRate caps each audio response in bytes/s, the
	// per-connection CDN limit the worker pool exists to work around.
	apiDelay  time.Duration
	audioRate int64

	firstAudio atomic.Int64 // UnixNano of the first audio request; 0 until then
	fileHits   atomic.Int64 // audio files actually served
	inFlight   atomic.Int64 // audio responses being written right now
	peakFlight atomic.Int64 // the most there ever were at once
	mu         sync.Mutex
	seenURLs   []string
	fileReqs   []string     // "trackID@format_id" of every track/getFileUrl request
	genreFail  map[int]bool // genre IDs that genre/get answers 404 for
	genreReqs  []string     // the genre_id of every genre/get request
	gone       map[int]int  // track ID → audio requests still to answer 410 Gone, as for an expired link
	damaged    map[int]int  // track ID → audio responses still to send whole but with one byte wrong
	blockAll   bool         // every API request answers 403 USER_BLOCKED
	blockLink  map[int]bool // track IDs whose track/getFileUrl answers 403 USER_BLOCKED
	clients    []string     // "path|User-Agent|Sec-Ch-Ua|-Mobile|-Platform" of every request, whatever it was for
	// description is the album's "description", in album/get and in the album
	// of track/get. Empty by default, as for an album that has none.
	description string
	albumBody   []byte // the last album/get response, as sent
	// sizedCover names the cover as Qobuz does, ".../cover_600.jpg", with the
	// original beside it as "cover_org.jpg". Off, the cover has one size.
	sizedCover bool
	smallFails bool // the 600 px cover answers 500
}

func newFakeQobuz(t testing.TB, tracks []fakeTrack) *fakeQobuz {
	t.Helper()
	q := &fakeQobuz{
		tracks:       tracks,
		noFileURLFor: map[int]bool{},
		sampleOnly:   map[int]bool{},
		zeroRateFor:  map[int]bool{},
		degraded:     map[int]string{},
		gone:         map[int]int{},
		damaged:      map[int]int{},
		padFor:       map[int]int64{},
		genreFail:    map[int]bool{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api.json/0.2/genre/get", q.handleGenreGet)
	mux.HandleFunc("/api.json/0.2/album/get", q.handleAlbumGet)
	mux.HandleFunc("/api.json/0.2/track/getFileUrl", q.handleFileURL)
	mux.HandleFunc("/api.json/0.2/track/get", q.handleTrackGet)
	mux.HandleFunc("/api.json/0.2/album/search", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]interface{}{"albums": map[string]interface{}{"items": []interface{}{
			map[string]interface{}{"id": "alb1", "title": "Test Album", "duration": float64(60), "artist": map[string]interface{}{"name": "Test Artist"}},
		}}})
	})
	// track/search finds the first track whose title the query contains.
	mux.HandleFunc("/api.json/0.2/track/search", func(w http.ResponseWriter, r *http.Request) {
		q.record(r.URL.Path)
		items := []interface{}{}
		for _, tr := range q.tracks {
			if strings.Contains(r.URL.Query().Get("query"), tr.Title) {
				items = append(items, map[string]interface{}{"id": float64(tr.ID), "title": tr.Title})
				break
			}
		}
		writeJSON(w, map[string]interface{}{"tracks": map[string]interface{}{"items": items}})
	})
	mux.HandleFunc("/audio/", q.handleAudio)
	mux.HandleFunc("/img/cover.jpg", func(w http.ResponseWriter, r *http.Request) {
		q.record(r.URL.Path)
		w.Header().Set("Content-Type", "image/jpeg")
		w.Write([]byte{0xFF, 0xD8, 0xFF, 0xE0, 'J', 'F', 'I', 'F', 0xFF, 0xD9})
	})
	mux.HandleFunc("/img/cover_600.jpg", func(w http.ResponseWriter, r *http.Request) {
		q.record(r.URL.Path)
		if q.smallFails {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Write(fakeSmallCover)
	})
	mux.HandleFunc("/img/cover_org.jpg", func(w http.ResponseWriter, r *http.Request) {
		q.record(r.URL.Path)
		w.Write(fakeOrgCover)
	})
	q.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q.mu.Lock()
		q.clients = append(q.clients, r.URL.Path+"|"+r.Header.Get("User-Agent")+"|"+r.Header.Get("Sec-Ch-Ua")+
			"|"+r.Header.Get("Sec-Ch-Ua-Mobile")+"|"+r.Header.Get("Sec-Ch-Ua-Platform"))
		q.mu.Unlock()
		if q.blockAll && strings.HasPrefix(r.URL.Path, "/api.json/") {
			q.record(r.URL.Path)
			writeBlocked(w)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(q.srv.Close)
	return q
}

// The two sizes of a sizedCover, told apart by their bytes.
var (
	fakeSmallCover = []byte{0xFF, 0xD8, 0xFF, 0xE0, 's', 'm', 'a', 'l', 'l', 0xFF, 0xD9}
	fakeOrgCover   = append([]byte{0xFF, 0xD8, 0xFF, 0xE0, 'o', 'r', 'g'}, make([]byte, 4096)...)
)

// coverURL is the album's image.large.
func (q *fakeQobuz) coverURL() string {
	if q.sizedCover {
		return q.srv.URL + "/img/cover_600.jpg"
	}
	return q.srv.URL + "/img/cover.jpg"
}

func (q *fakeQobuz) record(path string) {
	q.mu.Lock()
	q.seenURLs = append(q.seenURLs, path)
	q.mu.Unlock()
}

// count returns how many requests hit an endpoint suffix so far.
func (q *fakeQobuz) count(suffix string) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	n := 0
	for _, u := range q.seenURLs {
		if strings.HasSuffix(u, suffix) {
			n++
		}
	}
	return n
}

func (q *fakeQobuz) handleAlbumGet(w http.ResponseWriter, r *http.Request) {
	q.record(r.URL.Path)
	time.Sleep(q.apiDelay)
	if r.URL.Query().Get("album_id") == "gone" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	items := make([]interface{}, 0, len(q.tracks))
	for _, tr := range q.tracks {
		items = append(items, map[string]interface{}{
			"id":                    float64(tr.ID),
			"title":                 tr.Title,
			"track_number":          float64(tr.Number),
			"maximum_bit_depth":     float64(24),
			"maximum_sampling_rate": float64(96),
			"streamable":            true,
			"performer":             map[string]interface{}{"name": tr.Performer},
		})
		if tr.MediaNumber != 0 {
			items[len(items)-1].(map[string]interface{})["media_number"] = float64(tr.MediaNumber)
		}
	}
	body, _ := json.Marshal(map[string]interface{}{
		"id":                    "alb1",
		"title":                 "Test Album",
		"streamable":            true,
		"release_date_original": "2021-05-04",
		"tracks_count":          float64(len(q.tracks)),
		"artist":                map[string]interface{}{"name": "Test Artist"},
		"image":                 map[string]interface{}{"large": q.coverURL()},
		"description":           q.description,
		"tracks":                map[string]interface{}{"items": items},
		"genre":                 fakeGenre(),
		"genres_list":           fakeGenresList(),
	})
	// On one line, as Qobuz answers, and opening with a key out of order and
	// an id too long for a float64: album.json is this body with its
	// whitespace changed, which encoding the decoded album would not give back.
	body = append([]byte(`{"zz_sent_first":12345678901234567890,`), body[1:]...)
	q.mu.Lock()
	q.albumBody = body
	q.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.Write(body)
}

// The fake album's genre, as Qobuz sends one: the album's own genre named,
// its ancestry as ids from the root down, and genres_list with the same
// levels in French. The names hold what a join or a split would trip on, and
// their order is neither alphabetical nor its reverse.
var fakeGenreNames = map[int]string{10: "Pop/Rock", 37: "Art Songs, Mélodies & Lieder", 41: "Overtures"}

func fakeGenre() map[string]interface{} {
	return map[string]interface{}{
		"id": float64(41), "name": fakeGenreNames[41], "slug": "ouvertures",
		"path": []interface{}{float64(10), float64(37), float64(41)},
	}
}

func fakeGenresList() []interface{} {
	return []interface{}{"Classique", "Classique→Musique symphonique", "Classique→Musique symphonique→Ouvertures"}
}

// handleGenreGet serves genre/get. Its path runs from the genre up to the
// root, the reverse of the one inside an album, as the real one does.
func (q *fakeQobuz) handleGenreGet(w http.ResponseWriter, r *http.Request) {
	q.record(r.URL.Path)
	time.Sleep(q.apiDelay)
	var n int
	fmt.Sscanf(r.URL.Query().Get("genre_id"), "%d", &n)
	q.mu.Lock()
	q.genreReqs = append(q.genreReqs, r.URL.Query().Get("genre_id"))
	fail := q.genreFail[n]
	q.mu.Unlock()
	name, ok := fakeGenreNames[n]
	if fail || !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	up := map[int][]interface{}{10: {float64(10)}, 37: {float64(37), float64(10)}, 41: {float64(41), float64(37), float64(10)}}
	writeJSON(w, map[string]interface{}{"id": float64(n), "name": name, "path": up[n]})
}

// handleTrackGet serves track/get: one track with its album, the shape
// downloadTrackByID reads for playlists and the CSV import.
func (q *fakeQobuz) handleTrackGet(w http.ResponseWriter, r *http.Request) {
	q.record(r.URL.Path)
	time.Sleep(q.apiDelay)
	var n int
	fmt.Sscanf(r.URL.Query().Get("track_id"), "%d", &n)
	for _, tr := range q.tracks {
		if tr.ID != n {
			continue
		}
		writeJSON(w, map[string]interface{}{
			"id":           float64(tr.ID),
			"title":        tr.Title,
			"track_number": float64(tr.Number),
			"performer":    map[string]interface{}{"name": tr.Performer},
			"album": map[string]interface{}{
				"title":                 "Test Album",
				"release_date_original": "2021-05-04",
				"tracks_count":          float64(len(q.tracks)),
				"artist":                map[string]interface{}{"name": "Test Artist"},
				"image":                 map[string]interface{}{"large": q.coverURL()},
				"description":           q.description,
				"genre":                 fakeGenre(),
				"genres_list":           fakeGenresList(),
			},
		})
		return
	}
	w.WriteHeader(http.StatusNotFound)
}

func (q *fakeQobuz) handleFileURL(w http.ResponseWriter, r *http.Request) {
	q.record(r.URL.Path)
	time.Sleep(q.apiDelay)
	id := r.URL.Query().Get("track_id")
	var n int
	fmt.Sscanf(id, "%d", &n)

	var fid int
	fmt.Sscanf(r.URL.Query().Get("format_id"), "%d", &fid)
	q.mu.Lock()
	q.fileReqs = append(q.fileReqs, fmt.Sprintf("%d@%d", n, fid))
	q.mu.Unlock()
	if q.blockLink[n] {
		writeBlocked(w)
		return
	}
	if q.onlyQuality != 0 && fid != q.onlyQuality {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]interface{}{"message": "not available at this quality"})
		return
	}

	if q.noFileURLFor[n] {
		w.WriteHeader(http.StatusBadRequest)
		writeJSON(w, map[string]interface{}{"message": "no file url"})
		return
	}
	ext := "flac"
	if fid == 5 {
		ext = "mp3"
	}
	resp := map[string]interface{}{
		"track_id":      float64(n),
		"format_id":     float64(fid),
		"bit_depth":     float64(24),
		"sampling_rate": float64(96),
		"url":           fmt.Sprintf("%s/audio/%d.%s", q.srv.URL, n, ext),
	}
	if q.zeroRateFor[n] {
		resp["bit_depth"], resp["sampling_rate"] = float64(0), float64(0)
	}
	if q.sampleOnly[n] {
		// A preview carries preview-quality numbers, so a caller that reads
		// the format off a sample gets the wrong answer, not just a useless one.
		resp["sample"] = true
		resp["bit_depth"], resp["sampling_rate"] = float64(16), float64(44.1)
	}
	if fid > q.degradeAbove {
		switch q.degraded[n] {
		case "preview":
			resp["sample"] = true
		case "zero-rate":
			resp["bit_depth"], resp["sampling_rate"] = float64(0), float64(0)
		case "no-url":
			delete(resp, "url")
		case "cut":
			resp["url"] = fmt.Sprintf("%s/audio/cut/%d.%s", q.srv.URL, n, ext)
		}
	}
	writeJSON(w, resp)
}

func (q *fakeQobuz) handleAudio(w http.ResponseWriter, r *http.Request) {
	var n int
	fmt.Sscanf(strings.TrimSuffix(path.Base(r.URL.Path), path.Ext(r.URL.Path)), "%d", &n)
	q.mu.Lock()
	expired := q.gone[n] > 0
	if expired {
		q.gone[n]--
	}
	damaged := !expired && q.damaged[n] > 0
	if damaged {
		q.damaged[n]--
	}
	q.mu.Unlock()
	if expired {
		http.Error(w, "Gone", http.StatusGone)
		return
	}
	q.record(r.URL.Path)
	q.fileHits.Add(1)
	q.firstAudio.CompareAndSwap(0, time.Now().UnixNano())
	now := q.inFlight.Add(1)
	defer q.inFlight.Add(-1)
	for peak := q.peakFlight.Load(); now > peak && !q.peakFlight.CompareAndSwap(peak, now); peak = q.peakFlight.Load() {
	}
	pad, isFLAC := q.audioPad, !strings.HasSuffix(r.URL.Path, ".mp3")
	if p, ok := q.padFor[n]; ok {
		pad = p
	}
	body, ctype := fakeTrackHead(n), "audio/flac"
	if !isFLAC {
		body, ctype = makeFakeMP3(), "audio/mpeg"
	}
	if damaged {
		body[len(body)-3] ^= 0x01 // inside the audio; the length still adds up
	}
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Length", fmt.Sprint(int64(len(body))+pad))
	if strings.Contains(r.URL.Path, "/cut/") {
		w.Write(body[:1]) // short of Content-Length: net/http drops the conn
		return
	}
	w.Write(body)
	start, sent := time.Now(), int64(0)
	eachPadFrame(n, isFLAC, pad, func(frame []byte) {
		if q.audioRate > 0 {
			// Paced against the start, not chunk by chunk, so sleep
			// granularity does not drift the rate. Each chunk leaves when
			// the rate would have delivered it, so the response ends with
			// its last byte: sleeping after it kept this handler in flight
			// while the client, done, was already asking for the next file.
			sent += int64(len(frame))
			time.Sleep(time.Until(start.Add(time.Duration(sent * int64(time.Second) / q.audioRate))))
		}
		w.Write(frame)
	})
}

// fakeTrackHead is the start of the FLAC file served for a track: the
// metadata and a first frame filled with the track's number, so that one
// track's audio is not another's.
func fakeTrackHead(track int) []byte {
	head := makeFakeFLAC()
	return appendFilledFrame(head[:len(head)-16], 0, 16, false, byte(track))
}

// eachPadFrame hands emit the pad bytes that follow a track's head, a piece
// at a time and from one small buffer, so the server's own allocations stay
// out of the client's memory numbers. For FLAC they are more frames, each
// numbered after the last and filled like the first: the client checks
// them all.
func eachPadFrame(track int, isFLAC bool, pad int64, emit func(frame []byte)) {
	const frameSize = 32 << 10
	var frame []byte
	for left, number := pad, uint64(1); left > 0; number++ {
		k := int64(frameSize)
		if left < 2*frameSize {
			k = left // the last frame takes what is left, never a stub
		}
		left -= k
		if isFLAC {
			frame = appendFilledFrame(frame[:0], number, int(k), false, byte(track))
		} else {
			frame = append(frame[:0], make([]byte, k)...)
		}
		emit(frame)
	}
}

// servedAudio is every audio frame the fake serves for a FLAC track.
func servedAudio(track int, pad int64) []byte {
	head := fakeTrackHead(track)
	audio := bytes.Clone(head[len(head)-16:])
	eachPadFrame(track, true, pad, func(frame []byte) { audio = append(audio, frame...) })
	return audio
}

// writeBlocked answers as Qobuz does once it has blocked the account.
func writeBlocked(w http.ResponseWriter) {
	w.WriteHeader(http.StatusForbidden)
	writeJSON(w, map[string]interface{}{
		"status": "error", "code": float64(403), "message": "Account is blocked", "error_code": "USER_BLOCKED",
	})
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// wantFailedTracks checks how an album download ended: with no error when
// every track arrived, and with an incompleteError counting the ones that
// did not otherwise. Any other error is the album itself failing.
func wantFailedTracks(t *testing.T, err error, want int) {
	t.Helper()
	var inc *incompleteError
	switch {
	case err == nil && want == 0:
	case errors.As(err, &inc) && inc.failed == want:
	default:
		t.Fatalf("downloadAlbum: %v, want %d failed tracks", err, want)
	}
}

// newTestDownloader wires a Downloader to the fake server. opts is applied on
// top of sensible defaults so each test only states what it cares about.
func newTestDownloader(t testing.TB, q *fakeQobuz, tweak func(*Options)) (*Downloader, string) {
	t.Helper()
	dir := t.TempDir()

	hc := q.srv.Client()
	hc.Transport = &rewriteTransport{target: q.srv.URL + "/api.json/0.2/", wrapped: hc.Transport}
	c := api.NewWithHTTP("appid", []string{"secret"}, hc)
	c.UAT, c.UserID, c.Secret = "token", "1", "secret"

	opts := Options{
		Directory:    dir,
		Quality:      7,
		Workers:      3,
		NoDB:         true,
		NoCover:      false,
		FolderFormat: "{artist} - {album}",
		TrackFormat:  "{tracknumber}. {tracktitle}",
	}
	if tweak != nil {
		tweak(&opts)
	}
	d, err := New(c, opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return d, dir
}

// captureStdout returns what fn wrote to stdout. A pipe is not a terminal, so
// this is also what running with "> log.txt" looks like.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	out := make(chan []byte)
	go func() { b, _ := io.ReadAll(r); out <- b }()
	fn()
	os.Stdout = stdout
	w.Close()
	return string(<-out)
}

// relFiles lists every file under root, as slash-separated relative paths.
func relFiles(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	sort.Strings(out)
	return out
}

// trackFiles is relFiles without the album.json every album folder gets: for
// the tests whose subject is which tracks reached the disk.
func trackFiles(t *testing.T, root string) []string {
	t.Helper()
	return slices.DeleteFunc(relFiles(t, root), func(f string) bool { return path.Base(f) == albumFile })
}

func threeTracks() []fakeTrack {
	return []fakeTrack{
		{ID: 101, Title: "First Song", Number: 1, MediaNumber: 1, Performer: "Test Artist"},
		{ID: 102, Title: "Second Song", Number: 2, MediaNumber: 1, Performer: "Test Artist"},
		{ID: 103, Title: "Third Song", Number: 3, MediaNumber: 1, Performer: "Test Artist"},
	}
}

// ---- tests --------------------------------------------------------------

func TestIntegration_DownloadAlbum(t *testing.T) {
	q := newFakeQobuz(t, threeTracks())
	d, dir := newTestDownloader(t, q, nil)

	if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
		t.Fatalf("downloadAlbum: %v", err)
	}

	want := []string{
		"Test Artist - Test Album/1. First Song.flac",
		"Test Artist - Test Album/2. Second Song.flac",
		"Test Artist - Test Album/3. Third Song.flac",
		"Test Artist - Test Album/album.json",
		"Test Artist - Test Album/cover.jpg",
	}
	got := relFiles(t, dir)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("files on disk:\ngot:\n  %s\nwant:\n  %s",
			strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}

	// No .tmp leftovers: downloadAndTag must rename, not copy.
	for _, f := range got {
		if strings.Contains(f, ".tmp") {
			t.Errorf("temporary file left behind: %s", f)
		}
	}

	// One link per track: each call costs ~180 ms against the real API, and
	// resolveFormat's answer for the first track used to be asked for again.
	if want := []string{"101@7", "102@7", "103@7"}; !slices.Equal(q.fileReqs, want) {
		t.Errorf("getFileUrl requests = %v, want %v", q.fileReqs, want)
	}
}

// TestIntegration_AlbumDescription: an album's description is saved as
// description.txt next to the cover, byte for byte; an album without one gets
// no file, and a file already there is kept.
func TestIntegration_AlbumDescription(t *testing.T) {
	const text = "<p>Enregistré à Reykjavík, une chanson par jour.</p>\n<p>Café</p>"
	file := "Test Artist - Test Album/" + descFile
	album := func(d *Downloader, dir string) error { return d.downloadAlbum(context.Background(), "alb1", dir) }
	track := func(d *Downloader, dir string) error {
		return d.DownloadURLs(context.Background(), []string{"https://open.qobuz.com/track/102"})
	}
	cases := []struct {
		name        string
		description string
		existing    string // what description.txt holds before the run, if anything
		run         func(*Downloader, string) error
		want        string // its content after the run; "" for no file
	}{
		{"album", text, "", album, text},
		{"single track", text, "", track, text},
		{"no description", "", "", album, ""},
		{"only whitespace", " \n\t", "", album, ""},
		{"already there", text, "my own notes", album, "my own notes"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := newFakeQobuz(t, threeTracks())
			q.description = c.description
			d, dir := newTestDownloader(t, q, nil)
			path := filepath.Join(dir, filepath.FromSlash(file))
			if c.existing != "" {
				if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(c.existing), 0644); err != nil {
					t.Fatal(err)
				}
			}
			var err error
			captureStdout(t, func() { err = c.run(d, dir) })
			if err != nil {
				t.Fatalf("run: %v", err)
			}
			got, err := os.ReadFile(path)
			if c.want == "" {
				if err == nil {
					t.Errorf("%s was written with %q", descFile, got)
				}
			} else if err != nil || string(got) != c.want {
				t.Errorf("%s = %q (err %v), want %q", descFile, got, err, c.want)
			}
			for _, f := range relFiles(t, dir) {
				if strings.Contains(f, ".tmp") {
					t.Errorf("temporary file left behind: %s", f)
				}
			}
		})
	}
}

// TestIntegration_AlbumJSON: an album download leaves the album/get response
// as album.json in the album folder, indented by two spaces and otherwise as
// it was sent, replacing an earlier one.
// With MetaOnly it is all the run writes, and all it asks for besides the
// link that names the folder; a track or a playlist is refused. With NoFolder
// too it goes straight into the directory, that link is not asked for, and
// only an album is taken.
func TestIntegration_AlbumJSON(t *testing.T) {
	const albumURL = "https://open.qobuz.com/album/alb1"
	inFolder := "Test Artist - Test Album/" + albumFile
	cases := []struct {
		name      string
		metaOnly  bool
		noFolder  bool
		existing  string
		url       string
		wantErr   string
		wantFiles []string
	}{
		{"download", false, false, "", albumURL, "", []string{
			"Test Artist - Test Album/1. First Song.flac",
			"Test Artist - Test Album/2. Second Song.flac",
			"Test Artist - Test Album/3. Third Song.flac",
			inFolder,
			"Test Artist - Test Album/cover.jpg",
			"Test Artist - Test Album/description.txt",
		}},
		{"download replaces an earlier one", false, false, `{"old":true}`, albumURL, "", nil},
		{"meta only", true, false, "", albumURL, "", []string{inFolder}},
		{"meta only replaces an earlier one", true, false, `{"old":true}`, albumURL, "", []string{inFolder}},
		{"meta only, track", true, false, "", "https://open.qobuz.com/track/102", "track has no album.json", []string{}},
		{"meta only, playlist", true, false, "", "https://open.qobuz.com/playlist/7", "playlist has no album.json", []string{}},
		{"no folder", true, true, "", albumURL, "", []string{albumFile}},
		{"no folder replaces an earlier one", true, true, `{"old":true}`, albumURL, "", []string{albumFile}},
		{"no folder, artist", true, true, "", "https://open.qobuz.com/artist/55", "single album URL", []string{}},
		{"no folder, label", true, true, "", "https://open.qobuz.com/label/9", "single album URL", []string{}},
		{"no folder, track", true, true, "", "https://open.qobuz.com/track/102", "track has no album.json", []string{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := newFakeQobuz(t, threeTracks())
			q.description = "<p>Café</p>"
			d, dir := newTestDownloader(t, q, func(o *Options) { o.MetaOnly, o.NoFolder = c.metaOnly, c.noFolder })
			file := inFolder
			if c.noFolder {
				file = albumFile
			}
			path := filepath.Join(dir, filepath.FromSlash(file))
			if c.existing != "" {
				if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(c.existing), 0644); err != nil {
					t.Fatal(err)
				}
			}
			var err error
			captureStdout(t, func() { err = d.HandleURL(context.Background(), c.url) })
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("err = %v, want one saying %q", err, c.wantErr)
				}
				if n := len(q.seenURLs); n != 0 {
					t.Errorf("%d requests were made: %v", n, q.seenURLs)
				}
			} else {
				if err != nil {
					t.Fatalf("run: %v", err)
				}
				got, err := os.ReadFile(path)
				if err != nil {
					t.Fatalf("read %s: %v", albumFile, err)
				}
				// Nothing but whitespace differs from what was sent...
				var compact bytes.Buffer
				if err := json.Compact(&compact, got); err != nil || len(q.albumBody) == 0 || !bytes.Equal(compact.Bytes(), q.albumBody) {
					t.Errorf("%s (err %v) without its whitespace:\n%s\nwant the response:\n%s", albumFile, err, compact.Bytes(), q.albumBody)
				}
				// ...and the whitespace is two spaces a level, one newline at the end.
				for _, want := range []string{
					"{\n  \"zz_sent_first\": 12345678901234567890,\n  \"",
					"\n  \"artist\": {\n    \"name\": \"Test Artist\"\n  },\n",
				} {
					if !bytes.Contains(got, []byte(want)) {
						t.Errorf("%s lacks %q:\n%s", albumFile, want, got)
					}
				}
				if !bytes.HasSuffix(got, []byte("\n}\n")) || bytes.HasSuffix(got, []byte("\n\n")) {
					t.Errorf("%s ends in %q, want one newline after the brace", albumFile, got[max(0, len(got)-4):])
				}
			}
			if files := relFiles(t, dir); c.wantFiles != nil && !slices.Equal(files, c.wantFiles) {
				t.Errorf("files = %v, want %v", files, c.wantFiles)
			}
			if !c.metaOnly {
				return
			}
			if n := q.fileHits.Load(); n != 0 {
				t.Errorf("%d audio files were downloaded", n)
			}
			if n := q.count("/img/cover.jpg") + len(q.genreReqs); n != 0 {
				t.Errorf("%d cover and genre requests, want none", n)
			}
			// The link is only asked for to name the folder.
			wantLinks := 1
			if c.noFolder || c.wantErr != "" {
				wantLinks = 0
			}
			if n := q.count("/track/getFileUrl"); n != wantLinks {
				t.Errorf("%d track/getFileUrl requests, want %d", n, wantLinks)
			}
		})
	}
}

// TestIntegration_EveryRequestNamesTheSameClient: the API calls, the audio
// and the cover all carry the same User-Agent and Sec-Ch-Ua headers. The audio and
// the extras used to go out as "Go-http-client/1.1" next to an API that
// claimed to be a browser.
func TestIntegration_EveryRequestNamesTheSameClient(t *testing.T) {
	q := newFakeQobuz(t, threeTracks())
	d, dir := newTestDownloader(t, q, nil)

	if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
		t.Fatalf("downloadAlbum: %v", err)
	}

	const (
		ua   = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/158.0.0.0 Safari/537.36"
		chUa = `"Chromium";v="158", "Not.A/Brand";v="24", "Google Chrome";v="158"`
	)
	q.mu.Lock()
	defer q.mu.Unlock()
	kinds := map[string]bool{}
	for _, c := range q.clients {
		path, headers, _ := strings.Cut(c, "|")
		if headers != ua+"|"+chUa+`|?0|"Windows"` {
			t.Errorf("%s was sent with %q", path, headers)
		}
		switch {
		case strings.HasPrefix(path, "/api.json/"):
			kinds["api"] = true
		case strings.Contains(path, "cover"):
			kinds["cover"] = true
		default:
			kinds["audio"] = true
		}
	}
	// A kind that never shows up was not checked.
	for _, k := range []string{"api", "audio", "cover"} {
		if !kinds[k] {
			t.Errorf("no %s request reached the server: %v", k, q.clients)
		}
	}
}

// TestIntegration_BlockedAccountStopsTheAlbum: Qobuz blocks the account
// between two tracks. The album stops there — no lower quality is asked for,
// no later track — and what comes back is the block itself, not an album that
// lacks some tracks.
func TestIntegration_BlockedAccountStopsTheAlbum(t *testing.T) {
	q := newFakeQobuz(t, threeTracks())
	q.blockLink = map[int]bool{102: true}
	d, dir := newTestDownloader(t, q, func(o *Options) { o.NoCover = true })

	err := d.downloadAlbum(context.Background(), "alb1", dir)
	var blocked *api.BlockedError
	var inc *incompleteError
	if !errors.As(err, &blocked) || errors.As(err, &inc) {
		t.Fatalf("downloadAlbum: %v, want the BlockedError alone", err)
	}
	// Unwrapped: "at 24-bit…, and no lower quality is available" is not why.
	if err.Error() != blocked.Error() {
		t.Errorf("downloadAlbum: %q, want %q", err, blocked)
	}
	// 102 once, at the quality asked for; 103 never.
	if want := []string{"101@7", "102@7"}; !slices.Equal(q.fileReqs, want) {
		t.Errorf("getFileUrl requests = %v, want %v", q.fileReqs, want)
	}
	// The track that had its link before the block is kept.
	want := []string{"Test Artist - Test Album/1. First Song.flac"}
	if got := trackFiles(t, dir); !slices.Equal(got, want) {
		t.Errorf("files = %v, want %v", got, want)
	}

	// And the client asks for nothing more, here or anywhere else.
	before := q.count("album/get")
	if _, err := d.Client.GetAlbumMeta(context.Background(), "alb1"); !errors.As(err, &blocked) {
		t.Errorf("a call after the block: %v, want a BlockedError", err)
	}
	if got := q.count("album/get"); got != before {
		t.Errorf("album/get was requested %d more times after the block", got-before)
	}
}

// TestIntegration_BlockedAccountStopsTheRun: every flow that carries on past
// a failure stops at a blocked account instead of asking for the next item.
func TestIntegration_BlockedAccountStopsTheRun(t *testing.T) {
	q := newFakeQobuz(t, threeTracks())
	q.blockAll = true
	d, dir := newTestDownloader(t, q, nil)

	err := d.DownloadURLs(context.Background(), []string{
		"https://open.qobuz.com/album/alb1",
		"https://open.qobuz.com/album/alb1",
		"https://open.qobuz.com/track/101",
	})
	var blocked *api.BlockedError
	if !errors.As(err, &blocked) {
		t.Fatalf("DownloadURLs: %v, want a BlockedError", err)
	}
	if !d.Client.Blocked() {
		t.Error("Client.Blocked() = false: the CLI's notice would not be printed")
	}
	// Said once, not once per URL left.
	if strings.Contains(err.Error(), "\n") {
		t.Errorf("DownloadURLs went on past the block:\n%v", err)
	}
	q.mu.Lock()
	seen := slices.Clone(q.seenURLs)
	q.mu.Unlock()
	if len(seen) != 1 {
		t.Errorf("API requests = %v, want the first one only", seen)
	}
	if got := relFiles(t, dir); len(got) != 0 {
		t.Errorf("files = %v, want none", got)
	}
}

// TestIntegration_TracksAreTagged checks the downloaded file really went
// through tagFLAC — a rename-only path would still produce the right names.
func TestIntegration_TracksAreTagged(t *testing.T) {
	q := newFakeQobuz(t, threeTracks()[:1])
	d, dir := newTestDownloader(t, q, nil)

	if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
		t.Fatalf("downloadAlbum: %v", err)
	}

	path := filepath.Join(dir, "Test Artist - Test Album", "1. First Song.flac")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read track: %v", err)
	}
	if string(data[:4]) != "fLaC" {
		t.Fatalf("not a FLAC file: % x", data[:4])
	}
	for _, want := range []string{"First Song", "Test Album", "Test Artist"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("Vorbis comments missing %q", want)
		}
	}
}

// TestIntegration_SkipsUnavailableTracks covers the two guards in
// collectTrackJobs: a failed track/getFileUrl and a sample-only response.
// Neither may abort the album.
func TestIntegration_SkipsUnavailableTracks(t *testing.T) {
	q := newFakeQobuz(t, threeTracks())
	q.noFileURLFor[102] = true
	q.sampleOnly[103] = true

	d, dir := newTestDownloader(t, q, func(o *Options) {
		o.QualityFallback = false // otherwise 102 retries at other qualities
		o.NoCover = true
	})

	// The album goes on without them, and ends saying it lacks two tracks.
	wantFailedTracks(t, d.downloadAlbum(context.Background(), "alb1", dir), 2)

	want := []string{"Test Artist - Test Album/1. First Song.flac"}
	if got := trackFiles(t, dir); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("files = %v, want %v", got, want)
	}
}

// Issue #12: a track that would not download at 7 came down fine at 6. Qobuz
// rarely refuses a quality with an HTTP error; it answers 200 with something
// that holds no full track, and each of those used to skip the track silently,
// bypassing the fallback that only ran on errors.
func TestIntegration_FallbackOnDegradedResponse(t *testing.T) {
	all := []string{
		"Test Artist - Test Album/1. First Song.flac",
		"Test Artist - Test Album/2. Second Song.flac",
		"Test Artist - Test Album/3. Third Song.flac",
	}
	cases := []struct {
		how      string
		fallback bool
		want     []string
	}{
		{"preview", true, all},
		{"zero-rate", true, all},
		{"no-url", true, all},
		// getFileUrl is fine but the bytes never arrive: the quality below
		// is asked for after the retries run out, not the track dropped.
		{"cut", true, all},
		{"cut", false, []string{all[0], all[2]}},
		// Without the fallback the track is still skipped, but as an error
		// naming the reason, and nothing below 7 is asked for.
		{"preview", false, []string{all[0], all[2]}},
		// Issue #24: a 200 with no URL returned nil after its bar was made,
		// so the bar never finished and p.Wait() hung the whole album.
		{"no-url", false, []string{all[0], all[2]}},
	}
	for _, c := range cases {
		t.Run(fmt.Sprintf("%s/fallback=%v", c.how, c.fallback), func(t *testing.T) {
			q := newFakeQobuz(t, threeTracks())
			q.degraded[102], q.degradeAbove = c.how, 6

			d, dir := newTestDownloader(t, q, func(o *Options) {
				o.Quality = 7
				o.QualityFallback = c.fallback
				o.NoCover = true
			})
			d.retryDelay = time.Millisecond
			wantFailedTracks(t, d.downloadAlbum(context.Background(), "alb1", dir), len(all)-len(c.want))
			if got := trackFiles(t, dir); strings.Join(got, "\n") != strings.Join(c.want, "\n") {
				t.Errorf("files = %v, want %v", got, c.want)
			}

			// The file on disk alone proves little: the fake serves full audio
			// even for a preview URL. What matters is where the bytes came from.
			reqs := strings.Join(q.fileReqs, " ")
			if got := strings.Contains(reqs, "102@6"); got != c.fallback {
				t.Errorf("asked for track 102 at quality 6: %v, want %v (requests: %s)", got, c.fallback, reqs)
			}
			// Falling back means going down: 27 is above the cap the user set.
			if strings.Contains(reqs, "@27") {
				t.Errorf("asked for quality 27 with 7 requested (requests: %s)", reqs)
			}
		})
	}
}

// TestIntegration_FailureReachesRedirectedStdout: with stdout sent to a file,
// mpb never renders, and what went through it waited for a render that never
// came. The failure notice was lost and the run looked clean.
func TestIntegration_FailureReachesRedirectedStdout(t *testing.T) {
	q := newFakeQobuz(t, threeTracks())
	q.noFileURLFor[102] = true
	d, dir := newTestDownloader(t, q, func(o *Options) { o.NoCover = true })

	var err error
	got := captureStdout(t, func() { err = d.downloadAlbum(context.Background(), "alb1", dir) })

	wantFailedTracks(t, err, 1)
	if !strings.Contains(got, "(track 102)") {
		t.Errorf("the failure of track 102 never reached stdout:\n%s", got)
	}
}

// TestIntegration_MultiDisc pins the "Disc N" layout, which only triggers when
// media_number varies across the tracklist.
// A track without media_number on a multi-disc album used to crash the whole
// program: discDigits tolerates the missing field, but the per-track
// disc lookup asserted its type unchecked. The track goes to Disc 1.
func TestIntegration_MultiDiscTrackWithoutMediaNumber(t *testing.T) {
	q := newFakeQobuz(t, []fakeTrack{
		{ID: 201, Title: "Opener", Number: 1, MediaNumber: 1, Performer: "Test Artist"},
		{ID: 202, Title: "Closer", Number: 1, MediaNumber: 2, Performer: "Test Artist"},
		{ID: 203, Title: "Stray", Number: 2, Performer: "Test Artist"},
	})
	d, dir := newTestDownloader(t, q, func(o *Options) { o.NoCover = true })

	if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
		t.Fatalf("downloadAlbum: %v", err)
	}
	want := []string{
		"Test Artist - Test Album/Disc 1/1. Opener.flac",
		"Test Artist - Test Album/Disc 1/2. Stray.flac",
		"Test Artist - Test Album/Disc 2/1. Closer.flac",
	}
	if got := trackFiles(t, dir); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("files = %v, want %v", got, want)
	}
}

func TestIntegration_MultiDisc(t *testing.T) {
	q := newFakeQobuz(t, []fakeTrack{
		{ID: 201, Title: "Opener", Number: 1, MediaNumber: 1, Performer: "Test Artist"},
		{ID: 202, Title: "Closer", Number: 1, MediaNumber: 2, Performer: "Test Artist"},
	})
	d, dir := newTestDownloader(t, q, func(o *Options) { o.NoCover = true })

	if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
		t.Fatalf("downloadAlbum: %v", err)
	}

	want := []string{
		"Test Artist - Test Album/Disc 1/1. Opener.flac",
		"Test Artist - Test Album/Disc 2/1. Closer.flac",
	}
	if got := trackFiles(t, dir); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("files = %v, want %v", got, want)
	}
}

// TestIntegration_MultiDiscPadsFromTenDiscs: "Disc 10" sorted between "Disc 1"
// and "Disc 2". The number is padded to the width of the highest one, and only
// then, so the albums of up to nine discs already in a library stay put.
func TestIntegration_MultiDiscPadsFromTenDiscs(t *testing.T) {
	q := newFakeQobuz(t, []fakeTrack{
		{ID: 201, Title: "Opener", Number: 1, MediaNumber: 1, Performer: "Test Artist"},
		{ID: 202, Title: "Middle", Number: 1, MediaNumber: 2, Performer: "Test Artist"},
		{ID: 203, Title: "Closer", Number: 1, MediaNumber: 10, Performer: "Test Artist"},
	})
	d, dir := newTestDownloader(t, q, func(o *Options) { o.NoCover = true })

	if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
		t.Fatalf("downloadAlbum: %v", err)
	}

	want := []string{
		"Test Artist - Test Album/Disc 01/1. Opener.flac",
		"Test Artist - Test Album/Disc 02/1. Middle.flac",
		"Test Artist - Test Album/Disc 10/1. Closer.flac",
	}
	if got := trackFiles(t, dir); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("files = %v, want %v", got, want)
	}
}

// TestIntegration_TrackNumberWidthFollowsTheDisc: "100." sorted between "10."
// and "11.". The number is as wide as the highest one on the same disc needs
// and no wider, so each disc of one album gets its own width.
func TestIntegration_TrackNumberWidthFollowsTheDisc(t *testing.T) {
	q := newFakeQobuz(t, []fakeTrack{
		{ID: 201, Title: "Opener", Number: 1, MediaNumber: 1, Performer: "Test Artist"},
		{ID: 202, Title: "Closer", Number: 100, MediaNumber: 1, Performer: "Test Artist"},
		{ID: 203, Title: "Second", Number: 2, MediaNumber: 2, Performer: "Test Artist"},
		{ID: 204, Title: "Twelfth", Number: 12, MediaNumber: 2, Performer: "Test Artist"},
		{ID: 205, Title: "Encore", Number: 1, MediaNumber: 3, Performer: "Test Artist"},
	})
	d, dir := newTestDownloader(t, q, func(o *Options) { o.NoCover = true })

	if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
		t.Fatalf("downloadAlbum: %v", err)
	}

	want := []string{
		"Test Artist - Test Album/Disc 1/001. Opener.flac",
		"Test Artist - Test Album/Disc 1/100. Closer.flac",
		"Test Artist - Test Album/Disc 2/02. Second.flac",
		"Test Artist - Test Album/Disc 2/12. Twelfth.flac",
		"Test Artist - Test Album/Disc 3/1. Encore.flac",
	}
	if got := trackFiles(t, dir); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("files = %v, want %v", got, want)
	}
}

// TestIntegration_DBSkipsSecondRun exercises the downloads DB across two full
// runs.
//
// Asserting "no audio re-downloaded" is not enough: downloadAndTag also bails
// out on an os.Stat of the final file, so that holds even with the DB
// disabled. The DB acts earlier, in collectTrackJobs, and its observable
// effect is that no track/getFileUrl call is made at all: not for the tracks,
// and not to name the folder either, since the DB remembers the format the
// album came in (see known_test.go for what that depends on).
func TestIntegration_DBSkipsSecondRun(t *testing.T) {
	q := newFakeQobuz(t, threeTracks())
	dbPath := filepath.Join(t.TempDir(), "downloads.db")
	d, dir := newTestDownloader(t, q, func(o *Options) {
		o.NoDB = false
		o.DBPath = dbPath
		o.NoCover = true
	})

	if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
		t.Fatalf("first run: %v", err)
	}
	if got := q.fileHits.Load(); got != 3 {
		t.Fatalf("first run served %d audio files, want 3", got)
	}
	// One per track: collectTrackJobs reuses resolveFormat's answer.
	if got := q.count("/track/getFileUrl"); got != 3 {
		t.Fatalf("first run made %d getFileUrl calls, want 3", got)
	}

	before := q.count("/track/getFileUrl")
	if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if got := q.fileHits.Load(); got != 3 {
		t.Errorf("second run re-downloaded audio: %d files served in total, want 3", got)
	}
	if got := q.count("/track/getFileUrl") - before; got != 0 {
		t.Errorf("second run made %d getFileUrl calls, want none — "+
			"the DB did not skip the tracks", got)
	}
}

// TestIntegration_WorkerCounts runs the same album at several pool sizes. All
// must produce identical output; serial (1) is the control.
//
// It also checks that links are asked for in a pipeline, not all before the
// first download: they expire, and asking for every one first kept each
// download waiting on all of them. The resolver can be at most 2W+1 jobs
// ahead of the downloads that have started — W wait in the channel, one is
// in its hands, and W more may be held by workers yet to request audio — so
// link k comes after at least k-(2W+1) audio requests.
func TestIntegration_WorkerCounts(t *testing.T) {
	const tracks = 12
	var reference []string
	for _, workers := range []int{1, 2, 3, 8} {
		t.Run(fmt.Sprintf("workers=%d", workers), func(t *testing.T) {
			q := newFakeQobuz(t, benchTracks(tracks))
			d, dir := newTestDownloader(t, q, func(o *Options) {
				o.Workers = workers
				o.NoCover = true
			})
			if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
				t.Fatalf("downloadAlbum: %v", err)
			}
			got := relFiles(t, dir)
			if reference == nil {
				reference = got
			} else if strings.Join(got, "\n") != strings.Join(reference, "\n") {
				t.Errorf("workers=%d produced %v, want %v", workers, got, reference)
			}
			if n := q.fileHits.Load(); n != tracks {
				t.Errorf("served %d audio files, want %d", n, tracks)
			}

			q.mu.Lock()
			defer q.mu.Unlock()
			links, audio := 0, 0
			for _, u := range q.seenURLs {
				switch {
				case strings.HasSuffix(u, "/track/getFileUrl"):
					links++
					if audio < links-(2*workers+1) {
						t.Fatalf("link %d asked for after only %d downloads began, want at least %d: %v",
							links, audio, links-(2*workers+1), q.seenURLs)
					}
				case strings.HasPrefix(u, "/audio/"):
					audio++
				}
			}
		})
	}
}

// TestIntegration_CancelledContext checks that cancelling before the run
// leaves no partial files behind.
func TestIntegration_CancelledContext(t *testing.T) {
	q := newFakeQobuz(t, threeTracks())
	d, dir := newTestDownloader(t, q, func(o *Options) { o.NoCover = true })

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	// An aborted run may report an error or return cleanly having done
	// nothing; what matters is that no audio lands on disk.
	_ = d.downloadAlbum(ctx, "alb1", dir)

	for _, f := range relFiles(t, dir) {
		if strings.HasSuffix(f, ".flac") || strings.Contains(f, ".tmp") {
			t.Errorf("cancelled run left %s on disk", f)
		}
	}
}

// Stopping an album half way is not a failure of its tracks, and it is not
// a finished album either: it used to end in a green "Completed".
func TestIntegration_StoppedAlbumIsNeitherCompleteNorFailed(t *testing.T) {
	q := newFakeQobuz(t, threeTracks())
	q.audioPad, q.audioRate = 256<<10, 256<<10 // a second per track
	d, dir := newTestDownloader(t, q, func(o *Options) { o.NoCover = true })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for q.firstAudio.Load() == 0 && ctx.Err() == nil {
			time.Sleep(time.Millisecond)
		}
		cancel() // with the downloads under way
	}()

	var err error
	out := captureStdout(t, func() { err = d.downloadAlbum(ctx, "alb1", dir) })

	if !errors.Is(err, context.Canceled) {
		t.Errorf("downloadAlbum = %v, want context.Canceled", err)
	}
	for _, word := range []string{"Completed", "INCOMPLETE"} {
		if strings.Contains(out, word) {
			t.Errorf("a stopped album was announced as %q:\n%s", word, out)
		}
	}
	for _, f := range relFiles(t, dir) {
		if strings.HasSuffix(f, ".flac") || strings.Contains(f, ".tmp") {
			t.Errorf("stopped run left %s on disk", f)
		}
	}
}

// TestIntegration_HandleURL covers the dispatch layer: a Qobuz album URL must
// reach downloadAlbum and land files in Options.Directory.
func TestIntegration_HandleURL(t *testing.T) {
	q := newFakeQobuz(t, threeTracks()[:1])
	d, dir := newTestDownloader(t, q, func(o *Options) { o.NoCover = true })

	if err := d.HandleURL(context.Background(), "https://open.qobuz.com/album/alb1"); err != nil {
		t.Fatalf("HandleURL: %v", err)
	}
	want := []string{"Test Artist - Test Album/1. First Song.flac"}
	if got := trackFiles(t, dir); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("files = %v, want %v", got, want)
	}
}

// TestIntegration_DownloadURLsLeavesForeignFilesAlone: Directory can be "." or
// "~", so a run must not delete what it did not write. DownloadURLs used to
// finish with a recursive sweep of every ".*.tmp" under Directory, which
// matches Syncthing's in-flight ".syncthing.<name>.tmp" files.
func TestIntegration_DownloadURLsLeavesForeignFilesAlone(t *testing.T) {
	q := newFakeQobuz(t, threeTracks()[:1])
	d, dir := newTestDownloader(t, q, func(o *Options) { o.NoCover = true })

	foreign := []string{
		filepath.Join(dir, ".syncthing.song.flac.tmp"),
		filepath.Join(dir, "Other", ".01.tmp"),
	}
	for _, f := range foreign {
		if err := os.MkdirAll(filepath.Dir(f), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte("not ours"), 0644); err != nil {
			t.Fatal(err)
		}
	}

	d.DownloadURLs(context.Background(), []string{"https://open.qobuz.com/album/alb1"})

	for _, f := range foreign {
		if _, err := os.Stat(f); err != nil {
			t.Errorf("%s was removed: %v", f, err)
		}
	}
}

// Under the TUI what is printed is discarded, so a failure has to come back or
// nobody hears of it. Past a failure the run carries on, and each one is printed
// once: a list of URLs goes through DownloadURLs twice.
func TestIntegration_DownloadURLsReturnsFailures(t *testing.T) {
	q := newFakeQobuz(t, threeTracks()[:1])
	d, dir := newTestDownloader(t, q, func(o *Options) { o.NoCover = true })
	list := filepath.Join(t.TempDir(), "urls.txt")
	if err := os.WriteFile(list, []byte("https://open.qobuz.com/album/gone\n"), 0644); err != nil {
		t.Fatal(err)
	}

	var err error
	out := captureStdout(t, func() {
		err = d.DownloadURLs(context.Background(), []string{"not a url", list, "https://open.qobuz.com/album/alb1"})
	})

	for _, want := range []string{"not a url", "album metadata gone"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to name %q", err, want)
		}
		if n := strings.Count(out, want); n != 1 {
			t.Errorf("%q printed %d times, want once:\n%s", want, n, out)
		}
	}
	if len(trackFiles(t, dir)) != 1 {
		t.Errorf("the run stopped at the failures: %v", trackFiles(t, dir))
	}
}

// Playlists and CSV imports used to download one track at a time, whatever
// --workers said. They go through the worker pool now, and their tracks — all
// from one album here — share a folder: each must arrive whole under its own
// temporary name, and the shared cover must be fetched once.
func TestIntegration_LooseTracksUseThePool(t *testing.T) {
	const tracks = 6
	cases := []struct {
		name string
		run  func(*testing.T, *Downloader)
	}{
		{"playlist", func(t *testing.T, d *Downloader) {
			items := make([]interface{}, tracks)
			for i := range items {
				items[i] = map[string]interface{}{"id": float64(101 + i)}
			}
			pages := []map[string]interface{}{{"name": "P", "tracks": map[string]interface{}{"items": items}}}
			if err := d.downloadPlaylist(context.Background(), pages); err != nil {
				t.Fatalf("downloadPlaylist: %v", err)
			}
		}},
		{"csv", func(t *testing.T, d *Downloader) {
			body := "Track name,Artist name\n"
			for i := range tracks {
				body += fmt.Sprintf("Song %d,A\n", i+1)
			}
			body += "Nothing Like This,A\n"
			failed, err := d.DownloadCSV(context.Background(), writeCSV(t, body), "")
			if err != nil || failed != 1 {
				t.Fatalf("DownloadCSV = %d, %v; want 1 (the row Qobuz does not have), nil", failed, err)
			}
		}},
	}
	for _, c := range cases {
		for _, workers := range []int{1, 3} {
			t.Run(fmt.Sprintf("%s/workers=%d", c.name, workers), func(t *testing.T) {
				q := newFakeQobuz(t, benchTracks(tracks))
				q.audioPad, q.audioRate = 64<<10, 512<<10 // 1/8 s per track, so they overlap
				d, dir := newTestDownloader(t, q, func(o *Options) { o.Workers = workers; o.NoM3U = true })
				captureStdout(t, func() { c.run(t, d) })

				if got := q.peakFlight.Load(); got != int64(workers) {
					t.Errorf("at most %d tracks downloaded at once, want %d", got, workers)
				}
				if got := q.count("/img/cover.jpg"); got != 1 {
					t.Errorf("the shared cover was fetched %d times, want 1", got)
				}
				var audio int
				for _, f := range relFiles(t, dir) {
					if strings.Contains(f, ".tmp") {
						t.Errorf("temporary file left behind: %s", f)
					}
					if !strings.HasSuffix(f, ".flac") {
						continue
					}
					audio++
					data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(f)))
					if err != nil || len(data) < 64<<10 || string(data[:4]) != "fLaC" {
						t.Errorf("%s: not a whole tagged FLAC (%d bytes, err %v)", f, len(data), err)
					}
				}
				if audio != tracks {
					t.Errorf("%d tracks on disk, want %d: %v", audio, tracks, relFiles(t, dir))
				}
			})
		}
	}
}

func TestIntegration_CollectionsReturnFailures(t *testing.T) {
	items := func(ids ...string) map[string]interface{} {
		list := make([]interface{}, len(ids))
		for i, id := range ids {
			list[i] = map[string]interface{}{"id": id}
		}
		return map[string]interface{}{"items": list}
	}
	cases := []struct {
		name string
		run  func(context.Context, *Downloader) error
		want string
	}{
		{"discography", func(ctx context.Context, d *Downloader) error {
			pages := []map[string]interface{}{{"name": "A", "albums": items("gone", "alb1")}}
			return d.downloadAlbumCollection(ctx, pages, "albums", "discography", false)
		}, "album gone"},
		{"playlist", func(ctx context.Context, d *Downloader) error {
			// track/get answers 404 for a track the fake does not list.
			return d.downloadPlaylist(ctx, []map[string]interface{}{{"name": "P", "tracks": items("999")}})
		}, "track 999"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := newFakeQobuz(t, threeTracks()[:1])
			d, _ := newTestDownloader(t, q, func(o *Options) { o.NoCover = true; o.NoM3U = true })

			var err error
			out := captureStdout(t, func() { err = c.run(context.Background(), d) })
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want it to name %q", err, c.want)
			}
			if strings.Contains(out, c.want) {
				t.Errorf("DownloadURLs prints what comes back, so this prints it twice:\n%s", out)
			}

			// Ctrl+C makes everything left fail, and none of that is a failure.
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			if err := c.run(ctx, d); err != nil {
				t.Errorf("after cancelling: %v", err)
			}
		})
	}

	t.Run("DownloadURLs", func(t *testing.T) {
		d, _ := newTestDownloader(t, newFakeQobuz(t, nil), nil)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := d.DownloadURLs(ctx, []string{"https://open.qobuz.com/album/alb1"}); err != nil {
			t.Errorf("after cancelling: %v", err)
		}
	})
}

// TestIntegration_FolderFormatSurvivesUnresolvableTrack is the regression test
// for issue #22: a folder_format made only of valid placeholders was ignored
// and the album got the default naming instead.
//
// resolveFormat used to ask items[0] alone for the delivered format. Any single
// failure there returned "Unknown", which is what makes cleanFormatStr throw
// away the user's whole template — so one track unavailable at the requested
// quality renamed the entire album, even though every other track downloaded
// fine.
func TestIntegration_FolderFormatSurvivesUnresolvableTrack(t *testing.T) {
	tracks := []fakeTrack{
		{ID: 1, Title: "One", Number: 1, MediaNumber: 1, Performer: "P"},
		{ID: 2, Title: "Two", Number: 2, MediaNumber: 1, Performer: "P"},
		{ID: 3, Title: "Three", Number: 3, MediaNumber: 1, Performer: "P"},
	}
	// The reporter's own format, valid placeholders only.
	const folderFmt = "{year}-{album}-{bit_depth}.{sampling_rate}"
	const want = "2021-Test Album-24.96"

	cases := []struct {
		name   string
		break_ func(*fakeQobuz, *Options)
		want   string
	}{
		{"every track resolves", nil, want},
		{"first track has no file URL", func(q *fakeQobuz, _ *Options) { q.noFileURLFor[1] = true }, want},
		{"first track is a sample", func(q *fakeQobuz, _ *Options) { q.sampleOnly[1] = true }, want},
		{"first track has no usable rate", func(q *fakeQobuz, _ *Options) { q.zeroRateFor[1] = true }, want},
		{
			// The issue #12 shape: not offered at the requested quality, fine
			// one step down. The fallback must feed the folder name too.
			"album only available below the requested quality",
			func(q *fakeQobuz, o *Options) { q.onlyQuality = 6; o.QualityFallback = true },
			"2021-Test Album-24.96",
		},
		{
			// Last resort: nothing resolves at all. The template cannot be
			// honoured (there is no bit depth to report) and cleanFormatStr's
			// substitute stands — announced, since 42ae84d.
			"no track resolves",
			func(q *fakeQobuz, _ *Options) {
				q.noFileURLFor[1], q.noFileURLFor[2], q.noFileURLFor[3] = true, true, true
			},
			"Test Artist - Test Album",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := newFakeQobuz(t, tracks)
			d, dir := newTestDownloader(t, q, func(o *Options) {
				o.FolderFormat = folderFmt
				if c.break_ != nil {
					c.break_(q, o)
				}
			})
			// Several of these albums end without a track; the folder they
			// are put in is what is under test.
			var inc *incompleteError
			if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil && !errors.As(err, &inc) {
				t.Fatalf("downloadAlbum: %v", err)
			}

			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatalf("read dir: %v", err)
			}
			var dirs []string
			for _, e := range entries {
				if e.IsDir() {
					dirs = append(dirs, e.Name())
				}
			}
			if len(dirs) != 1 || dirs[0] != c.want {
				t.Errorf("album folder = %v, want [%q]", dirs, c.want)
			}
		})
	}
}

// A lossless request that the API can only satisfy at 320 comes back as MP3.
// The extension and the tagger used to follow Options.Quality, so those bytes
// were written to a .flac name and run through the FLAC tagger.
func TestIntegration_QualityFallbackToMP3WritesMP3(t *testing.T) {
	tracks := []fakeTrack{
		{ID: 1, Title: "One", Number: 1, MediaNumber: 1, Performer: "P"},
		{ID: 2, Title: "Two", Number: 2, MediaNumber: 1, Performer: "P"},
	}
	q := newFakeQobuz(t, tracks)
	q.onlyQuality = 5 // nothing available losslessly

	d, dir := newTestDownloader(t, q, func(o *Options) {
		o.Quality = 7
		o.QualityFallback = true
		o.NoCover = true
		// {format} makes resolveFormat's answer observable: it must report what
		// was delivered, not what was asked for.
		o.FolderFormat = "{album} [{format}]"
	})
	if err := d.downloadAlbum(context.Background(), "alb1", dir); err != nil {
		t.Fatalf("downloadAlbum: %v", err)
	}

	if entries, _ := os.ReadDir(dir); len(entries) != 1 || entries[0].Name() != "Test Album [MP3]" {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("album folder = %v, want [\"Test Album [MP3]\"]", names)
	}

	files := relFiles(t, dir)
	var audio []string
	for _, f := range files {
		if strings.HasSuffix(f, ".mp3") || strings.HasSuffix(f, ".flac") {
			audio = append(audio, f)
		}
	}
	if len(audio) != 2 {
		t.Fatalf("audio files = %v, want 2", audio)
	}
	for _, f := range audio {
		if !strings.HasSuffix(f, ".mp3") {
			t.Errorf("%q: MP3 bytes written under a lossless extension", f)
		}
		head, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(f)))
		if err != nil {
			t.Fatalf("read %s: %v", f, err)
		}
		// ID3v2 means the MP3 tagger ran; "fLaC" would mean the FLAC one did.
		if len(head) < 3 || string(head[:3]) != "ID3" {
			t.Errorf("%q does not start with an ID3 header: % x", f, head[:min(8, len(head))])
		}
	}
}

// The CDN answers 410 Gone once a signed link expires. That says nothing about
// the quality, but it used to trigger the quality fallback: a 24-bit track was
// saved at 16 bits, or failed with --no-fallback. The link is renewed at the
// same quality first — once, so a link that keeps failing still ends.
func TestIntegration_ExpiredLinkIsRenewedAtSameQuality(t *testing.T) {
	cases := []struct {
		name     string
		gone     int // audio requests for track 103 answered 410
		fallback bool
		wantReqs []string // track/getFileUrl requests for track 103, in order
		wantFile string   // the track's file afterwards; "" = none
	}{
		{"renewed", 1, true, []string{"103@7", "103@7"}, "3. Song 3.flac"},
		{"renewed without fallback", 1, false, []string{"103@7", "103@7"}, "3. Song 3.flac"},
		{"renewed once, then the fallback", 2, true, []string{"103@7", "103@7", "103@6"}, "3. Song 3.flac"},
		{"renewed once, then it fails", 2, false, []string{"103@7", "103@7"}, ""},
		{"never served: the ladder still ends", 100, true, []string{"103@7", "103@7", "103@6", "103@5"}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := newFakeQobuz(t, benchTracks(3))
			q.gone[103] = c.gone
			d, dir := newTestDownloader(t, q, func(o *Options) {
				o.Quality = 7
				o.QualityFallback = c.fallback
				o.NoCover = true
			})
			failed := 0
			if c.wantFile == "" {
				failed = 1
			}
			captureStdout(t, func() {
				wantFailedTracks(t, d.downloadAlbum(context.Background(), "alb1", dir), failed)
			})

			var reqs []string
			for _, r := range q.fileReqs {
				if strings.HasPrefix(r, "103@") {
					reqs = append(reqs, r)
				}
			}
			if !slices.Equal(reqs, c.wantReqs) {
				t.Errorf("getFileUrl for track 103 = %v, want %v", reqs, c.wantReqs)
			}

			var got string
			for _, f := range relFiles(t, dir) {
				if base := path.Base(f); strings.HasPrefix(base, "3.") {
					got = base
				}
			}
			if got != c.wantFile {
				t.Errorf("track 103 on disk = %q, want %q", got, c.wantFile)
			}
		})
	}
}

// A file can arrive whole by the byte count and still be wrong: a resume
// spliced at the wrong place, an error page, a body cut where no length was
// announced. Nothing downstream looked, so it was tagged, named and recorded
// as downloaded. The frames carry their own checksums: a file that fails
// them is fetched again once, from the same link. Damaged twice, the track
// fails and says why: no lower quality is tried in its place, which would
// pass a problem with the file off as a choice of format.
func TestIntegration_DamagedAudioIsNotKept(t *testing.T) {
	cases := []struct {
		name      string
		damaged   int // audio responses for track 103 sent with a byte wrong
		fallback  bool
		wantReqs  []string // track/getFileUrl requests for track 103, in order
		wantAudio int      // audio requests for track 103
		wantFile  string   // the track's file afterwards; "" = none
	}{
		{"fetched again", 1, true, []string{"103@7"}, 2, "3. Song 3.flac"},
		{"fetched again without fallback", 1, false, []string{"103@7"}, 2, "3. Song 3.flac"},
		{"damaged twice: it fails", 2, false, []string{"103@7"}, 2, ""},
		{"damaged twice: no fallback hides it", 2, true, []string{"103@7"}, 2, ""},
		{"always damaged: the loop still ends", 100, true, []string{"103@7"}, 2, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := newFakeQobuz(t, benchTracks(3))
			q.damaged[103] = c.damaged
			d, dir := newTestDownloader(t, q, func(o *Options) {
				o.Quality = 7
				o.QualityFallback = c.fallback
				o.NoCover = true
				o.NoDB = false
				o.DBPath = filepath.Join(t.TempDir(), "db")
			})
			var err error
			out := captureStdout(t, func() { err = d.downloadAlbum(context.Background(), "alb1", dir) })
			// The album cannot end as if nothing had happened: in red where
			// the green "Completed" would be, naming the track and the cause,
			// and as the error that reaches the TUI and the end of the run.
			if c.wantFile == "" {
				wantFailedTracks(t, err, 1)
				for _, want := range []string{
					"INCOMPLETE: Test Album — 1 of 3 tracks failed",
					"3. Song 3: download: the audio failed its integrity check",
				} {
					if !strings.Contains(out, want) {
						t.Errorf("the album's ending lacks %q:\n%s", want, out)
					}
				}
				if !strings.Contains(err.Error(), "3. Song 3 (download: the audio failed its integrity check") {
					t.Errorf("the error does not name the track and the cause: %v", err)
				}
				if strings.Contains(err.Error(), "\n") {
					t.Errorf("the error takes more than the one line the TUI has: %q", err)
				}
			} else {
				wantFailedTracks(t, err, 0)
			}
			if completed := strings.Contains(out, "Completed: Test Album"); completed != (c.wantFile != "") {
				t.Errorf("album announced as completed = %v, with %q on disk:\n%s", completed, c.wantFile, out)
			}
			// The user is told both times, and told what failed.
			if !strings.Contains(out, "Track 103 arrived damaged, downloading it again") {
				t.Errorf("the second download was not announced:\n%s", out)
			}
			if failed := strings.Contains(out, "Track 103 failed: download: the audio failed its integrity check"); failed != (c.wantFile == "") {
				t.Errorf("failure reported = %v, with %q on disk:\n%s", failed, c.wantFile, out)
			}
			if strings.Contains(out, "Quality fallback") {
				t.Errorf("a damaged file led to a quality fallback:\n%s", out)
			}

			var reqs []string
			for _, r := range q.fileReqs {
				if strings.HasPrefix(r, "103@") {
					reqs = append(reqs, r)
				}
			}
			if !slices.Equal(reqs, c.wantReqs) {
				t.Errorf("getFileUrl for track 103 = %v, want %v", reqs, c.wantReqs)
			}
			if got := q.count("/103.flac") + q.count("/103.mp3"); got != c.wantAudio {
				t.Errorf("track 103's audio was requested %d times, want %d", got, c.wantAudio)
			}

			var got string
			for _, f := range relFiles(t, dir) {
				if strings.Contains(f, ".tmp") {
					t.Errorf("temporary file left behind: %s", f)
				}
				if base := path.Base(f); strings.HasPrefix(base, "3.") {
					got = base
				}
				// Whatever was kept is sound, tags and all.
				if strings.HasSuffix(f, ".flac") {
					if err := verifyFLAC(filepath.Join(dir, filepath.FromSlash(f))); err != nil {
						t.Errorf("%s was kept: %v", f, err)
					}
				}
			}
			if got != c.wantFile {
				t.Errorf("track 103 on disk = %q, want %q", got, c.wantFile)
			}
			if recorded := d.db.has("103"); recorded != (c.wantFile != "") {
				t.Errorf("track 103 recorded as downloaded = %v, with %q on disk", recorded, c.wantFile)
			}
		})
	}
}

// The temporary file was named by position, and a track fetched by its URL
// is always in position 1: two runs in one album folder — two track URLs in
// two terminals — wrote to the same ".01.tmp". Whichever finished first
// checked, tagged and named whatever the other had put there by then.
func TestIntegration_TwoRunsInOneFolderKeepTheirOwnAudio(t *testing.T) {
	q := newFakeQobuz(t, threeTracks())
	// 1/8 s and 1/2 s: the short one ends while the long one is half way.
	q.audioRate, q.padFor[101], q.padFor[102] = 512<<10, 64<<10, 256<<10
	d1, dir := newTestDownloader(t, q, func(o *Options) { o.NoCover = true })
	d2, _ := newTestDownloader(t, q, func(o *Options) { o.NoCover = true })

	errs := make([]error, 2)
	out := captureStdout(t, func() {
		var wg sync.WaitGroup
		wg.Go(func() { errs[0] = d1.downloadTrackByID(context.Background(), "101", dir) })
		wg.Go(func() { errs[1] = d2.downloadTrackByID(context.Background(), "102", dir) })
		wg.Wait()
	})
	if errs[0] != nil || errs[1] != nil {
		t.Fatalf("downloadTrackByID = %v, %v", errs[0], errs[1])
	}

	// Neither run saw the other's bytes: the check sends a track that
	// arrives as something else to be fetched again, which hides the
	// collision whenever the second download happens to go well.
	for _, id := range []int{101, 102} {
		if got := q.count(fmt.Sprintf("/%d.flac", id)); got != 1 {
			t.Errorf("track %d's audio was requested %d times, want 1\n%s", id, got, out)
		}
	}
	want := map[string][]byte{"First": servedAudio(101, 64<<10), "Second": servedAudio(102, 256<<10)}
	found := 0
	for _, f := range relFiles(t, dir) {
		if strings.Contains(f, ".tmp") {
			t.Errorf("temporary file left behind: %s", f)
		}
		for title, audio := range want {
			if !strings.Contains(f, title) {
				continue
			}
			found++
			p := filepath.Join(dir, filepath.FromSlash(f))
			data, err := os.ReadFile(p)
			_, audioAt, berr := readFLACBlocks(p)
			if err != nil || berr != nil {
				t.Fatalf("%s: %v, %v", f, err, berr)
			}
			if !bytes.Equal(data[audioAt:], audio) {
				t.Errorf("%s does not hold its own track's audio", f)
			}
		}
	}
	if found != 2 {
		t.Errorf("found %d of the 2 tracks in %v", found, relFiles(t, dir))
	}
}

// A folder that cannot be written to fails every track at every quality
// alike. It used to be taken for a quality whose bytes never arrive: each
// track went down the whole ladder, asking for a link and the audio at
// every step, to fail the same way each time.
func TestIntegration_UnwritableFolderDoesNotFallBack(t *testing.T) {
	if os.Geteuid() <= 0 {
		t.Skip("needs a user that read-only permissions apply to")
	}
	q := newFakeQobuz(t, threeTracks())
	d, dir := newTestDownloader(t, q, func(o *Options) {
		o.Quality = 7
		o.QualityFallback = true
		o.NoCover = true
	})
	album := filepath.Join(dir, "Test Artist - Test Album")
	if err := os.MkdirAll(album, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(album, 0755) })

	var err error
	out := captureStdout(t, func() { err = d.downloadAlbum(context.Background(), "alb1", dir) })
	wantFailedTracks(t, err, 3)
	if !strings.Contains(err.Error(), "cannot write the file") {
		t.Errorf("the error does not say what is wrong: %v", err)
	}
	for _, r := range q.fileReqs {
		if !strings.HasSuffix(r, "@7") {
			t.Errorf("a lower quality was asked for: %v\n%s", q.fileReqs, out)
			break
		}
	}
	for _, id := range []int{101, 102, 103} {
		if got := q.count(fmt.Sprintf("/%d.flac", id)); got != 1 {
			t.Errorf("track %d's audio was requested %d times, want 1", id, got)
		}
	}
}

// A track that never reached its final name must not count as downloaded:
// tagAndRename used to swallow that failure and the album finished as if
// nothing had happened.
func TestIntegration_RenameFailureIsNotRecorded(t *testing.T) {
	if os.Geteuid() <= 0 {
		t.Skip("needs a user that read-only permissions apply to")
	}
	q := newFakeQobuz(t, threeTracks()[:1])
	d, dir := newTestDownloader(t, q, func(o *Options) {
		o.NoDB = false
		o.DBPath = filepath.Join(t.TempDir(), "db")
		o.TrackFormat = "locked/{tracktitle}"
	})
	locked := filepath.Join(dir, "Test Artist - Test Album", "locked")
	if err := os.MkdirAll(locked, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0755) })

	wantFailedTracks(t, d.downloadAlbum(context.Background(), "alb1", dir), 1)

	if d.db.has("101") {
		t.Error("the track was recorded as downloaded")
	}
	for _, f := range relFiles(t, dir) {
		if strings.Contains(f, ".tmp") {
			t.Errorf("temporary file left behind: %s", f)
		}
	}
}

// cancelOnCover cancels the run as the cover is requested: a Ctrl+C at a
// moment when nothing that follows reports an error.
type cancelOnCover struct {
	base   http.RoundTripper
	cancel context.CancelFunc
}

func (c cancelOnCover) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path == "/img/cover.jpg" {
		c.cancel()
	}
	return c.base.RoundTrip(r)
}

// A failed cover is only a warning, so a Ctrl+C during it let the run carry
// on to its progress bars — and mpb panics when a bar is added to a container
// whose context is done.
func TestIntegration_CancelWhileFetchingTheCover(t *testing.T) {
	cases := []struct {
		name string
		run  func(context.Context, *Downloader) error
	}{
		{"album", func(ctx context.Context, d *Downloader) error { return d.downloadAlbum(ctx, "alb1", d.Opts.Directory) }},
		{"track", func(ctx context.Context, d *Downloader) error {
			return d.downloadTrackByID(ctx, "101", d.Opts.Directory)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := newFakeQobuz(t, threeTracks())
			for range 20 { // which side of mpb's select wins is random
				d, _ := newTestDownloader(t, q, nil)
				ctx, cancel := context.WithCancel(context.Background())
				d.httpClient.Transport = cancelOnCover{d.httpClient.Transport, cancel}
				captureStdout(t, func() { c.run(ctx, d) }) //nolint:errcheck // it must return, not panic
				cancel()
			}
			if got := q.fileHits.Load(); got != 0 {
				t.Errorf("%d audio files were downloaded after the cancel", got)
			}
		})
	}
}

// One at a time, the second mention of a track found the first on disk. In
// the pool both were prepared before either finished, and the track was
// downloaded once per mention — two CSV rows that search to the same track
// are enough.
func TestIntegration_RepeatedTrackIsFetchedOnce(t *testing.T) {
	cases := []struct {
		name  string
		dry   bool
		links int // track/getFileUrl calls: one per different track
		run   func(*testing.T, *Downloader)
	}{
		{"playlist", false, 2, func(t *testing.T, d *Downloader) {
			if err := d.downloadPlaylist(context.Background(), playlistOf(101, 101, 102, 101)); err != nil {
				t.Errorf("downloadPlaylist: %v", err)
			}
		}},
		// Song 3 has no link: both of its rows failed, and both are reported.
		{"csv", false, 3, func(t *testing.T, d *Downloader) {
			body := "Track name,Artist name\nSong 1,A\nSong 1,A\nSong 2,A\nSong 3,A\nSong 3,A\nSong 1,A\n"
			failed, err := d.DownloadCSV(context.Background(), writeCSV(t, body), "")
			if err != nil || failed != 2 {
				t.Errorf("DownloadCSV = %d, %v; want 2 (the two rows of the track without a link), nil", failed, err)
			}
		}},
		// The same track twice is not two tracks with one name.
		{"dry run", true, 2, func(t *testing.T, d *Downloader) {
			d.downloadPlaylist(context.Background(), playlistOf(101, 101, 102)) //nolint:errcheck
			d.finishDryRun()
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := newFakeQobuz(t, benchTracks(3))
			q.noFileURLFor[103] = true
			q.audioPad, q.audioRate = 64<<10, 512<<10 // 1/8 s per track, so the mentions overlap
			d, _ := newTestDownloader(t, q, func(o *Options) { o.NoM3U, o.QualityFallback, o.DryRun = true, false, c.dry })
			out := captureStdout(t, func() { c.run(t, d) })

			if c.dry {
				if !strings.Contains(out, "2 to download") || !strings.Contains(out, "0 name clashes") {
					t.Errorf("want 2 to download and no clash:\n%s", out)
				}
				return
			}
			if got := q.fileHits.Load(); got != 2 {
				t.Errorf("%d audio downloads for 2 different tracks", got)
			}
			if got := q.count("/track/getFileUrl"); got != c.links {
				t.Errorf("%d links asked for, want %d: one per different track", got, c.links)
			}
		})
	}
}
