package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"syscall"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/zhiguangwang/qobuz-dl-go/v2/internal/api"
	"github.com/zhiguangwang/qobuz-dl-go/v2/internal/config"
	"github.com/zhiguangwang/qobuz-dl-go/v2/internal/downloader"
	"github.com/zhiguangwang/qobuz-dl-go/v2/internal/httplog"
	"github.com/zhiguangwang/qobuz-dl-go/v2/internal/ledger"
	"github.com/zhiguangwang/qobuz-dl-go/v2/internal/ui"
)

// version is set at build time via -ldflags "-X main.version=v1.x.x" (the
// release workflow and the Makefile do). A plain `go build` leaves it empty:
// a literal here went stale, and builds from source reported v1.5.0 long
// after v1.6.1 was out.
var version = ""

// resolveVersion picks what --version prints: the -ldflags value, else the
// version the go command stamped from git (a tag, or a pseudo-version with
// +dirty), else "dev" — a build from a ZIP has no .git to read.
func resolveVersion(injected, stamped string) string {
	if injected != "" {
		return injected
	}
	if stamped != "" && stamped != "(devel)" {
		return stamped
	}
	return "dev"
}

func buildVersion() string {
	var stamped string
	if bi, ok := debug.ReadBuildInfo(); ok {
		stamped = bi.Main.Version
	}
	return resolveVersion(version, stamped)
}

// defaultFailedCSV is where the csv command reports what it could not download.
const defaultFailedCSV = "failed_downloads.csv"

const usage = `Usage: qobuz-dl [options] <command> [args] [options]

Options may be written before the command, after it, or after its arguments.

Commands:
  dl  <URL...>       Download by URL (album/track/artist/label/playlist)
  meta <URL...>      Save only album.json, the album's metadata as Qobuz sends it,
                     into each album's folder (album/artist/label)
                     With --no-folder: straight into -d, for one album URL
  lucky <query>      Download first N search results
  csv <file.csv>     Batch download from a TuneMyMusic CSV export
  oauth [code|url]   Login via OAuth (recommended)
  fun                Interactive search and download mode (line based)
  tui                Full-screen interface: menu, search, queue, downloads
  lyrics [path]      Fetch .lrc files from LRCLIB for a music library
                     (skips songs that already have one; path defaults to
                     download_dir, and must already exist)
  usage              Show how many tracks were asked of Qobuz in the last hour,
                     day, week and month (needs no login)

Options:
  -r, --reset        Reconfigure credentials (prompts for user_id + token)
  -s, --show-config  Show config file path and contents
  -p, --purge        Delete the downloads database
  -v, --version      Print version and exit
  -d <dir>           Download directory
  -q <quality>       Quality: 5=MP3, 6=LOSSLESS, 7=24B<96k, 27=24B>96k
  --embed-art        Embed cover art in files (600 px)
  --albums-only      Skip singles/EPs
  --no-m3u           Skip M3U playlist creation
  --no-fallback      Disable quality fallback
  --og-cover         Save cover.jpg at its original size
  --no-cover         Skip cover art download
  --no-db            Bypass downloads database
  --workers N        Concurrent track downloads per album (overrides 'workers' in config.ini; default 3)
  --delay N          Wait about N seconds between one track and the next (each wait is
                     drawn between half of N and one and a half times N), and download
                     one track at a time whatever --workers says. Overrides 'delay' in
                     config.ini; 0 is no wait, the default
  --daily-budget N   Stop the run once N tracks were asked of Qobuz in the last 24 hours
                     (see the usage command), with exit status 3; run it again later to
                     go on. Overrides 'daily_budget' in config.ini; 0 is no limit, the default
  --tui              Full-screen download UI (dl/lucky/csv)
  --no-folder        meta: write album.json into -d itself, an existing folder, instead
                     of a folder named after the album (one album URL)
  --flac-md5 <mode>  Fill in the MD5 signature of FLAC files, which Qobuz leaves empty, using
                     the flac program: auto (default: when flac is on PATH), always (refuse
                     to run without flac) or never. Overrides 'flac_md5' in config.ini
  --dry-run          Download nothing: print the folders, files and tags a run would write
  --debug <file>     Log every HTTP request and JSON response to <file> (secrets redacted)
  --folder-format    Folder naming format string
  --track-format     Track naming format string
  --smart-discog     Smart discography filter
  --lucky-type       Type for lucky command (album|track|artist|playlist)
  --lucky-n          Number of results for lucky command
  --failed <file>    Output CSV for failed/not-found tracks (csv command, default: failed_downloads.csv)
`

