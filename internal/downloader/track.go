package downloader

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/vbauerster/mpb/v8"

	"github.com/zhiguangwang/qobuz-dl-go/v2/internal/api"
	"github.com/zhiguangwang/qobuz-dl-go/v2/internal/ledger"
	"github.com/zhiguangwang/qobuz-dl-go/v2/internal/ui"
)

// downloadTrackByID downloads one track on its own, into its album's folder.
func (d *Downloader) downloadTrackByID(ctx context.Context, trackID, baseDir string) error {
	// Before the pause: nothing is asked of Qobuz for it, so none is owed.
	if d.skipKnownTrack(trackID, baseDir) {
		return nil
	}
	if err := d.pace.pause(ctx, ""); err != nil {
		return err
	}
	defer d.pace.mark()
	t, err := d.prepareTrack(ctx, trackID, baseDir, 1)
	if err != nil || t == nil {
		return err
	}
	p := d.newProgress(ctx)
	restore := d.withBars(p)
	err = d.fetchTrack(ctx, t, p)
	if p != nil {
		p.Wait()
	}
	restore()
	return err
}

// looseTrack is a track fetched on its own — a track URL, a playlist entry or
// a CSV row — with everything ready but its bytes.
type looseTrack struct {
	trackID  string
	meta     map[string]interface{}
	trackURL map[string]interface{}
	dir      string
	genres   []string // the values of its GENRE tag, from resolveGenres
	art      []byte   // the cover to embed when it is not cover.jpg, from fetchEmbedArt
	trackFmt string
	title    string
	idx      int    // its position in the batch, for its bar
	layout   string // what the DB records its file under, see looseLayout
}

// prepareTrack does everything for a loose track short of downloading it: the
// link and the metadata, the folder, the skip check, the cover and the header.
// It returns nil, nil for a track already downloaded. idx is the track's
// position in its batch.
//
// Its callers try skipKnownTrack first: a track is only here because the DB
// could not say where it is.
func (d *Downloader) prepareTrack(ctx context.Context, trackID, baseDir string, idx int) (*looseTrack, error) {
	// The path depends on the format the link reports, so this skip check
	// comes after the link; see the alreadyHave call below.
	trackURL, err := d.fileURL(ctx, trackID)
	if err != nil {
		if d.Opts.DryRun && !stopsRun(err) {
			d.plan.count(func(p *dryPlan) *int { return &p.unavailable })
		}
		return nil, fmt.Errorf("get track URL: %w", err)
	}

	meta, err := d.Client.GetTrackMeta(ctx, trackID)
	if err != nil {
		return nil, err
	}

	title := getTitle(meta)
	performer := nestedStr(meta, "performer", "name")
	if performer == "" {
		performer = nestedStr(meta, "album", "artist", "name")
	}

	bitDepth, _ := trackURL["bit_depth"].(float64)
	samplingRate, _ := trackURL["sampling_rate"].(float64)
	isMP3 := deliveredIsMP3(trackURL, d.Opts.Quality)
	fileFormat := "FLAC"
	if isMP3 {
		fileFormat = "MP3"
	}

	albumTitle := nestedStr(meta, "album", "title")
	albumArtist := nestedStr(meta, "album", "artist", "name")
	year := ""
	if rd := nestedStr(meta, "album", "release_date_original"); len(rd) >= 4 {
		year = rd[:4]
	}

	folderFmt := cleanFormatStr(d.termOut(), d.Opts.FolderFormat, fileFormat)
	folderName := expandPlaceholders(folderFmt, map[string]string{
		"{artist}":        albumArtist,
		"{album}":         albumTitle,
		"{year}":          year,
		"{bit_depth}":     fmt.Sprintf("%v", int(bitDepth)),
		"{sampling_rate}": fmt.Sprintf("%v", samplingRate),
		"{format}":        fileFormat,
	})
	trackDir, err := safeJoin(baseDir, filepath.FromSlash(folderName))
	if err != nil {
		return nil, fmt.Errorf("resolve track directory: %w", err)
	}
	if err := d.makeDir(trackDir); err != nil {
		return nil, fmt.Errorf("create track directory %q: %w", trackDir, err)
	}

	trackFmt := cleanFormatStr(d.termOut(), d.Opts.TrackFormat, fileFormat)

	// Skip only if recorded in the DB AND the file is still on disk. Done
	// here (after trackDir + trackFmt are known) so the on-disk probe hits
	// the exact path downloadAndTag will write. Before the dry-run branch: a
	// track skipped here fetches no cover either, so the plan must not list one.
	if finalPath, err := finalTrackPath(trackDir, meta, meta, trackFmt, isMP3); err == nil {
		if d.alreadyHave(trackID, finalPath) {
			if d.Opts.DryRun {
				d.plan.claim(finalPath, trackID)
				d.plan.count(func(p *dryPlan) *int { return &p.onDisk })
				d.dryf("track     %s", describeTrack(meta, nil, false))
				d.dryf("  skip    %s (already downloaded)", finalPath)
				return nil, nil
			}
			// Recorded by its id alone, or under other settings: with its
			// place the next run skips it before the link.
			d.recordDownloaded(trackID, d.looseLayout(baseDir), finalPath)
			fmt.Fprintf(d.termOut(), "\033[90mTrack %s already downloaded, skipping\033[0m\n", trackID)
			return nil, nil
		}
	}

	// Here, in the resolver and ahead of the download, so the tags are whole
	// before the track starts. Only the FLAC tags hold them.
	var genres []string
	if album, _ := meta["album"].(map[string]interface{}); album != nil && !isMP3 {
		genres = d.resolveGenres(ctx, album)
	}

	if d.Opts.DryRun {
		d.downloadCover(ctx, nestedStr(meta, "album", "image", "large"), trackDir)
		d.saveDescription(albumOf(meta), trackDir)
		d.planTrack(trackDir, trackURL, meta, meta, genres, true, trackFmt)
		return nil, nil
	}

	// Before the download, not alongside it: the tagger reads it to embed.
	d.downloadCover(ctx, nestedStr(meta, "album", "image", "large"), trackDir)
	art := d.fetchEmbedArt(ctx, coverURL(meta, meta, true))
	d.saveDescription(albumOf(meta), trackDir)

	if d.tui != nil {
		d.tui.Send(ui.MsgAlbum{Title: title, Artist: performer, Format: fileFormat, Tracks: 1})
	} else {
		fmt.Fprintf(d.termOut(), "\n\033[1m♫  %s\033[0m  ·  \033[33m%s — %s\033[0m\n\n", title, performer, fileFormat)
	}

	return &looseTrack{trackID, meta, trackURL, trackDir, genres, art, trackFmt, title, idx, d.looseLayout(baseDir)}, nil
}

