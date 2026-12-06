// Package downloader orchestrates metadata lookup, file downloads, and tagging.
// Translated from downloader.py + core.py + utils.py.
package downloader

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/vbauerster/mpb/v8"
	"github.com/vbauerster/mpb/v8/cwriter"
	"github.com/vbauerster/mpb/v8/decor"

	"github.com/zhiguangwang/qobuz-dl-go/v2/internal/api"
	"github.com/zhiguangwang/qobuz-dl-go/v2/internal/ui"
)

const (
	qlDowngrade = "FormatRestrictedByFormatAvailability"
	coverFile   = "cover.jpg"
	bookletFile = "booklet.pdf"
	descFile    = "description.txt"
	albumFile   = "album.json"
)

// Qualities maps a Qobuz format id to its human label. Exported so the CLI
// prints the same names the downloader uses.
var Qualities = map[int]string{
	5:  "5 - MP3",
	6:  "6 - 16 bit, 44.1kHz",
	7:  "7 - 24 bit, <96kHz",
	27: "27 - 24 bit, >96kHz",
}

// Options configures the downloader.
type Options struct {
	Directory       string
	Quality         int
	EmbedArt        bool
	IgnoreSingles   bool
	NoM3U           bool
	QualityFallback bool
	OGCover         bool
	NoCover         bool
	FolderFormat    string
	TrackFormat     string
	SmartDiscog     bool
	NoDB            bool
	DBPath          string
	Workers         int // concurrent track downloads per album (0 = default 3)
	// Delay is the pause between one track and the next, give or take half
	// of it. Set, the tracks also go one at a time whatever Workers says.
	// Zero is no pause. See pacer.
	Delay time.Duration
	// Budget, when set, is asked before the first link of each track is
	// requested. It returns an error — a *ledger.BudgetError — when the
	// day's track requests are spent, and the run stops there. See
	// checkBudget.
	Budget func() error
	// DryRun looks everything up and prints what would be written, without
	// downloading audio or extras and without touching the disk. See dryrun.go.
	DryRun bool
	// MetaOnly saves each album's album.json and nothing else: no audio, no
	// cover, no description. See saveAlbumJSON.
	MetaOnly bool
	// NoFolder, with MetaOnly, writes album.json straight into Directory: no
	// album folder is named or made. That is for a folder that already holds
	// the album under whatever name it has, so the run takes a single album.
	NoFolder bool
	// Version is the program's version, written to the vendor string of every
	// FLAC tagged. See vendorString.
	Version string
	// FLACPath is the flac program that computes the MD5 signature of every
	// FLAC downloaded, from FindFLAC. Empty, the signature stays as Qobuz
	// sent it: all zeros. See signFLAC.
	FLACPath string
}

// ProgressBar is the per-track progress sink. *mpb.Bar satisfies it natively;
// ui.TrackHandle implements it explicitly, which is what lets the same
// download code drive either the mpb bars or the bubbletea TUI.
type ProgressBar interface {
	SetTotal(total int64, triggerComplete bool)
	IncrBy(n int)
	SetCurrent(n int64)
	ProxyReader(r io.Reader) io.ReadCloser
	Abort(drop bool)
}

// Downloader handles URL processing and downloads.
// It does not store a context; callers pass ctx to each method.
type Downloader struct {
	Client     *api.Client
	Opts       Options
	db         *downloadDB
	layout     string // the settings a recorded path holds for, see layoutKey
	httpClient *http.Client
	retryDelay time.Duration // base of the retry backoff; tests shrink it

	// bars holds the mpb container while it is rendering. See termOut.
	bars atomic.Value

	// tui is the bubbletea program when the TUI is driving the display.
	// Non-nil means bubbletea owns the screen and mpb is never created.
	tui *tea.Program

	plan dryPlan // what a dry run has announced so far

	genres genreCache // genre names looked up so far, see resolveGenres
	art    artCache   // the last cover fetched to embed, see fetchEmbedArt
	pace   *pacer     // the pause between tracks, nil without Options.Delay
	frames frameSync  // keeps the mpb bars from flashing
}

