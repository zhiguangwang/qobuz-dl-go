package downloader

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/vbauerster/mpb/v8"

	"github.com/zhiguangwang/qobuz-dl-go/v2/internal/api"
)

// trackJob is one track of an album as collectTrackJobs leaves it: named,
// checked against the DB and the disk, and with its progress bar — but with
// no link yet. Links are asked for in the pipeline, shortly before use.
type trackJob struct {
	idx      int
	track    map[string]interface{}
	trackDir string
	trackID  string
	bar      ProgressBar
}

// readyJob is a trackJob whose link has been resolved and whose directory
// exists: all that is left is the download.
type readyJob struct {
	trackJob
	trackURL map[string]interface{}
	slot     int // where the job's outcome goes: its position among the jobs
}

// trackFailure is a track of an album that was not downloaded, and why.
type trackFailure struct {
	track map[string]interface{}
	err   error
}

// incompleteError is an album that finished without some of its tracks.
type incompleteError struct {
	title          string
	failed, tracks int
	detail         string // each failed track and its cause, on one line
}

func (e *incompleteError) Error() string {
	return fmt.Sprintf("%q is incomplete, %d of %d tracks failed: %s", e.title, e.failed, e.tracks, e.detail)
}

func (d *Downloader) downloadAlbum(ctx context.Context, albumID, baseDir string) error {
	// An album that ends without a download — skipped, metadata only, every
	// track on disk — still asked for album/get, and the next one waits for
	// that. After a track it changes nothing: the pause is already running.
	if err := d.pace.pause(ctx, ""); err != nil {
		return err
	}
	defer d.pace.mark()

	meta, body, err := d.Client.GetAlbum(ctx, albumID)
	if err != nil {
		return fmt.Errorf("album metadata %s: %w", albumID, err)
	}

	// The folder is the user's: nothing has to be looked up to name one, and
	// an album that a download would skip still has its metadata.
	if d.Opts.MetaOnly && d.Opts.NoFolder {
		return d.saveAlbumJSON(body, baseDir)
	}

	if d.shouldSkipAlbum(meta, albumID) {
		return nil
	}

	// The format the album is delivered in: remembered, or from a link.
	fileFormat, bitDepth, samplingRate, asked := d.albumFormat(ctx, meta, albumID, baseDir)
	// Before a folder is named after a format nobody was told: the run is
	// over, and the album is not one whose format could not be resolved.
	if err := asked.stopped(); err != nil {
		return err
	}
	// Asked for, not delivered: an album can open with a track that only
	// exists as MP3 and go on in FLAC, and those tracks hold the genres.
	var genres []string
	if d.Opts.Quality != 5 && !d.Opts.MetaOnly {
		genres = d.resolveGenres(ctx, meta)
	}
	title := getTitle(meta)
	artist := nestedStr(meta, "artist", "name")

	tracklist, _ := meta["tracks"].(map[string]interface{})
	rawItems, _ := tracklist["items"].([]interface{})

	// resolveFormat leaves bit depth / sampling rate nil for MP3 and for a
	// format it could not resolve; %v would print them as "<nil>/<nil>".
	quality := fileFormat
	if bitDepth != nil && samplingRate != nil {
		quality = fmt.Sprintf("%s %v/%v", fileFormat, bitDepth, samplingRate)
	}
	d.announceAlbum(title, artist, quality, len(rawItems))

	albumDir, err := d.albumFolder(d.termOut(), meta, baseDir, fileFormat, bitDepth, samplingRate)
	if err != nil {
		return fmt.Errorf("resolve album directory: %w", err)
	}
	if err := d.makeDir(albumDir); err != nil {
		return fmt.Errorf("create album directory %q: %w", albumDir, err)
	}

	if err := d.saveAlbumJSON(body, albumDir); d.Opts.MetaOnly {
		return err
	}
	d.downloadAlbumExtras(ctx, meta, albumDir)

	// Tracks
	if tracklist == nil {
		return fmt.Errorf("no tracks in album %s", albumID)
	}

	digits := discDigits(rawItems)
	trackFmt := cleanFormatStr(d.termOut(), d.Opts.TrackFormat, fileFormat)
	// Only for the pre-download skip probe: the delivered format is not known
	// until the file URL comes back, and downloadAndTag reads it from there. A
	// wrong guess here costs one extra track/getFileUrl, never a bad file.
	isMP3 := d.Opts.Quality == 5

	if d.Opts.DryRun {
		return d.planAlbumTracks(ctx, rawItems, albumDir, digits, meta, genres, trackFmt, asked)
	}

	p := d.newProgress(ctx)
	restore := d.withBars(p)
	jobs := d.collectTrackJobs(p, rawItems, albumDir, digits, meta, trackFmt, isMP3)
	// Only with a track to put it in: an album already on disk asks for none.
	var art []byte
	if len(jobs) > 0 {
		art = d.fetchEmbedArt(ctx, coverURL(nil, meta, false))
	}
	failures := d.runTrackJobs(ctx, jobs, meta, genres, art, trackFmt, asked)
	if p != nil {
		p.Wait()
	}
	restore()

	// A stopped album is neither complete nor failed, and must not say
	// "Completed" either.
	if err := ctx.Err(); err != nil {
		return err
	}
	// A blocked account or a spent budget is not an album missing some
	// tracks: the cause goes back alone, and the caller stops.
	for _, f := range failures {
		if stopsRun(f.err) {
			return f.err
		}
	}
	if len(failures) > 0 {
		return d.reportIncomplete(title, len(rawItems), failures)
	}
	fmt.Fprintf(d.termOut(), "\033[32m✓  Completed: %s\033[0m\n\n", title)
	return nil
}

