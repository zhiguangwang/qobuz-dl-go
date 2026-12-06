package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/zhiguangwang/qobuz-dl-go/v2/internal/api"
	"github.com/zhiguangwang/qobuz-dl-go/v2/internal/config"
	"github.com/zhiguangwang/qobuz-dl-go/v2/internal/downloader"
	"github.com/zhiguangwang/qobuz-dl-go/v2/internal/ledger"
)

// Wiring between the CLI surface and the downloader: flag registration,
// first-run config bootstrap, and the flag > config > default precedence
// that produces downloader.Options.

// defaultDownloadDir is used when neither -d nor download_dir sets a directory.
const defaultDownloadDir = "./qobuz-downloader"

func loadOrInitConfig(ctx context.Context, skipCredentials bool) (*config.Config, error) {
	cfgDir := config.ConfigDir()
	cfgFile := cfgDir + "/config.ini"
	if _, err := os.Stat(cfgFile); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(cfgDir, 0755); err != nil {
			return nil, err
		}
		fmt.Println("\033[33mFirst run: setting up config...\033[0m")
		if skipCredentials {
			if err := config.InitConfig(ctx); err != nil {
				return nil, err
			}
		} else {
			if err := config.Reset(ctx); err != nil {
				return nil, err
			}
		}
	}
	return config.Load()
}

// cliFlags groups the download-related flags shared by dl/lucky/csv/fun.
// Lucky/CSV-specific flags (lucky-type, lucky-n, failed) stay separate.
type cliFlags struct {
	Dir          string
	Quality      int
	EmbedArt     bool
	AlbumsOnly   bool
	NoM3U        bool
	NoFallback   bool
	OGCover      bool
	NoCover      bool
	NoDB         bool
	Workers      int
	Delay        int // seconds; -1 when the flag was not given
	DailyBudget  int // track requests per 24 hours; -1 when the flag was not given
	FolderFormat string
	TrackFormat  string
	SmartDiscog  bool
	TUI          bool
	DryRun       bool
	MetaOnly     bool // set by the meta command, not by a flag
	NoFolder     bool // meta only: album.json goes straight into -d
	Shell        bool // set by the tui command: the program lives on after a run
	FLACMD5      string
}

func registerDownloadFlags(fs *flag.FlagSet) *cliFlags {
	f := &cliFlags{}
	fs.StringVar(&f.Dir, "d", "", "download directory")
	fs.IntVar(&f.Quality, "q", 0, "quality")
	fs.BoolVar(&f.EmbedArt, "embed-art", false, "")
	fs.BoolVar(&f.AlbumsOnly, "albums-only", false, "")
	fs.BoolVar(&f.NoM3U, "no-m3u", false, "")
	fs.BoolVar(&f.NoFallback, "no-fallback", false, "")
	fs.BoolVar(&f.OGCover, "og-cover", false, "")
	fs.BoolVar(&f.NoCover, "no-cover", false, "")
	fs.BoolVar(&f.NoDB, "no-db", false, "")
	fs.IntVar(&f.Workers, "workers", 0, "")
	fs.IntVar(&f.Delay, "delay", -1, "")
	fs.IntVar(&f.DailyBudget, "daily-budget", -1, "")
	fs.StringVar(&f.FolderFormat, "folder-format", "", "")
	fs.StringVar(&f.TrackFormat, "track-format", "", "")
	fs.BoolVar(&f.SmartDiscog, "smart-discog", false, "")
	fs.BoolVar(&f.TUI, "tui", false, "")
	fs.BoolVar(&f.DryRun, "dry-run", false, "")
	fs.BoolVar(&f.DryRun, "dryrun", false, "")
	fs.BoolVar(&f.NoFolder, "no-folder", false, "")
	fs.StringVar(&f.FLACMD5, "flac-md5", "", "")
	return f
}