func main() {
	fs := flag.NewFlagSet("qobuz-dl", flag.ExitOnError)
	fs.Usage = func() { fmt.Print(usage) }

	// Short and long spellings bind to the same variable, so there is nothing
	// to OR together at the use site.
	var reset, showCfg, purge, showVer bool
	fs.BoolVar(&reset, "r", false, "")
	fs.BoolVar(&reset, "reset", false, "")
	fs.BoolVar(&showCfg, "s", false, "")
	fs.BoolVar(&showCfg, "show-config", false, "")
	fs.BoolVar(&purge, "p", false, "")
	fs.BoolVar(&purge, "purge", false, "")
	fs.BoolVar(&showVer, "v", false, "")
	fs.BoolVar(&showVer, "version", false, "")

	flags := registerDownloadFlags(fs)
	luckyType := fs.String("lucky-type", "album", "")
	luckyN := fs.Int("lucky-n", 1, "")
	failed := fs.String("failed", defaultFailedCSV, "")
	debugLog := fs.String("debug", "", "")

	args := parseArgs(fs, os.Args[1:])

	if showVer {
		fmt.Println("qobuz-dl-go", buildVersion())
		return
	}

	// Before anything that talks to the network, --reset included.
	if *debugLog != "" {
		enableDebugLog(*debugLog)
	}

	// Context cancelled on Ctrl+C / SIGTERM — propagated into all HTTP calls.
	// Created early so even --reset (which calls bundle.Fetch) is cancellable.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go exitOnSecondInterrupt(ctx, stop)

	// Config actions need no credentials and never fall through to a command.
	switch {
	case reset:
		runReset(ctx)
		return
	case showCfg:
		showConfig()
		return
	case purge:
		purgeDB()
		return
	}

	// Both TUI screens (the `tui` shell and the --tui progress view) read the
	// language here rather than each wiring it themselves. It must be set
	// before any bubbletea program starts — ui.SetLang is not safe once a
	// render loop is running. No config yet, or an unknown code, means English.
	if cfg, err := config.Load(); err == nil {
		ui.SetLang(cfg.Lang)
	}

	if len(args) == 0 {
		fmt.Print(usage)
		os.Exit(0)
	}
	cmdArgs := args[1:]
	if flags.NoFolder && args[0] != "meta" {
		fatalf("--no-folder only applies to the meta command")
	}

	switch args[0] {
	case "fun":
		dl := mustDownloader(ctx, flags)
		dl.Interactive(ctx)
		endRun(dl, nil)
	case "tui":
		runTUI(ctx, flags)
	case "dl":
		runDL(ctx, cmdArgs, flags)
	case "meta":
		runMeta(ctx, cmdArgs, flags)
	case "lucky":
		runLucky(ctx, cmdArgs, flags, *luckyType, *luckyN)
	case "csv":
		runCSV(ctx, cmdArgs, flags, *failed)
	case "oauth":
		runOAuth(ctx, cmdArgs)
	case "lyrics":
		runLyrics(ctx, cmdArgs, flags.Dir)
	case "usage":
		runUsage()
	default:
		fmt.Fprintf(os.Stderr, "Unknown command: %s\n", args[0])
		fmt.Print(usage)
		os.Exit(1)
	}
}