// fetchTrack downloads a prepared track with its bar on p, which is nil
// under the TUI.
func (d *Downloader) fetchTrack(ctx context.Context, t *looseTrack, p *mpb.Progress) error {
	bar := d.newBar(p, t.idx, int(nestedFloat(t.meta, "track_number")), t.title, t.trackID)
	finalFile, err := d.downloadAndTag(ctx, t.dir, t.trackURL, t.meta, t.meta, t.genres, t.art, true, t.trackFmt, bar)
	if err != nil {
		d.failTrack(bar, t.trackID, err)
		return err
	}
	d.recordDownloaded(t.trackID, t.layout, finalFile)
	fmt.Fprintf(d.termOut(), "\033[32m✓  Completed: %s\033[0m\n\n", t.title)
	return nil
}

// failTrack closes a failed track's bar. The TUI row shows the cause: termOut
// discards there, so the row is the only place it can appear.
func (d *Downloader) failTrack(bar ProgressBar, trackID string, err error) {
	if d.tui != nil {
		d.tui.Send(ui.MsgFailed{ID: trackID, Err: err})
		return
	}
	bar.Abort(false)
}

// recordDownloaded adds a finished track and the file it is in to the
// downloads DB, when there is one: under d.layout for a track of an album,
// under looseLayout for a loose one. The file is already on disk, so a
// failure here is only a warning.
func (d *Downloader) recordDownloaded(trackID, layout, finalFile string) {
	if d.db == nil {
		return
	}
	if abs, err := filepath.Abs(finalFile); err == nil {
		finalFile = abs
	}
	if err := d.db.add(trackID, layout, finalFile); err != nil {
		fmt.Fprintf(d.termOut(), "\033[33mWarning: could not record track in DB: %v\033[0m\n", err)
	}
}