// albumFolder is the folder of an album delivered in the given format.
// Individual values are sanitised inside expandPlaceholders, so literal "/"
// written in FolderFormat survives as a subfolder separator (translated to
// the OS separator by filepath.FromSlash). What cleanFormatStr has to say
// goes to w.
func (d *Downloader) albumFolder(w io.Writer, meta map[string]interface{}, baseDir, fileFormat string, bitDepth, samplingRate interface{}) (string, error) {
	folderFmt := cleanFormatStr(w, d.Opts.FolderFormat, fileFormat)
	folderName := expandPlaceholders(folderFmt, map[string]string{
		"{artist}":        nestedStr(meta, "artist", "name"),
		"{album}":         getTitle(meta),
		"{year}":          releaseYear(meta),
		"{bit_depth}":     fmt.Sprintf("%v", bitDepth),
		"{sampling_rate}": fmt.Sprintf("%v", samplingRate),
		"{format}":        fileFormat,
	})
	return safeJoin(baseDir, filepath.FromSlash(folderName))
}

// albumFormat is resolveFormat that asks nothing of Qobuz for an album
// already downloaded.
//
// The folder is named after the format a track/getFileUrl answer reports, so
// an album whose every track was on disk still cost one such request per run
// just to find them: a discography downloaded long ago, a hundred requests
// to fetch nothing. The DB now remembers the format each album came in, and
// it is taken from there when, with it, every track is found.
//
// Only then. With a track left to download the link is asked for as before:
// what Qobuz serves can change, and a folder named after last time's answer
// would hold files that are something else.
func (d *Downloader) albumFormat(ctx context.Context, meta map[string]interface{}, albumID, baseDir string) (fileFormat string, bitDepth, samplingRate interface{}, asked urlAnswers) {
	if d.db != nil {
		if e, ok := d.db.album(albumID); ok && e.layout == d.layout {
			// As resolveFormat leaves them: nil when there is none to name.
			if e.bitDepth != "" && e.samplingRate != "" {
				bitDepth, samplingRate = e.bitDepth, e.samplingRate
			}
			if d.haveWholeAlbum(meta, baseDir, e.format, bitDepth, samplingRate) {
				return e.format, bitDepth, samplingRate, nil
			}
		}
	}
	fileFormat, bitDepth, samplingRate, asked = d.resolveFormat(ctx, meta)
	// "Unknown" is no answer to remember, and a dry run writes nothing.
	if d.db != nil && !d.Opts.DryRun && fileFormat != "Unknown" {
		e := albumEntry{layout: d.layout, format: fileFormat}
		if bitDepth != nil && samplingRate != nil {
			e.bitDepth, e.samplingRate = fmt.Sprintf("%v", bitDepth), fmt.Sprintf("%v", samplingRate)
		}
		if err := d.db.rememberAlbum(albumID, e); err != nil {
			fmt.Fprintf(d.termOut(), "\033[33mWarning: could not record album in DB: %v\033[0m\n", err)
		}
	}
	return fileFormat, bitDepth, samplingRate, asked
}