// parseArgs parses options wherever they appear — before the command, between
// the command and its arguments, or after them — and returns the positional
// arguments in the order given.
//
// The stdlib flag package stops at the first non-flag argument, which is why
// options written after the command used to be **silently ignored**: they
// stayed in fs.Args() and were read as URLs. So peel one positional at a time
// and parse whatever is left.
//
// A literal "--" keeps its POSIX meaning: everything after it is positional and
// is never parsed, however it is spelled.
func parseArgs(fs *flag.FlagSet, argv []string) []string {
	var trailing []string
	if i := slices.Index(argv, "--"); i >= 0 {
		trailing = argv[i+1:]
		argv = argv[:i]
	}

	var positional []string
	for {
		fs.Parse(argv)
		rest := fs.Args()
		if len(rest) == 0 {
			return append(positional, trailing...)
		}
		positional = append(positional, rest[0])
		argv = rest[1:]
	}
}

// exitOnSecondInterrupt restores default signal handling once ctx is
// cancelled, so a second Ctrl+C kills the process even if a goroutine
// ignores ctx.
func exitOnSecondInterrupt(ctx context.Context, stop context.CancelFunc) {
	<-ctx.Done()
	stop()
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt)
	<-ch
	os.Exit(1)
}

func runReset(ctx context.Context) {
	if err := config.Reset(ctx); err != nil {
		fatalf("Error: %v", err)
	}
}

func showConfig() {
	cfgFile := config.ConfigDir() + "/config.ini"
	fmt.Printf("Configuration: %s\n---\n", cfgFile)
	data, _ := os.ReadFile(cfgFile)
	fmt.Println(string(data))
}

func purgeDB() {
	os.Remove(config.ConfigDir() + "/qobuz_dl.db")
	fmt.Println("\033[32mThe database was deleted.\033[0m")
}

// commands are the subcommand names main dispatches on.
var commands = []string{"dl", "meta", "lucky", "csv", "oauth", "fun", "tui", "lyrics", "usage"}

// enableDebugLog starts the HTTP debug log at path, replacing what was there.
// It is written as the requests happen, so it is complete even when the
// program exits through fatalf. The file is private: it is scrubbed of
// tokens, but still holds the account's details and short-lived file links.
func enableDebugLog(path string) {
	// --debug takes a value, so "--debug dl <URL>" names the log "dl" and
	// leaves the URL as the command.
	if slices.Contains(commands, path) {
		fatalf("--debug needs a file name: --debug <file> %s ...", path)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		fatalf("--debug: %v", err)
	}
	fmt.Fprintf(f, "qobuz-dl-go %s HTTP debug log. Tokens, keys and signatures are replaced with REDACTED.\n\n", buildVersion())
	httplog.Enable(f)
	fmt.Fprintf(os.Stderr, "\033[33mLogging HTTP traffic to %s\033[0m\n", path)
}

// requireArgs exits with "<cmd>: <hint>" when a command got no arguments.
func requireArgs(args []string, cmd, hint string) {
	if len(args) == 0 {
		fmt.Fprintf(os.Stderr, "%s: %s\n", cmd, hint)
		os.Exit(1)
	}
}

// mustDownloader builds the downloader shared by dl/lucky/csv/fun, or exits.
func mustDownloader(ctx context.Context, f *cliFlags) *downloader.Downloader {
	dl, err := initDownloader(ctx, f)
	var blocked *api.BlockedError
	if errors.As(err, &blocked) {
		fatalBlocked()
	}
	exitIfOverBudget(err)
	if err != nil {
		fatalf("%v", err)
	}
	return dl
}

// exitIfBlocked ends the program with the blocked-account notice if Qobuz
// answered USER_BLOCKED at any point of the run. It is asked of the client
// rather than read off an error: dl and lucky print their failures and
// return, csv counts them, and a line among those was not going to be read.
func exitIfBlocked(c *api.Client) {
	if c.Blocked() {
		fatalBlocked()
	}
}

// endRun is what every command that downloads does once its downloads are
// over, and the bars or the screen with them: it says what could not be
// said in between, and ends the program if the run was stopped.
//
// err is what the run returned: a spent daily budget is read off it, since
// nothing else remembers one.
func endRun(dl *downloader.Downloader, err error) {
	warnLedger()
	exitIfBlocked(dl.Client)
	exitIfOverBudget(err)
}

// exitBudget is the exit status of a run the daily budget stopped: not 1,
// so that a script can tell "come back later" from a failure (asked for by
// the user, 2026-12-06).
const exitBudget = 3