// finalTrackPath computes the on-disk path a track will be written to. It is
// the single source of truth for track output naming: downloadAndTag calls it
// when writing, and callers call it before the skip check so alreadyHave looks
// at the same path. Uses safeJoin + filepath.FromSlash so subfolder templates
// (e.g. "{albumartist}/{album}/{tracktitle}") work portably and cannot escape
// dir via path traversal.
func finalTrackPath(dir string, trackMeta, albumMeta map[string]interface{}, trackFmt string, isMP3 bool) (string, error) {
	ext := ".flac"
	if isMP3 {
		ext = ".mp3"
	}

	trackTitle := getTitle(trackMeta)
	performer := nestedStr(trackMeta, "performer", "name")
	if performer == "" {
		performer = nestedStr(albumMeta, "artist", "name")
	}

	filenameAttrs := map[string]string{
		"{tracknumber}":   fmt.Sprintf("%0*d", trackNumberDigits(trackMeta, albumMeta), int(nestedFloat(trackMeta, "track_number"))),
		"{tracktitle}":    trackTitle,
		"{artist}":        performer,
		"{albumartist}":   nestedStr(albumMeta, "artist", "name"),
		"{bit_depth}":     fmt.Sprintf("%v", trackMeta["maximum_bit_depth"]),
		"{sampling_rate}": fmt.Sprintf("%v", trackMeta["maximum_sampling_rate"]),
		"{version}":       fmt.Sprintf("%v", trackMeta["version"]),
	}
	formatted := expandPlaceholders(trackFmt, filenameAttrs)

	// The length limit is per path component, so it applies to the file name
	// alone — any subfolder segments the template produced are left as they
	// are. Trimming the joined path instead (as this did until 2026-09-20)
	// mangled every file name once dir grew past the cap.
	prefix, name := "", formatted
	if i := strings.LastIndex(formatted, "/"); i >= 0 {
		prefix, name = formatted[:i+1], formatted[i+1:]
	}
	name = limitNameBytes(name, ext, idStr(trackMeta["id"]))

	finalFile, err := safeJoin(dir, filepath.FromSlash(prefix+name))
	if err != nil {
		return "", fmt.Errorf("resolve track path: %w", err)
	}
	return finalFile, nil
}

// trackNumberDigits is how many digits {tracknumber} is written with: as many
// as the highest track number on the track's disc needs, so that a disc
// sorts by name ("1." to "9.", "01." to "12.", "001." to "100.") without
// zeros no track of it needs.
//
// The disc is read off the album's tracklist. A loose track (playlist, CSV,
// track URL) comes without one and gets two digits: its folder mixes albums,
// so there is no highest number to measure against.
func trackNumberDigits(trackMeta, albumMeta map[string]interface{}) int {
	items, _ := walkKeys(albumMeta, []string{"tracks", "items"}).([]interface{})
	if len(items) == 0 {
		return 2
	}
	disc := discNumber(trackMeta)
	highest := 0
	for _, it := range items {
		if t, ok := it.(map[string]interface{}); ok && discNumber(t) == disc {
			highest = max(highest, int(nestedFloat(t, "track_number")))
		}
	}
	return len(strconv.Itoa(highest))
}

// alreadyHave reports whether a track may be skipped: it must be recorded in
// the downloads DB AND its file must still be present on disk. When the DB
// has the entry but the file is gone (e.g. the user deleted the album), we
// print a note so it is clear why a "previously downloaded" track is being
// re-fetched, then return false so the caller re-downloads it.
func (d *Downloader) alreadyHave(trackID, finalFile string) bool {
	if d.db == nil || !d.db.has(trackID) {
		return false
	}
	if _, err := os.Stat(finalFile); err == nil {
		return true
	}
	fmt.Fprintf(d.termOut(), "\033[90mTrack %s in DB but file is missing — re-downloading\033[0m\n", trackID)
	return false
}

// knownTrack is the file of a loose track that can be skipped with nothing
// asked of Qobuz: the DB recorded where it went, as a loose track of a run
// with these settings into baseDir, and the file is still there.
//
// A loose track's path depends on the format its link reports, so without the
// record every track of a playlist run again cost a track/getFileUrl and a
// track/get before it was found on disk. Anything else the DB holds about
// the track says nothing here — another quality or format, another
// directory, the same track as part of its album or of another playlist:
// this run would write a file of its own, and the track goes the long way,
// as before.
func (d *Downloader) knownTrack(trackID, baseDir string) (string, bool) {
	if d.db == nil {
		return "", false
	}
	layout, path := d.db.location(trackID)
	if path == "" || layout != d.looseLayout(baseDir) {
		return "", false
	}
	if _, err := os.Stat(path); err != nil {
		return "", false
	}
	return path, true
}