// haveWholeAlbum reports whether every track of the album is in the DB and on
// disk where an album delivered in the given format puts it. It is the check
// collectTrackJobs makes, and says nothing: that one speaks for the run.
func (d *Downloader) haveWholeAlbum(meta map[string]interface{}, baseDir, fileFormat string, bitDepth, samplingRate interface{}) bool {
	items, _ := walkKeys(meta, []string{"tracks", "items"}).([]interface{})
	albumDir, err := d.albumFolder(io.Discard, meta, baseDir, fileFormat, bitDepth, samplingRate)
	if err != nil || len(items) == 0 {
		return false
	}
	trackFmt := cleanFormatStr(io.Discard, d.Opts.TrackFormat, fileFormat)
	digits := discDigits(items)
	for _, it := range items {
		track, ok := it.(map[string]interface{})
		if !ok {
			continue
		}
		if !d.db.has(idStr(track["id"])) {
			return false
		}
		path, err := finalTrackPath(discDir(albumDir, track, digits), track, meta, trackFmt, d.Opts.Quality == 5)
		if err != nil {
			return false
		}
		if _, err := os.Stat(path); err != nil {
			return false
		}
	}
	return true
}

// reportIncomplete closes an album some of whose tracks failed. Each failure
// was printed as it happened, but among the bars and the other tracks' lines
// it was easy to miss, and the album then ended in a green "Completed". So
// the album ends in red instead, naming every track it lacks, and the same
// goes back as an error: that is what reaches the user under the TUI, where
// nothing printed here is seen, and at the end of a run of many albums.
func (d *Downloader) reportIncomplete(title string, tracks int, failures []trackFailure) error {
	w := d.termOut()
	fmt.Fprintf(w, "\033[1;31m✗  INCOMPLETE: %s — %d of %d tracks failed\033[0m\n", title, len(failures), tracks)
	parts := make([]string, len(failures))
	for i, f := range failures {
		name := fmt.Sprintf("%d. %s", int(nestedFloat(f.track, "track_number")), getTitle(f.track))
		fmt.Fprintf(w, "\033[31m     %s: %v\033[0m\n", name, f.err)
		parts[i] = fmt.Sprintf("%s (%v)", name, f.err)
	}
	fmt.Fprintln(w)
	// One line: the TUI's footer has a single one, and a run's errors are
	// joined one per line.
	return &incompleteError{title, len(failures), tracks, strings.Join(parts, "; ")}
}

// shouldSkipAlbum applies the early validation gates (streamable flag and the
// IgnoreSingles filter). When the album must be skipped it prints the reason
// and returns true.
func (d *Downloader) shouldSkipAlbum(meta map[string]interface{}, albumID string) bool {
	if streamable, ok := meta["streamable"].(bool); ok && !streamable {
		fmt.Fprintf(d.termOut(), "\033[90mAlbum %s is not streamable, skipping\033[0m\n", albumID)
		return true
	}
	if d.Opts.IgnoreSingles {
		releaseType, _ := meta["release_type"].(string)
		artistName := nestedStr(meta, "artist", "name")
		if releaseType != "album" || artistName == "Various Artists" {
			title, _ := meta["title"].(string)
			fmt.Fprintf(d.termOut(), "\033[90mIgnoring Single/EP/VA: %s\033[0m\n", title)
			return true
		}
	}
	return false
}

// downloadAlbumExtras fetches the cover image and booklet PDF when present and
// not disabled by Options, and saves the album's description.
func (d *Downloader) downloadAlbumExtras(ctx context.Context, meta map[string]interface{}, albumDir string) {
	d.downloadCover(ctx, nestedStr(meta, "image", "large"), albumDir)
	d.saveDescription(meta, albumDir)
	if goodies, ok := meta["goodies"].([]interface{}); ok && len(goodies) > 0 {
		if g, ok := goodies[0].(map[string]interface{}); ok {
			if pdfURL, _ := g["url"].(string); pdfURL != "" {
				d.downloadExtra(ctx, pdfURL, filepath.Join(albumDir, bookletFile))
			}
		}
	}
}