// exitIfOverBudget ends the program with the budget notice and exitBudget
// if err holds a spent daily budget. Like the blocked-account notice it is
// the last thing on the terminal.
func exitIfOverBudget(err error) {
	var spent *ledger.BudgetError
	if !errors.As(err, &spent) {
		return
	}
	fmt.Fprintf(os.Stderr, "\n\033[1;33m■  DAILY BUDGET REACHED\033[0m\n"+
		"\033[33m   %d of %d track requests were made in the last 24 hours, and the run stopped there.\n"+
		"   The next one frees up at %s.\n"+
		"   Run the same command again then: what is already downloaded is not asked for again.\n"+
		"   The limit is 'daily_budget' in config.ini, or --daily-budget; 'qobuz-dl usage' shows the count.\033[0m\n",
		spent.Used, spent.Limit, spent.Free.Local().Format("15:04 on 2 Jan"))
	os.Exit(exitBudget)
}

// usageLedger is the ledger of this run's track requests, opened by
// initDownloader. Nil until then, and for the commands that ask for none.
var usageLedger *ledger.Ledger

// ledgerPath is where the ledger is kept: next to the config and the DB.
func ledgerPath() string { return filepath.Join(config.ConfigDir(), ledger.FileName) }

// warnLedger says, once the run is over, that its requests could not be
// written down: the next run will count fewer than were made.
func warnLedger() {
	if err := usageLedger.Err(); err != nil {
		fmt.Fprintf(os.Stderr, "\033[33mWarning: this run's track requests were not all recorded: %v\033[0m\n", err)
	}
}

// runUsage prints how many track/getFileUrl requests the ledger holds for
// the last hour, day, week and month, and where the daily budget stands. It
// only reads: no login, and no config is made if there is none.
func runUsage() {
	path := ledgerPath()
	entries, err := ledger.Read(path)
	if err != nil {
		fatalf("%v", err)
	}
	fmt.Printf("Track requests (track/getFileUrl) recorded in %s\n\n", path)
	ledger.Report(os.Stdout, entries, time.Now())

	// The budget of config.ini, if there is a config and it sets one.
	cfg, err := config.Load()
	if err != nil || cfg.DailyBudget <= 0 {
		fmt.Println("\nNo daily budget is set ('daily_budget' in config.ini).")
		return
	}
	l, err := ledger.Open(path)
	if err != nil {
		fatalf("%v", err)
	}
	fmt.Printf("\nDaily budget: %d of %d used in the last 24 hours.\n", l.Used(), cfg.DailyBudget)
	var spent *ledger.BudgetError
	if errors.As(l.Check(cfg.DailyBudget), &spent) {
		fmt.Printf("It is spent: the next request frees up at %s.\n", spent.Free.Local().Format("15:04 on 2 Jan"))
	}
}

// fatalBlocked prints the blocked-account notice and exits 1. It is the last
// thing on the terminal, and it gives no advice about credentials: they are
// fine, and logging in again changes nothing.
func fatalBlocked() {
	fmt.Fprint(os.Stderr, "\n\033[1;31m✗  ACCOUNT BLOCKED\033[0m\n"+
		"\033[31m   Qobuz answered USER_BLOCKED: it has blocked this account, and the run stopped there.\n"+
		"   The web player and the apps are refused the same way.\n"+
		"   Nothing in qobuz-dl can lift it. The credentials are fine: logging in again will not help.\n"+
		"   Only Qobuz support can restore the account.\033[0m\n")
	os.Exit(1)
}

// runDisplay runs fn, wrapped in the bubbletea TUI when --tui is set, and
// returns fn's error once the screen is down.
func runDisplay(ctx context.Context, dl *downloader.Downloader, f *cliFlags, fn func(context.Context) error) error {
	if !f.TUI {
		return fn(ctx)
	}

	p := tea.NewProgram(ui.NewModel(), tea.WithAltScreen(), tea.WithContext(ctx))
	dl.SetUI(p)

	return runUnderScreen(ctx, func() error { _, err := p.Run(); return err }, p.Quit, fn)
}