// SetUI routes progress to the bubbletea program p instead of mpb. It must be
// called before any download method. Passing nil restores the mpb bars.
func (d *Downloader) SetUI(p *tea.Program) { d.tui = p }

// termOut returns the writer for terminal messages. While a progress
// container is live mpb owns the cursor — it repositions and repaints every
// refresh — so writing straight to stdout garbles the bars, and worker
// goroutines make it worse by writing at once. Under the TUI nothing may reach
// stdout at all; under mpb, mpb.Progress serialises writes against its own
// render loop, so route through it whenever a container is active.
//
// Only when stdout is a terminal, though. Otherwise mpb never renders, and a
// write to it sits in a buffer that only a render flushes: with the output
// sent to a file, every "Track … failed" was lost. With nothing drawn there
// is nothing to garble, so stdout is safe. cwriter.IsTerminal is mpb's own
// test, so both sides agree on which case this is.
func (d *Downloader) termOut() io.Writer {
	if d.tui != nil {
		return io.Discard
	}
	if p, ok := d.bars.Load().(*mpb.Progress); ok && p != nil && cwriter.IsTerminal(int(os.Stdout.Fd())) {
		return p
	}
	return os.Stdout
}

// withBars marks p as the active container and returns the cleanup to defer.
func (d *Downloader) withBars(p *mpb.Progress) func() {
	d.bars.Store(p)
	return func() {
		d.bars.Store((*mpb.Progress)(nil))
		d.frames.wait()
	}
}

// newProgress builds the mpb container for one download run, or nil when the
// TUI is active — bubbletea and mpb both drive the cursor, so only one of them
// may ever be rendering.
func (d *Downloader) newProgress(ctx context.Context) *mpb.Progress {
	// A dry run draws no bars, and its plan should reach stdout as it is made.
	if d.tui != nil || d.Opts.DryRun {
		return nil
	}
	return mpb.NewWithContext(ctx, mpb.WithRefreshRate(150*time.Millisecond))
}

// newBar creates the progress sink for a single track: an mpb bar on p, or a
// handle registered with the TUI model. p is nil in the latter case.
// priority orders mpb bars; the TUI orders by registration.
func (d *Downloader) newBar(p *mpb.Progress, priority, trackNum int, title, trackID string) ProgressBar {
	if d.tui != nil {
		h := ui.NewTrackHandle(trackID, d.tui)
		d.tui.Send(ui.MsgRegisterTrack{
			ID:      trackID,
			Num:     trackNum,
			Name:    title,
			Counter: h.Counter(),
		})
		return h
	}
	waiting := func() bool { return d.pace.remaining(trackID) > 0 }
	// Add, not New: New panics once the container is done, and it is done as
	// soon as ctx is cancelled. A Ctrl+C while the cover was downloading —
	// which is not an error here — crashed the program on the first bar.
	bar, err := p.Add(0,
		mpb.BarStyle().Lbound("╢").Filler("█").Tip("█").Padding("░").Rbound("╟").Build(),
		mpb.BarPriority(priority),
		// frames.mark first: it is how a frame is known to have started.
		mpb.PrependDecorators(d.frames.mark(p), decor.Name(barLabel(trackNum, title))),
		// With a delay set, the bar of the track whose turn is next counts
		// the wait down where its figures will be: all zeros until then.
		mpb.AppendDecorators(
			decor.Any(func(decor.Statistics) string {
				left := d.pace.remaining(trackID)
				if left <= 0 {
					return ""
				}
				return fmt.Sprintf(" \033[90mwaiting %ds\033[0m", countdown(left))
			}),
			hiddenWhile{decor.Counters(decor.SizeB1024(0), " % .1f / % .1f "), waiting},
			hiddenWhile{decor.EwmaSpeed(decor.SizeB1024(0), "% .1f", 30), waiting},
			decor.OnComplete(decor.Name(""), " \033[32m✓\033[0m"),
		),
	)
	if err != nil {
		return nopBar{}
	}
	return bar
}

// hiddenWhile is a decorator that takes no room in the row while hide says
// so. mpb's own OnPredicate asks its predicate once, when the bar is built.
type hiddenWhile struct {
	decor.Decorator
	hide func() bool
}