// downloadCover saves the image at imgURL as dir's cover, in its original size
// with OGCover. It does nothing with NoCover or without an image.
func (d *Downloader) downloadCover(ctx context.Context, imgURL, dir string) {
	if d.Opts.NoCover || imgURL == "" {
		return
	}
	if d.Opts.OGCover {
		imgURL = ogCoverURL(imgURL)
	}
	d.downloadExtra(ctx, imgURL, filepath.Join(dir, coverFile))
}

// ogCoverURL is the original-size image behind imgURL, the 600 px one the
// metadata names.
func ogCoverURL(imgURL string) string {
	return strings.Replace(imgURL, "_600.", "_org.", 1)
}

// embedsSmallCover reports whether tracks embed the 600 px image at imgURL
// instead of cover.jpg: when cover.jpg is the original. An original can be
// several megabytes, and embedded it is paid for once per track; the picture
// in a file is for players that cannot read the one in the folder.
func (d *Downloader) embedsSmallCover(imgURL string) bool {
	return d.Opts.EmbedArt && d.Opts.OGCover && !d.Opts.NoCover && ogCoverURL(imgURL) != imgURL
}

// coverURL is the cover the metadata names for a track: its album's, which a
// loose track carries itself.
func coverURL(track, album map[string]interface{}, isTrack bool) string {
	if isTrack {
		return nestedStr(track, "album", "image", "large")
	}
	return nestedStr(album, "image", "large")
}

// artCache holds the last image fetched to embed, so the tracks of one album
// that follow each other in a playlist share a request. Only the last: a
// playlist can be any length.
type artCache struct {
	mu   sync.Mutex
	url  string
	data []byte
}

// fetchEmbedArt returns the image the tracks embed when that is not
// cover.jpg (see embedsSmallCover), nil otherwise. It is held in memory and
// never reaches the disk. A failure is reported and leaves the tracks with
// no picture: embedding the original in its place is what this avoids.
func (d *Downloader) fetchEmbedArt(ctx context.Context, imgURL string) []byte {
	if !d.embedsSmallCover(imgURL) {
		return nil
	}
	d.art.mu.Lock()
	defer d.art.mu.Unlock()
	if d.art.url == imgURL {
		return d.art.data
	}
	data, err := d.fetchImage(ctx, imgURL)
	if ctx.Err() != nil {
		return nil // stopping is not a failure to report, or to remember
	}
	if err != nil {
		fmt.Fprintf(d.termOut(), "\033[33mWarning: could not fetch the cover to embed, tracks get none: %v\033[0m\n", err)
	}
	d.art.url, d.art.data = imgURL, data
	return data
}

// fetchImage reads the image at rawURL into memory, up to what a FLAC
// PICTURE block holds.
func (d *Downloader) fetchImage(ctx context.Context, rawURL string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	api.SetBrowserHeaders(req)
	resp, err := d.httpClient.Do(req)
	if err != nil {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err // without the URL, as everywhere
		}
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxFLACPicture+1))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, errors.New("the image is empty")
	}
	if len(data) > maxFLACPicture {
		return nil, fmt.Errorf("it is over the %d bytes a FLAC block holds", maxFLACPicture)
	}
	return data, nil
}

// saveDescription writes the album's description, when it has one, as
// description.txt in dir, next to the cover. The text is written as Qobuz
// sends it, markup included. Like the cover, a file already there is kept,
// and it only takes its name once whole. A failure is reported and costs
// nothing else: the tracks still download.
func (d *Downloader) saveDescription(album map[string]interface{}, dir string) {
	text, _ := album["description"].(string)
	if strings.TrimSpace(text) == "" {
		return
	}
	dest := filepath.Join(dir, descFile)
	if d.Opts.DryRun {
		d.planWrite(dest, false)
		return
	}
	if onDisk(dest) {
		return
	}
	tmp := dest + ".tmp"
	err := os.WriteFile(tmp, []byte(text), 0644)
	if err == nil {
		err = os.Rename(tmp, dest)
	}
	if err != nil {
		os.Remove(tmp)
		fmt.Fprintf(d.termOut(), "\033[31mError writing %s: %v\033[0m\n", descFile, err)
	}
}

