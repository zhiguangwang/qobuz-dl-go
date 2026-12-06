package downloader

import (
	"bufio"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"strings"
	"sync"
)

// downloadDB records what was downloaded, in a plain-text file of one entry
// per line. It complements the on-disk existence check: a track is skipped
// only when it is recorded here AND its file is still present (see
// Downloader.alreadyHave and Downloader.knownTrack). Deleting the album from
// disk therefore causes it to be re-downloaded on the next run.
//
// A line is one of:
//
//	<track id>                                    a track, as every line was
//	<track id> TAB <layout> TAB <path>            a track and where it went
//	album=<album id> TAB <layout> TAB <format> TAB <bit depth> TAB <rate>
//
// The path and the album's format are what a later run needs to find a track
// with nothing asked of Qobuz: both come from a track/getFileUrl answer. The
// layout names what they hold for: the settings of the run (layoutKey) and,
// for a loose track, the directory it was downloaded into (looseLayout).
// Lines are only appended, and the last one about a track or an album is the
// one that counts.
type downloadDB struct {
	mu     sync.Mutex
	path   string
	ids    map[string]trackEntry
	albums map[string]albumEntry
}

// trackEntry is where a downloaded track went, and under which layout. Both
// are empty for a track recorded by its id alone.
type trackEntry struct {
	layout, path string
}

// albumEntry is the format an album was delivered in under a layout: what
// names its folder. bitDepth and samplingRate are empty for MP3.
type albumEntry struct {
	layout, format, bitDepth, samplingRate string
}

const albumPrefix = "album="

// openDB loads (or creates) the downloads database at the given path.
func openDB(path string) (*downloadDB, error) {
	db := &downloadDB{
		path:   path,
		ids:    make(map[string]trackEntry),
		albums: make(map[string]albumEntry),
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return db, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		db.load(sc.Text())
	}
	return db, sc.Err()
}

// load reads one line. A line it cannot make sense of is left out: at worst
// its track is asked for again.
func (db *downloadDB) load(line string) {
	fields := strings.Split(strings.TrimRight(line, "\r"), "\t")
	id := strings.TrimSpace(fields[0])
	switch {
	case id == "":
	case strings.HasPrefix(id, albumPrefix):
		if len(fields) == 5 {
			db.albums[strings.TrimPrefix(id, albumPrefix)] = albumEntry{fields[1], fields[2], fields[3], fields[4]}
		}
	case len(fields) == 3:
		db.ids[id] = trackEntry{fields[1], fields[2]}
	default:
		// The id alone. It does not undo a place recorded earlier.
		if _, ok := db.ids[id]; !ok {
			db.ids[id] = trackEntry{}
		}
	}
}

// has reports whether the track ID was previously recorded.
func (db *downloadDB) has(id string) bool {
	db.mu.Lock()
	defer db.mu.Unlock()
	_, ok := db.ids[id]
	return ok
}

// location returns where the track was recorded to be, and under which
// layout; both empty when it is not recorded or only by its id.
func (db *downloadDB) location(id string) (layout, path string) {
	db.mu.Lock()
	defer db.mu.Unlock()
	e := db.ids[id]
	return e.layout, e.path
}

// album returns the format recorded for an album.
func (db *downloadDB) album(id string) (albumEntry, bool) {
	db.mu.Lock()
	defer db.mu.Unlock()
	e, ok := db.albums[id]
	return e, ok
}

// add records a track and where it went, in memory and on disk. With an
// empty path it records the id alone, and leaves a place already known.
func (db *downloadDB) add(id, layout, path string) error {
	entry := trackEntry{layout, path}
	// A tab or a line break in the path would not read back as one field.
	if path == "" || strings.ContainsAny(layout+path, "\t\r\n") {
		entry = trackEntry{}
	}
	db.mu.Lock()
	old, exists := db.ids[id]
	if exists && (old == entry || entry.path == "") {
		db.mu.Unlock()
		return nil
	}
	db.ids[id] = entry
	db.mu.Unlock()

	line := id
	if entry.path != "" {
		line = id + "\t" + entry.layout + "\t" + entry.path
	}
	if err := db.appendLine(line); err != nil {
		// Roll back so the track is recorded again on the next run.
		db.mu.Lock()
		if exists {
			db.ids[id] = old
		} else {
			delete(db.ids, id)
		}
		db.mu.Unlock()
		return err
	}
	return nil
}

// rememberAlbum records the format an album was delivered in.
func (db *downloadDB) rememberAlbum(id string, e albumEntry) error {
	if strings.ContainsAny(id+e.layout+e.format+e.bitDepth+e.samplingRate, "\t\r\n") {
		return nil
	}
	db.mu.Lock()
	old, exists := db.albums[id]
	if exists && old == e {
		db.mu.Unlock()
		return nil
	}
	db.albums[id] = e
	db.mu.Unlock()

	err := db.appendLine(strings.Join([]string{albumPrefix + id, e.layout, e.format, e.bitDepth, e.samplingRate}, "\t"))
	if err != nil {
		db.mu.Lock()
		if exists {
			db.albums[id] = old
		} else {
			delete(db.albums, id)
		}
		db.mu.Unlock()
	}
	return err
}

// appendLine writes one line at the end of the file. The lock is not held:
// concurrent downloads are not serialised while waiting for the filesystem,
// and O_APPEND keeps each line whole.
func (db *downloadDB) appendLine(line string) error {
	f, err := os.OpenFile(db.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("open downloads DB: %w", err)
	}
	defer f.Close()
	if _, err := f.WriteString(line + "\n"); err != nil {
		return fmt.Errorf("write downloads DB: %w", err)
	}
	return nil
}

// layoutKey names the settings that decide where a track goes inside the
// download directory. What the DB recorded under another key — another
// quality, another folder or track format — says nothing about this run: the
// track would go elsewhere, and is asked for as before.
func layoutKey(opts Options) string {
	h := fnv.New64a()
	fmt.Fprintf(h, "%d\x00%s\x00%s", opts.Quality, opts.FolderFormat, opts.TrackFormat)
	return fmt.Sprintf("%016x", h.Sum64())
}