func initDownloader(ctx context.Context, f *cliFlags) (*downloader.Downloader, error) {
	// The plan is printed line by line, and the TUI discards what is printed.
	if f.DryRun && f.TUI {
		return nil, errors.New("--dry-run prints its plan to the terminal and cannot be combined with --tui")
	}
	cfg, err := loadOrInitConfig(ctx, false)
	if err != nil {
		return nil, err
	}

	// Directory resolution hierarchy: flag -d → config download_dir → default.
	dir := f.Dir
	if dir == "" {
		dir = cfg.DownloadDir
	}
	if dir == "" {
		dir = defaultDownloadDir
	}
	resolve := func(dir string) (string, error) { return config.ResolveDir(dir, true) }
	switch {
	case f.DryRun: // a dry run does not create it
		resolve = config.ExpandDir
	case f.NoFolder: // the album's folder, which is there or the path is wrong
		resolve = func(dir string) (string, error) { return config.ResolveDir(dir, false) }
	}
	resolvedDir, err := resolve(dir)
	if err != nil {
		return nil, fmt.Errorf("download directory: %w", err)
	}
	dir = resolvedDir

	quality := f.Quality
	if quality == 0 {
		quality = cfg.DefaultQuality
	}
	folderFmt := f.FolderFormat
	if folderFmt == "" {
		folderFmt = cfg.FolderFormat
	}
	trackFmt := f.TrackFormat
	if trackFmt == "" {
		trackFmt = cfg.TrackFormat
	}
	// Workers hierarchy: CLI flag > config > downloader default (applied in New()).
	workers := f.Workers
	if workers == 0 {
		workers = cfg.Workers
	}
	// The flag wins also when it is 0: that is how one run goes without the
	// pause config.ini sets.
	delay := f.Delay
	if delay < 0 {
		delay = max(0, cfg.Delay)
	}
	// The same for the budget: --daily-budget 0 is one run without it.
	budget := f.DailyBudget
	if budget < 0 {
		budget = max(0, cfg.DailyBudget)
	}

	// Checked before any network call: an unknown id used to reach the API as
	// is, after printing an empty "Set max quality:" line, and came back as an
	// opaque API error.
	if _, ok := downloader.Qualities[quality]; !ok {
		return nil, fmt.Errorf("invalid quality %d — valid values are %v\nset it with -q or 'default_quality' in config.ini",
			quality, slices.Sorted(maps.Keys(downloader.Qualities)))
	}

	// Also before the network: with "always", a run that cannot sign its
	// files does not start. A run that fetches no FLAC needs no flac.
	var flacPath string
	if !f.MetaOnly && quality != 5 {
		mode := strings.ToLower(f.FLACMD5)
		if mode == "" {
			mode = cfg.FLACMD5
		}
		if flacPath, err = downloader.FindFLAC(mode); err != nil {
			return nil, err
		}
		if flacPath == "" && mode != downloader.FLACMD5Never {
			fmt.Println("\033[33mNo flac program on PATH: the FLAC files will keep an empty MD5 signature.\033[0m")
		}
	}

	// Before the first request: the secret check below is a
	// track/getFileUrl too, and Qobuz counts it like any other.
	usageLedger, err = ledger.Open(ledgerPath())
	if err != nil {
		return nil, err
	}
	// A budget already spent stops the run here: logging in costs a
	// request of its own, the secret check. Not the tui command: it has
	// more to do than download, and the budget may free up while it is open.
	var spent func() error
	if budget > 0 {
		l := usageLedger
		spent = func() error { return l.Check(budget) }
		if err := spent(); err != nil && !f.Shell {
			return nil, err
		}
	}
	client := api.New(cfg.AppID, cfg.Secrets)
	client.OnFileURL = usageLedger.Record

	if cfg.UserID == "" || cfg.UserAuthToken == "" {
		return nil, fmt.Errorf("no credentials found — run 'qobuz-dl oauth' to log in, or 'qobuz-dl --reset' to set up manually")
	}
	fmt.Println("\033[33mLogging in...\033[0m")
	if err := client.AuthWithToken(ctx, cfg.UserID, cfg.UserAuthToken); err != nil {
		return nil, err
	}

	if err := client.CfgSetup(ctx); err != nil {
		return nil, err
	}

	fmt.Printf("\033[33mSet max quality: %s\033[0m\n", downloader.Qualities[quality])
	if delay > 0 {
		fmt.Printf("\033[33mDelay: one track at a time, %s to %s between tracks\033[0m\n",
			time.Duration(delay)*time.Second/2, time.Duration(delay)*time.Second*3/2)
	}
	if budget > 0 {
		fmt.Printf("\033[33mDaily budget: %d of %d track requests used in the last 24 hours\033[0m\n", usageLedger.Used(), budget)
	}

	opts := downloader.Options{
		Directory:       dir,
		Quality:         quality,
		EmbedArt:        f.EmbedArt || cfg.EmbedArt,
		IgnoreSingles:   f.AlbumsOnly || cfg.AlbumsOnly,
		NoM3U:           f.NoM3U || cfg.NoM3U,
		QualityFallback: !f.NoFallback && !cfg.NoFallback,
		OGCover:         f.OGCover || cfg.OGCover,
		NoCover:         f.NoCover || cfg.NoCover,
		FolderFormat:    folderFmt,
		TrackFormat:     trackFmt,
		SmartDiscog:     f.SmartDiscog || cfg.SmartDiscog,
		NoDB:            f.NoDB || cfg.NoDatabase,
		DBPath:          cfg.DBPath,
		Workers:         workers,
		Delay:           time.Duration(delay) * time.Second,
		Budget:          spent,
		DryRun:          f.DryRun,
		MetaOnly:        f.MetaOnly,
		NoFolder:        f.NoFolder,
		Version:         buildVersion(),
		FLACPath:        flacPath,
	}
	return downloader.New(client, opts)
}