// saveAlbumJSON writes the body of the album/get response as album.json in
// dir, so the album can be worked on later (tagged again, say) without asking
// for it. Unlike the cover it replaces a file already there: it is what Qobuz
// said on this run, and nothing the user edits. It only takes its name once
// whole, so a failed write leaves the earlier one. A failure is printed, and
// returned for the run that asked for nothing else; in a download the tracks
// go on.
func (d *Downloader) saveAlbumJSON(body []byte, dir string) error {
	dest := filepath.Join(dir, albumFile)
	if d.Opts.DryRun {
		d.planWrite(dest, true)
		return nil
	}
	tmp := dest + ".tmp"
	err := os.WriteFile(tmp, indentJSON(body), 0644)
	if err == nil {
		err = os.Rename(tmp, dest)
	}
	if err != nil {
		os.Remove(tmp)
		fmt.Fprintf(d.termOut(), "\033[31mError writing %s: %v\033[0m\n", albumFile, err)
		return fmt.Errorf("write %s: %w", albumFile, err)
	}
	if d.Opts.MetaOnly {
		fmt.Fprintf(d.termOut(), "\033[32m✓  %s\033[0m\n\n", dest)
	}
	return nil
}

// indentJSON is body laid out for reading, two spaces a level, ending in a
// newline. Only the whitespace between the tokens changes: the body is not
// decoded, so the keys keep Qobuz's order and every number and string its
// spelling, which encoding the decoded map would not (keys sorted, a long id
// as 1.2e+19). A body that is not JSON is returned as it is.
func indentJSON(body []byte) []byte {
	var out bytes.Buffer
	if err := json.Indent(&out, bytes.TrimSpace(body), "", "  "); err != nil {
		return body
	}
	out.WriteByte('\n')
	return out.Bytes()
}

// discDigits is how many digits the "Disc N" folders of the album number
// their disc with, or 0 when the tracklist sits on a single disc and gets no
// such folders. It is the width of the highest disc number, so "Disc 2" sorts
// before "Disc 10" as "Disc 02", while an album of up to nine discs keeps the
// unpadded name: padding everywhere would move every multi-disc album already
// in a library, and the run would download it all again next to the old one.
func discDigits(rawItems []interface{}) int {
	mediaNumbers := map[float64]bool{}
	highest := 1
	for _, t := range rawItems {
		if track, ok := t.(map[string]interface{}); ok {
			if mn, ok := track["media_number"].(float64); ok {
				mediaNumbers[mn] = true
				highest = max(highest, int(mn))
			}
		}
	}
	if len(mediaNumbers) < 2 {
		return 0
	}
	return len(strconv.Itoa(highest))
}

// discDir is the directory a track of the album goes in: albumDir, or its
// "Disc N" subfolder when the album has more than one disc (digits > 0, see
// discDigits).
func discDir(albumDir string, track map[string]interface{}, digits int) string {
	if digits == 0 {
		return albumDir
	}
	return filepath.Join(albumDir, fmt.Sprintf("Disc %0*d", digits, discNumber(track)))
}

// discNumber is the disc a track is on; a track without media_number counts
// as disc 1. Checked like discDigits does: an unchecked assertion crashed the
// program on such a track.
func discNumber(track map[string]interface{}) int {
	mn, _ := track["media_number"].(float64)
	return max(1, int(mn))
}

// collectTrackJobs is Phase 1 of an album download, and touches no network:
// it works out each track's path, drops the ones already downloaded, and
// registers a progress bar on p for the rest, in album order.
//
// The skip check requires BOTH a DB entry and the file present on disk — this
// way, deleting an album from disk causes it to be re-downloaded on the next
// run instead of silently skipped (only the cover would end up recreated).
func (d *Downloader) collectTrackJobs(p *mpb.Progress, rawItems []interface{}, albumDir string, discDigits int, albumMeta map[string]interface{}, trackFmt string, isMP3 bool) []trackJob {
	var jobs []trackJob
	for idx, t := range rawItems {
		track, ok := t.(map[string]interface{})
		if !ok {
			continue
		}
		trackID := idStr(track["id"])

		// Compute the disc-aware directory before the skip check so the
		// existence probe looks at the exact path downloadAndTag will write.
		// resolveLinks creates it, once the track is known to download.
		trackDir := discDir(albumDir, track, discDigits)

		if finalPath, err := finalTrackPath(trackDir, track, albumMeta, trackFmt, isMP3); err == nil {
			if d.alreadyHave(trackID, finalPath) {
				continue
			}
		}

		trackNum := int(nestedFloat(track, "track_number"))
		bar := d.newBar(p, idx, trackNum, getTitle(track), trackID)
		jobs = append(jobs, trackJob{idx, track, trackDir, trackID, bar})
	}
	return jobs
}