func (h hiddenWhile) Decor(s decor.Statistics) (string, int) {
	if h.hide() {
		return "", 0
	}
	return h.Decorator.Decor(s)
}

// Unwrap lets mpb reach the decorator inside: the speed one is fed through it.
func (h hiddenWhile) Unwrap() decor.Decorator { return h.Decorator }

// nopBar is the bar of a track when the container no longer takes any: the
// run is stopping, and nothing is drawn any more.
type nopBar struct{}

func (nopBar) SetTotal(int64, bool)                  {}
func (nopBar) IncrBy(int)                            {}
func (nopBar) SetCurrent(int64)                      {}
func (nopBar) ProxyReader(r io.Reader) io.ReadCloser { return io.NopCloser(r) }
func (nopBar) Abort(bool)                            {}

// announceAlbum shows the album header — a stdout line, or the TUI header.
func (d *Downloader) announceAlbum(title, artist, format string, tracks int) {
	if d.tui != nil {
		d.tui.Send(ui.MsgAlbum{Title: title, Artist: artist, Format: format, Tracks: tracks})
		return
	}
	fmt.Fprintf(d.termOut(), "\n\033[1m♫  %s\033[0m  ·  \033[33m%s\033[0m  ·  %d tracks\n\n", title, format, tracks)
}

// New creates a Downloader. Returns an error if the download directory cannot
// be created or the downloads DB cannot be opened. OAuth callers may pass an
// empty Directory.
func New(client *api.Client, opts Options) (*Downloader, error) {
	if opts.FolderFormat == "" {
		opts.FolderFormat = "{artist} - {album} ({year}) [{bit_depth}B-{sampling_rate}kHz]"
	}
	if opts.TrackFormat == "" {
		opts.TrackFormat = "{tracknumber}. {tracktitle}"
	}
	if opts.Workers <= 0 {
		opts.Workers = 3
	}
	// A pause between tracks means nothing if three of them overlap.
	if opts.Delay > 0 {
		opts.Workers = 1
	}
	if err := validateFormats(opts.FolderFormat, opts.TrackFormat); err != nil {
		return nil, err
	}
	if opts.Directory != "" && !opts.DryRun {
		if err := os.MkdirAll(opts.Directory, 0755); err != nil {
			return nil, fmt.Errorf("create download directory %q: %w", opts.Directory, err)
		}
	}

	dl := &Downloader{
		Client:     client,
		Opts:       opts,
		httpClient: newDownloadClient(opts.Workers),
		retryDelay: time.Second,
		pace:       newPacer(opts.Delay),
	}
	dl.layout = layoutKey(opts)
	dl.frames.out = os.Stdout
	if dl.pace != nil {
		// The bars ask the pacer; the TUI has to be told.
		dl.pace.onWait = func(until time.Time) {
			if dl.tui != nil {
				dl.tui.Send(ui.MsgWaiting{Until: until})
			}
		}
	}
	if !opts.NoDB && opts.DBPath != "" {
		db, err := openDB(opts.DBPath)
		if err != nil {
			return nil, fmt.Errorf("open downloads DB %q: %w (use --no-db to bypass)", opts.DBPath, err)
		}
		dl.db = db
	}
	return dl, nil
}

