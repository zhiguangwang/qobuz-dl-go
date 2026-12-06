package downloader

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// Dry run (Options.DryRun): every lookup the real run makes — metadata, and
// the file URL that decides format, folder and extension — but no audio, no
// cover, no booklet, and nothing written to disk, the downloads DB included.
// What the run would have done is printed instead, one "[dry-run]" line each.
//
// The branches sit where the real run touches the disk (makeDir,
// downloadExtra) or starts downloading (downloadAlbum, prepareTrack), so the
// names come out of the same code the real run uses.

// dryPlan is what a dry run has reported so far. A real run finds out from the
// disk that a folder or a cover is already there; a dry run writes nothing, so
// it has to remember what it already announced — and that is also what shows
// two tracks heading for the same file.
type dryPlan struct {
	mu    sync.Mutex
	dirs  map[string]bool
	files map[string]string // path → id of the track that owns it, "" for an extra

	newDirs, extras, download, onDisk, clashes, unavailable int
}

// claim records path for owner. It returns the earlier owner and false when
// the path was already taken.
func (p *dryPlan) claim(path, owner string) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if prev, taken := p.files[path]; taken {
		return prev, false
	}
	if p.files == nil {
		p.files = map[string]string{}
	}
	p.files[path] = owner
	return "", true
}

// has reports whether path was claimed.
func (p *dryPlan) has(path string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.files[path]
	return ok
}

// count adds one to the counter pick selects.
func (p *dryPlan) count(pick func(*dryPlan) *int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	*pick(p)++
}