// looseLayout is the layout a loose track downloaded into baseDir is
// recorded under: the settings of the run and the directory. A track of an
// album is recorded under d.layout alone, which is never one of these.
func (d *Downloader) looseLayout(baseDir string) string {
	if abs, err := filepath.Abs(baseDir); err == nil {
		baseDir = abs
	}
	h := fnv.New64a()
	h.Write([]byte(baseDir))
	return fmt.Sprintf("%s-%016x", d.layout, h.Sum64())
}

// skipKnownTrack reports whether a loose track is one knownTrack finds, and
// says that it is skipped.
func (d *Downloader) skipKnownTrack(trackID, baseDir string) bool {
	path, ok := d.knownTrack(trackID, baseDir)
	if !ok {
		return false
	}
	if d.Opts.DryRun {
		d.plan.claim(path, trackID)
		d.plan.count(func(p *dryPlan) *int { return &p.onDisk })
		d.dryf("track     id %s", trackID)
		d.dryf("  skip    %s (already downloaded)", path)
		return true
	}
	fmt.Fprintf(d.termOut(), "\033[90mTrack %s already downloaded, skipping\033[0m\n", trackID)
	return true
}

func (d *Downloader) downloadAndTag(
	ctx context.Context,
	dir string,
	trackURLDict map[string]interface{},
	trackMeta map[string]interface{},
	albumMeta map[string]interface{},
	genres []string,
	art []byte,
	isTrack bool,
	trackFmt string,
	bar ProgressBar,
) (string, error) {
	// A name of its own, that no other download can have: by position
	// (".01.tmp") two runs in one folder shared it — two track URLs of one
	// album in two terminals — and one tagged and named the other's bytes.
	tmpFile := filepath.Join(dir, fmt.Sprintf(".qobuz-dl-%016x.tmp", rand.Uint64()))
	// Each fallback asks strictly below the last quality asked for, and a
	// link is renewed and a damaged file fetched again at most once per track,
	// so the loop ends whatever the responses claim.
	ceiling := d.Opts.Quality
	if fid, _ := trackURLDict["format_id"].(float64); fid != 0 {
		ceiling = min(ceiling, int(fid))
	}
	renewed, refetched := false, false
	for {
		isMP3, finalFile, err := d.trackTarget(dir, trackURLDict, trackMeta, albumMeta, trackFmt)
		if err != nil {
			return "", err
		}
		if _, err := os.Stat(finalFile); err == nil {
			if bar != nil {
				bar.Abort(true) // hide already-downloaded bars
			}
			return finalFile, nil
		}

		fileURL, _ := trackURLDict["url"].(string)
		// MP3 frames carry no checksum to verify, and no signature either.
		var check func(string) error
		if !isMP3 {
			check = d.flacCheck(ctx)
		}
		err = d.downloadWithProgress(ctx, fileURL, tmpFile, bar, check)
		if err == nil {
			err = d.tagAndRename(tmpFile, dir, finalFile, trackMeta, albumMeta, genres, art, isTrack, isMP3)
			if err != nil {
				os.Remove(tmpFile)
				return "", fmt.Errorf("save track: %w", err)
			}
			return finalFile, nil
		}
		os.Remove(tmpFile)
		err = fmt.Errorf("download: %w", err)
		if ctx.Err() != nil {
			return "", err
		}

		// A disk that cannot be written to fails every quality alike, and so
		// does a flac that does not run.
		if errors.Is(err, errLocalWrite) || errors.Is(err, errMD5Tool) {
			return "", err
		}

		// Damaged bytes say nothing about the quality: a splice or a cut is an
		// accident of the transfer, so the file is fetched once more. Damaged
		// twice, the track fails, and never falls back: a lower quality in its
		// place would hide that something is wrong with the file asked for.
		if errors.Is(err, errCorruptAudio) {
			if refetched {
				return "", err
			}
			refetched = true
			fmt.Fprintf(d.termOut(), "\033[33mTrack %s arrived damaged, downloading it again: %v\033[0m\n", idStr(trackMeta["id"]), err)
			if bar != nil {
				bar.SetCurrent(0)
			}
			continue
		}

		// An expired link says nothing about the quality: renew it at the
		// same one. Going straight to the fallback saved a 24-bit track as
		// 16-bit — or failed it with --no-fallback — on any album that took
		// longer to download than the links last.
		if errors.Is(err, errLinkExpired) && !renewed {
			renewed = true
			if fresh, ferr := d.fileURLAt(ctx, idStr(trackMeta["id"]), ceiling); ferr == nil {
				if bar != nil {
					bar.SetCurrent(0)
				}
				trackURLDict = fresh
				continue
			}
		}

		// getFileUrl can answer fine for a file the CDN cannot serve: album
		// 0060254736219, track 11 at 24 bit, sends 1 byte of 54 MB and hangs
		// up every time, while its 16-bit file downloads. So a quality whose
		// bytes never arrive is treated like one getFileUrl turns down.
		if !d.Opts.QualityFallback {
			return "", err
		}
		lower, q, ferr := d.fileURLBelow(ctx, idStr(trackMeta["id"]), ceiling)
		if isBlocked(ferr) {
			return "", ferr
		}
		if ferr != nil {
			return "", fmt.Errorf("%w, and no lower quality is available", err)
		}
		ceiling = q
		if bar != nil {
			bar.SetCurrent(0)
		}
		trackURLDict = lower
	}
}