// runTrackJobs is Phase 2 of an album download, a two-stage pipeline:
// resolveLinks asks for each track's link in order, and d.Opts.Workers
// goroutines download, tag and record what it hands them.
//
// Asking for every link first kept the first download waiting on all of them
// — 14 calls of ~180 ms on a 12-track album, 39 % of its time — and the links
// expire, so the last ones aged the most. Now the resolver runs at most
// cap(ready) jobs ahead of the workers.
//
// Cancellation stops the resolver and keeps the workers from starting
// anything new; in-flight downloads observe ctx via downloadAndTag.
//
// It returns the tracks that failed, in album order. Each job's outcome is
// written to its own slot by one goroutine — the resolver for a track that
// gets no link, the worker it was handed to otherwise — and read once the
// workers are done, which is after the resolver closed ready.
func (d *Downloader) runTrackJobs(ctx context.Context, jobs []trackJob, meta map[string]interface{}, genres []string, art []byte, trackFmt string, asked urlAnswers) []trackFailure {
	outcome := make([]error, len(jobs))
	ready := make(chan readyJob, d.Opts.Workers)
	go d.resolveLinks(ctx, jobs, asked, ready, outcome)

	var wg sync.WaitGroup
	for range d.Opts.Workers {
		wg.Go(func() {
			for j := range ready {
				outcome[j.slot] = d.downloadJob(ctx, j, meta, genres, art, trackFmt)
				d.pace.finish()
			}
		})
	}
	wg.Wait()

	// After a cancel these are the tracks cut short, not failures: the
	// caller looks at ctx first.
	var failures []trackFailure
	for i, err := range outcome {
		if err != nil {
			failures = append(failures, trackFailure{jobs[i].track, err})
		}
	}
	return failures
}

// resolveLinks is the pipeline's first stage. It hands on each job with its
// link and its directory, and reports the ones that get neither, leaving
// why in their slot of outcome. It closes ready when it is done or ctx is
// cancelled.
func (d *Downloader) resolveLinks(ctx context.Context, jobs []trackJob, asked urlAnswers, ready chan<- readyJob, outcome []error) {
	defer close(ready)
	for i, j := range jobs {
		// With a delay set, this is where the track before has to be over
		// and the pause after it spent: the link is asked for after both.
		if d.pace.start(ctx, j.trackID) != nil {
			return
		}
		info, err := asked.fileURL(ctx, d, j.trackID)
		if ctx.Err() != nil {
			d.pace.release()
			return // stopping is not a failure to report
		}
		if err == nil {
			if derr := os.MkdirAll(j.trackDir, 0755); derr != nil {
				err = fmt.Errorf("cannot create directory %q: %w", j.trackDir, derr)
			}
		}
		if stopsRun(err) {
			// The rest would get the same answer: one line says it, and
			// every bar still has to be dropped or p.Wait never returns.
			// A spent budget is not this track's failure: its line is the
			// run's, printed by whoever ends it.
			if isBlocked(err) {
				d.skipTrack(j, err)
			} else {
				d.dropTrack(j, err)
			}
			outcome[i] = err
			for _, rest := range jobs[i+1:] {
				d.dropTrack(rest, err)
			}
			d.pace.release()
			return
		}
		if err != nil {
			d.skipTrack(j, err)
			outcome[i] = err
			d.pace.finish()
			continue
		}
		select {
		case ready <- readyJob{j, info, i}: // the worker finishes it
		case <-ctx.Done():
			d.pace.release()
			return
		}
	}
}