// tracksUnder reports whether any track was planned, or found, below dir.
func (p *dryPlan) tracksUnder(dir string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	prefix := filepath.Clean(dir) + string(filepath.Separator)
	for path, owner := range p.files {
		if owner != "" && strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

// dryf prints one line of the plan.
func (d *Downloader) dryf(format string, a ...interface{}) {
	fmt.Fprintf(d.termOut(), "\033[36m[dry-run]\033[0m "+format+"\n", a...)
}

func onDisk(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// makeDir creates dir and its parents. In a dry run it says, once per
// directory, whether the run would create it.
func (d *Downloader) makeDir(dir string) error {
	if !d.Opts.DryRun {
		return os.MkdirAll(dir, 0755)
	}
	p := &d.plan
	p.mu.Lock()
	seen := p.dirs[dir]
	if p.dirs == nil {
		p.dirs = map[string]bool{}
	}
	p.dirs[dir] = true
	p.mu.Unlock()
	if seen {
		return nil
	}
	if onDisk(dir) {
		d.dryf("folder    %s (exists)", dir)
		return nil
	}
	p.count(func(p *dryPlan) *int { return &p.newDirs })
	d.dryf("mkdir     %s", dir)
	return nil
}

// planExtra is downloadExtra's dry run: a cover or a booklet.
func (d *Downloader) planExtra(rawURL, dest string) {
	if _, first := d.plan.claim(dest, ""); !first {
		return // a real run would find it on disk by now
	}
	if onDisk(dest) {
		d.dryf("keep      %s (already on disk)", dest)
		return
	}
	d.plan.count(func(p *dryPlan) *int { return &p.extras })
	d.dryf("fetch     %s", dest)
	d.dryf("            from %s", rawURL)
}

// planWrite is the dry run of a file the run writes itself, with nothing to
// fetch: the album's description, which a file on disk keeps, and album.json,
// which replaces it.
func (d *Downloader) planWrite(dest string, replace bool) {
	if _, first := d.plan.claim(dest, ""); !first {
		return
	}
	if !replace && onDisk(dest) {
		d.dryf("keep      %s (already on disk)", dest)
		return
	}
	d.dryf("write     %s", dest)
}

// planAlbumTracks is the dry run of collectTrackJobs + runTrackJobs: the same
// skip check and the same link per track, in album order.
func (d *Downloader) planAlbumTracks(ctx context.Context, rawItems []interface{}, albumDir string, discDigits int, albumMeta map[string]interface{}, genres []string, trackFmt string, asked urlAnswers) error {
	for _, t := range rawItems {
		track, ok := t.(map[string]interface{})
		if !ok {
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		trackID := idStr(track["id"])
		trackDir := discDir(albumDir, track, discDigits)

		// As in collectTrackJobs: a track in the DB and on disk costs no link.
		if guess, err := finalTrackPath(trackDir, track, albumMeta, trackFmt, d.Opts.Quality == 5); err == nil && d.alreadyHave(trackID, guess) {
			d.plan.claim(guess, trackID)
			d.plan.count(func(p *dryPlan) *int { return &p.onDisk })
			d.dryf("track     %s", describeTrack(track, nil, false))
			d.dryf("  skip    %s (already downloaded)", guess)
			continue
		}

		// Nothing is downloaded, but every link is asked for: a dry run
		// keeps the pause between tracks.
		if err := d.pace.pause(ctx, ""); err != nil {
			return err
		}
		info, err := asked.fileURL(ctx, d, trackID)
		d.pace.mark()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// The plan ends here, as the run would.
		if stopsRun(err) {
			return err
		}
		if err != nil {
			d.planUnavailable(track, err)
			continue
		}
		if trackDir != albumDir {
			d.makeDir(trackDir) //nolint:errcheck // never fails in a dry run
		}
		d.planTrack(trackDir, info, track, albumMeta, genres, false, trackFmt)
	}
	return nil
}

// planUnavailable reports a track the real run would skip with err.
func (d *Downloader) planUnavailable(track map[string]interface{}, err error) {
	d.plan.count(func(p *dryPlan) *int { return &p.unavailable })
	d.dryf("track     %s", describeTrack(track, nil, false))
	d.dryf("  \033[31mfail    %v\033[0m", err)
}

// planTrack is downloadAndTag's dry run: where the track would go, whether it
// would be downloaded at all, and the tags it would carry. info is the
// track/getFileUrl answer, which is what names the format actually delivered.
func (d *Downloader) planTrack(dir string, info, track, album map[string]interface{}, genres []string, isTrack bool, trackFmt string) {
	isMP3 := deliveredIsMP3(info, d.Opts.Quality)
	trackID := idStr(track["id"])
	d.dryf("track     %s", describeTrack(track, info, isMP3))

	final, err := finalTrackPath(dir, track, album, trackFmt, isMP3)
	if err != nil {
		d.plan.count(func(p *dryPlan) *int { return &p.unavailable })
		d.dryf("  \033[31mfail    %v\033[0m", err)
		return
	}
	if parent := filepath.Dir(final); parent != dir {
		d.makeDir(parent) //nolint:errcheck // never fails in a dry run
	}

	// Two tracks with one name: the real run saves whichever finishes first
	// and skips the other as already there, without a word (issue #23).
	if prev, first := d.plan.claim(final, trackID); !first {
		d.plan.count(func(p *dryPlan) *int { return &p.clashes })
		d.dryf("  \033[31mclash   %s — track %s already has this name, so only one of them would be saved\033[0m", final, prev)
		return
	}
	if onDisk(final) {
		d.plan.count(func(p *dryPlan) *int { return &p.onDisk })
		d.dryf("  skip    %s (already on disk)", final)
		return
	}
	d.plan.count(func(p *dryPlan) *int { return &p.download })
	d.dryf("  write   %s", final)

	if isMP3 {
		tags := buildMP3Tags(track, album, isTrack)
		for _, k := range slices.Sorted(maps.Keys(tags)) {
			if tags[k] != "" { // the writer leaves empty tags out
				d.dryf("  tag     %s=%s", k, tags[k])
			}
		}
	} else {
		// One line per value, as the file will hold them.
		for _, line := range buildFLACTags(track, album, genres, isTrack).lines() {
			d.dryf("  tag     %s", line)
		}
	}
	if d.Opts.EmbedArt {
		// Where readCover looks: a multi-disc album keeps its one cover
		// above the "Disc N" folders.
		if d.embedsSmallCover(coverURL(track, album, isTrack)) {
			// Fetched for the tags alone: cover.jpg is the original.
			d.dryf("  embed   cover art (600 px, not cover.jpg)")
		} else if slices.ContainsFunc(coverCandidates(dir), d.plan.has) || findCover(dir) != "" {
			d.dryf("  embed   cover art")
		} else {
			d.dryf("  \033[33membed   nothing: there would be no cover to embed\033[0m")
		}
	}
}

// describeTrack is the one-line description of a track in the plan: what
// Qobuz says about it and, when info is known, the format it delivers.
func describeTrack(track, info map[string]interface{}, isMP3 bool) string {
	parts := []string{
		fmt.Sprintf("%02d. %s", int(nestedFloat(track, "track_number")), getTitle(track)),
		"id " + idStr(track["id"]),
	}
	switch {
	case info == nil:
	case isMP3:
		parts = append(parts, "MP3 320 kbps")
	default:
		parts = append(parts, fmt.Sprintf("FLAC %v bit / %v kHz", info["bit_depth"], info["sampling_rate"]))
	}
	if secs := int(nestedFloat(track, "duration")); secs > 0 {
		parts = append(parts, formatDuration(secs))
	}
	if isrc := nestedStr(track, "isrc"); isrc != "" {
		parts = append(parts, "ISRC "+isrc)
	}
	return strings.Join(parts, " · ")
}

// planM3U is makeM3U's dry run. makeM3U lists the audio files it finds in
// dir, and writes nothing when there are none.
func (d *Downloader) planM3U(dir string) {
	if !d.plan.tracksUnder(dir) {
		return
	}
	d.dryf("write     %s", filepath.Join(dir, filepath.Base(dir)+".m3u"))
}

// finishDryRun prints the totals of a dry run and forgets the plan, so the
// next run of the same Downloader (the `fun` REPL) starts clean. It does
// nothing outside a dry run.
func (d *Downloader) finishDryRun() {
	if !d.Opts.DryRun {
		return
	}
	p := &d.plan
	p.mu.Lock()
	download, have, unavailable, clashes, extras, dirs := p.download, p.onDisk, p.unavailable, p.clashes, p.extras, p.newDirs
	p.dirs, p.files = nil, nil
	p.newDirs, p.extras, p.download, p.onDisk, p.clashes, p.unavailable = 0, 0, 0, 0, 0, 0
	p.mu.Unlock()

	d.dryf("\033[1msummary\033[0m   tracks: %d to download, %d already there, %d unavailable, %d name clashes", download, have, unavailable, clashes)
	d.dryf("          also: %d folders to create, %d other files to fetch", dirs, extras)
	if d.db != nil && download > 0 {
		d.dryf("          the downloaded track ids would be recorded in %s", d.db.path)
	}
	if download > 0 && d.Opts.Quality != 5 {
		if d.Opts.FLACPath != "" {
			d.dryf("          each FLAC would get its MD5 signature, computed with %s", d.Opts.FLACPath)
		} else {
			d.dryf("          the FLAC files would keep an empty MD5 signature (--flac-md5 never, or no flac on PATH)")
		}
	}
	d.dryf("          nothing was downloaded or written")
}