// trackTarget reports where a track goes and whether it is MP3. It reads the
// format off the response, not Options.Quality: a fallback to 5 delivers MP3
// bytes for a lossless request, and the extension and the tagger have to
// follow the bytes.
func (d *Downloader) trackTarget(dir string, trackURLDict, trackMeta, albumMeta map[string]interface{}, trackFmt string) (bool, string, error) {
	isMP3 := deliveredIsMP3(trackURLDict, d.Opts.Quality)
	finalFile, err := finalTrackPath(dir, trackMeta, albumMeta, trackFmt, isMP3)
	if err != nil {
		return false, "", err
	}

	// Support subfolder templates in track_format (e.g. "{albumartist}/{album}/...").
	// safeJoin (inside finalTrackPath) already guaranteed the parent is inside dir.
	if parent := filepath.Dir(finalFile); parent != dir {
		if err := os.MkdirAll(parent, 0755); err != nil {
			return false, "", fmt.Errorf("create track parent directory %q: %w", parent, err)
		}
	}

	return isMP3, finalFile, nil
}

// tagAndRename tags the downloaded tmpFile and moves it to finalFile. A
// tagging failure is reported, and the untagged audio still kept. The error
// says the track did not reach finalFile, so it must not count as downloaded.
//
// art is the cover to embed when that is not cover.jpg (fetchEmbedArt). Nil
// where it should be one, the fetch failed and said so: nothing is embedded.
func (d *Downloader) tagAndRename(tmpFile, dir, finalFile string, trackMeta, albumMeta map[string]interface{}, genres []string, art []byte, isTrack, isMP3 bool) error {
	embed := d.Opts.EmbedArt
	if art == nil && d.embedsSmallCover(coverURL(trackMeta, albumMeta, isTrack)) {
		embed = false
	}
	var err error
	if isMP3 {
		err = tagMP3(tmpFile, dir, finalFile, trackMeta, albumMeta, isTrack, embed, art)
	} else {
		err = tagFLAC(d.termOut(), vendorString(d.Opts.Version), tmpFile, dir, finalFile, trackMeta, albumMeta, genres, isTrack, embed, art)
	}
	if err != nil {
		fmt.Fprintf(d.termOut(), "\033[31mWarning: could not tag %s: %v\033[0m\n", filepath.Base(finalFile), err)
		// Still rename even if tagging failed. The tagger syncs what it
		// writes; here the download itself takes the name.
		if err := syncFile(tmpFile); err != nil {
			return err
		}
		return os.Rename(tmpFile, finalFile)
	}
	return nil
}