// downloadJob is the pipeline's second stage, run by each worker. It returns
// why the track was not downloaded, if it was not.
func (d *Downloader) downloadJob(ctx context.Context, j readyJob, meta map[string]interface{}, genres []string, art []byte, trackFmt string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	finalFile, err := d.downloadAndTag(ctx, j.trackDir, j.trackURL, j.track, meta, genres, art, false, trackFmt, j.bar)
	if err != nil {
		d.failTrack(j.bar, j.trackID, err)
		fmt.Fprintf(d.termOut(), "\033[31mTrack %s failed: %v. Skipping...\033[0m\n", j.trackID, err)
		return err
	}
	d.recordDownloaded(j.trackID, d.layout, finalFile)
	return nil
}

// skipTrack reports a track that failed before its download started. Under the
// TUI its row says why: otherwise it would sit there pending, with the batch
// counter stuck below its total. An mpb bar is dropped, so the terminal shows
// only the message, as it did when the link was asked for before the bars.
func (d *Downloader) skipTrack(j trackJob, err error) {
	fmt.Fprintf(d.termOut(), "\033[31m%s (track %s): %v. Skipping...\033[0m\n", getTitle(j.track), j.trackID, err)
	d.dropTrack(j, err)
}

// dropTrack is skipTrack without the line on the terminal.
func (d *Downloader) dropTrack(j trackJob, err error) {
	if d.tui != nil {
		d.failTrack(j.bar, j.trackID, err)
		return
	}
	j.bar.Abort(true)
}

// resolveFormat reports the format the album will actually be delivered in, by
// asking the API for a real file URL.
//
// It walks the tracklist instead of trusting items[0], and honours the
// configured quality fallback, because "Unknown" is not a harmless answer: it
// makes cleanFormatStr discard the user's whole folder template (issue #22).
// One track that cannot be resolved — unavailable in the region, a sample, or
// simply not offered at the requested quality while the rest are — used to
// rename the entire album.
//
// Every answer it got comes back in asked, so the tracks it looked at are not
// asked for again.
func (d *Downloader) resolveFormat(ctx context.Context, albumMeta map[string]interface{}) (fileFormat string, bitDepth, samplingRate interface{}, asked urlAnswers) {
	if d.Opts.Quality == 5 {
		return "MP3", nil, nil, nil
	}
	tracks, _ := albumMeta["tracks"].(map[string]interface{})
	if tracks == nil {
		return "Unknown", nil, nil, nil
	}
	items, _ := tracks["items"].([]interface{})

	asked = urlAnswers{}
	for _, it := range items {
		track, _ := it.(map[string]interface{})
		if track == nil {
			continue
		}
		trackID := idStr(track["id"])
		// The same lookup collectTrackJobs does: a preview or an unplayable
		// response says nothing about the format the album is served in.
		info, err := d.fileURL(ctx, trackID)
		asked[trackID] = urlAnswer{info, err}
		if stopsRun(err) {
			break // the next track would be told the same: see urlAnswers.stopped
		}
		if err != nil {
			continue
		}

		if restrictions, ok := info["restrictions"].([]interface{}); ok {
			for _, r := range restrictions {
				rm, _ := r.(map[string]interface{})
				if code, _ := rm["code"].(string); code == qlDowngrade {
					fmt.Fprintf(d.termOut(), "\033[90mQuality downgraded for this release\033[0m\n")
				}
			}
		}
		if deliveredIsMP3(info, d.Opts.Quality) {
			return "MP3", nil, nil, asked
		}
		return "FLAC", info["bit_depth"], info["sampling_rate"], asked
	}
	return "Unknown", nil, nil, asked
}

// urlAnswer is the outcome of Downloader.fileURL for one track.
type urlAnswer struct {
	info map[string]interface{}
	err  error
}

// urlAnswers holds the fileURL answers an album already has, by track id.
type urlAnswers map[string]urlAnswer

// fileURL returns the answer already held for trackID, and asks d for it
// otherwise. Each answer is handed out once: a link kept for later only
// grows older.
// stopped returns the answer that ends the run, if resolveFormat was given
// one: the account is blocked, or the daily budget is spent.
func (a urlAnswers) stopped() error {
	for _, ans := range a {
		if stopsRun(ans.err) {
			return ans.err
		}
	}
	return nil
}

func (a urlAnswers) fileURL(ctx context.Context, d *Downloader, trackID string) (map[string]interface{}, error) {
	if ans, ok := a[trackID]; ok {
		delete(a, trackID)
		return ans.info, ans.err
	}
	return d.fileURL(ctx, trackID)
}