// runUnderScreen runs fn while show holds the terminal, calls quit when fn
// ends, and returns fn's error once show has returned.
//
// The TUI runs in alt-screen raw mode, where Ctrl+C arrives as a key event
// instead of SIGINT — so the signal context in main() never fires and the
// download goroutine would keep running after the screen is gone, with nothing
// on the terminal and every message discarded. Cancelling a derived context as
// soon as show returns is what actually stops it, and that has to happen before
// waiting for fn: a deferred cancel only runs after the wait, too late.
//
// The error comes back rather than being printed inside fn for the same
// reason: bubbletea owns the terminal until show returns, so reporting it any
// earlier would land on the alt screen.
func runUnderScreen(ctx context.Context, show func() error, quit func(), fn func(context.Context) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	errc := make(chan error, 1)
	go func() {
		errc <- fn(ctx)
		quit()
	}()

	if err := show(); err != nil {
		fmt.Fprintf(os.Stderr, "TUI error: %v\n", err)
	}
	cancel()
	return <-errc
}

// runDownloads fetches urls. Failures do not change the exit status. Without
// --tui they are already printed; with it they were discarded, so they are
// reported once the screen is down.
func runDownloads(ctx context.Context, dl *downloader.Downloader, f *cliFlags, urls []string) {
	err := runDisplay(ctx, dl, f, func(ctx context.Context) error { return dl.DownloadURLs(ctx, urls) })
	endRun(dl, err)
	if err != nil && f.TUI {
		fmt.Fprintf(os.Stderr, "\033[31m%v\033[0m\n", err)
	}
}

func runDL(ctx context.Context, args []string, f *cliFlags) {
	requireArgs(args, "dl", "provide at least one URL")
	runDownloads(ctx, mustDownloader(ctx, f), f, args)
}

// runMeta saves album.json for every album the URLs name, and nothing else.
// The folder is the one a download would use, so the options that name it
// (-d, -q, --folder-format) mean what they mean for dl. With --no-folder it
// is -d itself: one album, written into the folder that already holds it.
func runMeta(ctx context.Context, args []string, f *cliFlags) {
	requireArgs(args, "meta", "provide at least one album, artist or label URL")
	// Refused here, before the config is loaded or anything is asked for: a
	// second album would be written over the first.
	if f.NoFolder && len(args) > 1 {
		fatalf("meta: --no-folder writes one album.json into the directory, so it takes a single album URL (got %d)", len(args))
	}
	f.MetaOnly = true
	runDownloads(ctx, mustDownloader(ctx, f), f, args)
}

func runLucky(ctx context.Context, args []string, f *cliFlags, itemType string, n int) {
	requireArgs(args, "lucky", "provide a search query")
	query := strings.Join(args, " ")
	if len(query) < 3 {
		fatalf("search query too short")
	}
	dl := mustDownloader(ctx, f)
	fmt.Printf("\033[33mSearching %ss for \"%s\" (top %d)...\033[0m\n", itemType, query, n)
	urls, err := downloader.SearchURLs(ctx, dl.Client, itemType, query, n)
	exitIfBlocked(dl.Client)
	if err != nil {
		fatalf("%v", err)
	}
	runDownloads(ctx, dl, f, urls)
}

func runCSV(ctx context.Context, args []string, f *cliFlags, failedCSV string) {
	requireArgs(args, "csv", "provide path to a TuneMyMusic CSV file")
	dl := mustDownloader(ctx, f)
	var failed int
	err := runDisplay(ctx, dl, f, func(ctx context.Context) error {
		var err error
		failed, err = dl.DownloadCSV(ctx, args[0], failedCSV)
		return err
	})
	endRun(dl, err)
	if err != nil {
		fatalf("csv: %v", err)
	}
	if f.TUI && failed > 0 { // the printed summary was discarded
		fmt.Fprintf(os.Stderr, "\033[31m%d tracks failed, listed in %s\033[0m\n", failed, failedCSV)
	}
}

func fatalf(format string, a ...interface{}) {
	fmt.Fprintf(os.Stderr, "\033[31m"+format+"\033[0m\n", a...)
	os.Exit(1)
}