// syncFile flushes the file at path to the disk.
func syncFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	err = f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// fileURL asks for the track at the requested quality and, when that cannot
// be served in full, at each lower one — never higher, which would overrule
// the cap the user set. Qobuz seldom says "not at this quality" with an HTTP
// error: it answers 200 with a 30-second preview, a zero sampling rate or no
// URL. Those used to skip the track silently without trying the quality below,
// so a track that failed at 7 downloaded fine at 6 (issue #12).
//
// It is the first link of a track, and so where the daily budget is checked:
// see checkBudget.
func (d *Downloader) fileURL(ctx context.Context, trackID string) (map[string]interface{}, error) {
	if err := d.checkBudget(); err != nil {
		return nil, err
	}
	info, err := d.Client.GetTrackURL(ctx, trackID, d.Opts.Quality, "")
	if err == nil {
		err = unservable(info)
	}
	if err == nil {
		return info, nil
	}
	if isBlocked(err) {
		return nil, err // no quality is served to a blocked account
	}
	err = fmt.Errorf("at %s: %w", Qualities[d.Opts.Quality], err)
	if !d.Opts.QualityFallback {
		return nil, err
	}
	info, _, ferr := d.fileURLBelow(ctx, trackID, d.Opts.Quality)
	if ferr != nil {
		return nil, fmt.Errorf("%w, and no lower quality is available", err)
	}
	return info, nil
}

// fileURLBelow returns the track at the best quality under ceiling that
// Qobuz serves in full, and the quality it asked for; it says so on the
// terminal.
func (d *Downloader) fileURLBelow(ctx context.Context, trackID string, ceiling int) (map[string]interface{}, int, error) {
	for _, q := range []int{27, 7, 6, 5} {
		if q >= ceiling {
			continue
		}
		info, qerr := d.fileURLAt(ctx, trackID, q)
		if isBlocked(qerr) {
			return nil, 0, qerr
		}
		if qerr == nil {
			fmt.Fprintf(d.termOut(), "\033[33mQuality fallback to %s for track %s\033[0m\n", Qualities[q], trackID)
			return info, q, nil
		}
	}
	return nil, 0, errors.New("no lower quality is available")
}

// checkBudget returns a *ledger.BudgetError when the daily budget of track
// requests (Options.Budget) is spent, nil otherwise and when there is none.
//
// It is asked once per track, before its first link (fileURL), and never
// inside one: a quality fallback or a renewed link goes out whatever the
// count says, so a track that was started is finished, and the count can end
// a few requests over. A track that needs no link — one the DB finds on disk
// — is not held back by a spent budget.
//
// The error stops the run like a blocked account does (stopsRun): what is
// downloading finishes, nothing else is started, and nothing counts as failed.
func (d *Downloader) checkBudget() error {
	if d.Opts.Budget == nil {
		return nil
	}
	return d.Opts.Budget()
}

// isOverBudget reports whether err is the daily budget being spent.
func isOverBudget(err error) bool {
	var spent *ledger.BudgetError
	return errors.As(err, &spent)
}

// stopsRun reports whether err ends the run and not just its track: Qobuz
// refuses the account, or the daily budget is spent. Every loop that carries
// on past a failure stops there.
func stopsRun(err error) bool {
	return isBlocked(err) || isOverBudget(err)
}

// isBlocked reports whether err is Qobuz refusing the account. Nothing after
// it can succeed, so every loop that carries on past a failure stops there.
func isBlocked(err error) bool {
	var blocked *api.BlockedError
	return errors.As(err, &blocked)
}

// fileURLAt asks for the track at exactly quality q and returns the answer
// only if it holds a full track to download.
func (d *Downloader) fileURLAt(ctx context.Context, trackID string, q int) (map[string]interface{}, error) {
	info, err := d.Client.GetTrackURL(ctx, trackID, q, "")
	if err == nil {
		err = unservable(info)
	}
	if err != nil {
		return nil, err
	}
	return info, nil
}

// unservable says why a successful track/getFileUrl response still has no
// full track to download, or returns nil.
func unservable(info map[string]interface{}) error {
	if _, isSample := info["sample"]; isSample {
		return errors.New("only a 30-second preview is offered")
	}
	if sr, _ := info["sampling_rate"].(float64); sr == 0 {
		return errors.New("no playable format is offered")
	}
	if u, _ := info["url"].(string); u == "" {
		return errors.New("no download URL is offered")
	}
	return nil
}

// albumOf is the album a track's metadata carries, nil when it has none.
func albumOf(track map[string]interface{}) map[string]interface{} {
	album, _ := track["album"].(map[string]interface{})
	return album
}