// HandleURL dispatches a Qobuz URL to the appropriate download flow.
func (d *Downloader) HandleURL(ctx context.Context, rawURL string) error {
	urlType, itemID, err := parseQobuzURL(rawURL)
	if err != nil {
		return fmt.Errorf("invalid URL %q: %w", rawURL, err)
	}

	// album.json is the album/get response: only an album has one. A track
	// or a playlist is not turned into its albums, it is refused.
	if d.Opts.MetaOnly && (urlType == "track" || urlType == "playlist") {
		return fmt.Errorf("%s has no %s: give an album, artist or label URL (%s)", urlType, albumFile, rawURL)
	}

	// Without a folder each, the albums of an artist or a label would all be
	// written to the same file.
	if d.Opts.MetaOnly && d.Opts.NoFolder && urlType != "album" {
		return fmt.Errorf("--no-folder writes one %s into the directory: give a single album URL (%s)", albumFile, rawURL)
	}

	switch urlType {
	case "album":
		return d.downloadAlbum(ctx, itemID, d.Opts.Directory)
	case "track":
		return d.downloadTrackByID(ctx, itemID, d.Opts.Directory)
	case "artist":
		pages, err := fetchPages(ctx, d.Client.GetArtistMeta, itemID, "albums")
		if err != nil {
			return err
		}
		return d.downloadAlbumCollection(ctx, pages, "albums", "discography", d.Opts.SmartDiscog)
	case "playlist":
		pages, err := fetchPages(ctx, d.Client.GetPlaylistMeta, itemID, "tracks")
		if err != nil {
			return err
		}
		return d.downloadPlaylist(ctx, pages)
	case "label":
		pages, err := fetchPages(ctx, d.Client.GetLabelMeta, itemID, "albums")
		if err != nil {
			return err
		}
		return d.downloadAlbumCollection(ctx, pages, "albums", "label", false)
	default:
		return fmt.Errorf("unsupported URL type: %s", urlType)
	}
}

// DownloadURLs fetches every URL, carrying on past failures, and prints them as
// it goes. They also come back joined, because the TUI discards what is printed.
// The user stopping the run is not a failure.
func (d *Downloader) DownloadURLs(ctx context.Context, urls []string) error {
	err := d.downloadURLs(ctx, urls)
	d.finishDryRun()
	return err
}

// downloadURLs is DownloadURLs for one list; a list file nests another.
func (d *Downloader) downloadURLs(ctx context.Context, urls []string) error {
	var errs []error
	for _, u := range urls {
		if isLocalFile(u) {
			err := d.downloadFromFile(ctx, u)
			errs = append(errs, err)
			if stopsRun(err) {
				break
			}
			continue
		}
		if err := d.HandleURL(ctx, u); err != nil && !errors.Is(err, context.Canceled) {
			// A spent budget is a stop, not a failure of this URL.
			if isOverBudget(err) {
				fmt.Fprintf(d.termOut(), "\033[33mStopped: %v\033[0m\n", err)
			} else {
				fmt.Fprintf(d.termOut(), "\033[31mError: %v\033[0m\n", err)
			}
			errs = append(errs, err)
			if stopsRun(err) {
				break // the URLs left would get the same answer
			}
		}
	}
	// No sweep for leftover .tmp files: downloadAndTag removes or renames its
	// own, and Directory may be "." or "~" — a recursive delete there takes
	// other programs' temp files with it.
	return errors.Join(errs...)
}

func (d *Downloader) downloadFromFile(ctx context.Context, path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		err = fmt.Errorf("cannot read file %s: %w", path, err)
		fmt.Fprintf(d.termOut(), "\033[31m%v\033[0m\n", err)
		return err
	}
	var urls []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			urls = append(urls, line)
		}
	}
	fmt.Fprintf(d.termOut(), "\033[33mDownloading %d URLs from %s\033[0m\n", len(urls), path)
	return d.downloadURLs(ctx, urls)
}

// reQobuzURL matches Qobuz URLs in multiple formats:
//
//	https://www.qobuz.com/us-en/{type}/{name}/{id}
//	https://open.qobuz.com/{type}/{id}
//	https://play.qobuz.com/{type}/{id}
var reQobuzURL = regexp.MustCompile(
	`(?:https?://(?:www|open|play)\.qobuz\.com)?(?:/[a-z]{2}-[a-z]{2})?` +
		`/(album|artist|track|playlist|label)(?:/[-\w]+)?/(\w+)`,
)

func parseQobuzURL(rawURL string) (string, string, error) {
	// If URL has a scheme, require qobuz.com domain
	if strings.Contains(rawURL, "://") && !strings.Contains(rawURL, "qobuz.com") {
		return "", "", fmt.Errorf("not a recognised Qobuz URL")
	}
	m := reQobuzURL.FindStringSubmatch(rawURL)
	if m == nil {
		return "", "", fmt.Errorf("not a recognised Qobuz URL")
	}
	return m[1], m[2], nil
}
