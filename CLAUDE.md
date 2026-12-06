# qobuz-dl-go

Go port of [vitiko98/qobuz-dl](https://github.com/vitiko98/qobuz-dl) with the OAuth
authentication from PR #331. Downloads from Qobuz in FLAC/MP3 with its own tagging, an
optional TUI and lyrics download from LRCLIB.

## Commands

```bash
go build -o qobuz-dl ./cmd/qobuz-dl/   # binary
go vet ./...
go test -race ./...                    # like CI: always with -race
gofmt -l .                             # must print nothing

./qobuz-dl oauth                       # login (recommended)
./qobuz-dl --reset                     # config with user_id + token pasted by hand
./qobuz-dl dl <URL>                    # download by URL
./qobuz-dl meta <URL>                  # only album.json, into the album's folder
./qobuz-dl meta --no-folder -d . <URL> # only album.json, into -d itself (one album)
./qobuz-dl lucky -q 6 "Radiohead"      # search and download the first result
./qobuz-dl --dry-run dl <URL>          # print what would be written, download nothing
./qobuz-dl --flac-md5 always dl <URL>  # refuse to run unless flac can sign the files
./qobuz-dl --delay 5 dl <URL>          # one track at a time, 2.5 to 7.5 s between tracks
./qobuz-dl --debug http.log dl <URL>   # log every request and JSON response to a file
./qobuz-dl usage                       # track requests of the last hour, day, week, month
./qobuz-dl --daily-budget 200 dl <URL> # stop after 200 track requests in 24 hours (exit 3)
./qobuz-dl fun                         # interactive REPL
./qobuz-dl tui                         # the whole program in full screen
./qobuz-dl lyrics [path]               # .lrc files for an existing library
```

## Layout

```
cmd/qobuz-dl/        CLI (stdlib flag)
  main.go            usage, main() as dispatcher, short handlers
  flags.go           cliFlags, registerDownloadFlags, loadOrInitConfig, initDownloader
  oauth_cmd.go       runOAuth / oauthLogin
  lyrics_cmd.go      runLyrics
  tui_cmd.go         tuiBackend: the implementation of ui.Backend
internal/api/        Qobuz HTTP client
internal/bundle/     scraper for app_id/secrets from bundle.js
internal/config/     config.ini (own INI parser, no deps)
internal/downloader/
  downloader.go      Downloader, New, progress (termOut/newBar/newProgress), HandleURL
  collection.go      artist/playlist/label, smartDiscogFilter
  album.go           downloadAlbum → collectTrackJobs (no network) → runTrackJobs (pipeline)
                     and what goes next to the tracks: cover, booklet, description.txt, album.json
  batch.go           downloadTrackBatch: playlist and CSV through the same pipeline
  track.go           one track: prepareTrack/fetchTrack, finalTrackPath, downloadAndTag, fileURL
  transfer.go        downloadWithProgress: retries, resume via Range, stall timeout
  pace.go            pacer: --delay, one track at a time with a jittered pause between
  framesync.go       frameSync: each repaint of the mpb bars held until it is whole
  flaccheck.go       verifyFLAC: frame CRCs, frame numbering and sample count of a download
  flacmd5.go         signFLAC: STREAMINFO's MD5 signature, computed by the flac program
  metadata.go        tag writing for FLAC (Vorbis) and MP3 (ID3v2.3)
  genres.go          resolveGenres: the GENRE levels, named by genre/get and cached
  performers.go      parsePerformers: the credits string of a track, and its main artists
  search.go          Search / SearchURLs
  csvbatch.go        csv command
  interactive.go     REPL for fun
  oauth.go           OAuth flow
  db.go              DB of downloaded tracks: the id, where it went, each album's format
  dryrun.go          --dry-run: dryPlan, makeDir, planTrack, planExtra, finishDryRun
  helpers.go         M3U, sanitize, safeJoin, validateFormats, limitNameBytes
internal/httplog/    --debug: logging http.RoundTripper, redaction
internal/ledger/     usage.log: one line per track/getFileUrl request, and the counts over it
internal/lyrics/     FLAC/MP3 tag reading + LRCLIB client + orchestrator
internal/ui/         bubbletea TUI
  backend.go         Backend interface (breaks the import cycle)
  shell.go           menu, search, queue, config (tui command)
  model.go           progress screen (--tui flag)
  handle.go          TrackHandle, implements downloader.ProgressBar
  lang.go            i18n: T() + es map
  widgets.go         hand-made textField and picker
  styles.go          lipgloss palette
```

## Quick rules

- **Direct dependencies: `mpb`, `bubbletea`, `lipgloss`.** Nothing new without discussing it.
  Never audio libraries (dhowden/tag, mewkiz/flac, bogem/id3v2…): parsing is our own, in pure Go.
  The one piece of outside audio code is the `flac` **program**, optional, run to decode
  (see "STREAMINFO's MD5").
- **CLI with stdlib `flag`**, no cobra or urfave/cli.
- **Tests with stdlib only**, no testify or external mocks, offline (`httptest`), table-driven.
- **Nothing writes to stdout or stderr while there are bars or a TUI** (see "Terminal output").
- **Measure before optimizing or asserting.** Several times here the obvious instinct was
  wrong and only a measurement settled it.

## Architecture

### Audio: pure Go, and the audio never goes through RAM

Tagging (`downloader/metadata.go`) and tag reading (`lyrics/metadata.go`) are our own.

Tagging or reading costs what the **metadata** takes up, not the track:
- `writeFLACMeta` and `writeID3v23` read only the header, rewrite it in memory, and
  `replaceHead` copies the audio file to file (`io.Copy` between `*os.File`s). It writes to
  `<path>.tag` and renames at the end, so a failure halfway does not leave the track truncated.
- The cover goes as its own chunk, without being copied. A cover over 16 MB is not embedded:
  the FLAC block length is 24 bits and would overflow.
- FLAC tags are `vorbisTags`, a name with a **list** of values: a Vorbis comment name may
  repeat, and that is how a player indexes several genres one by one. One value is one
  comment, written as given: nothing joins values or splits one on a separator
  (`TestVorbisTagsHoldSeveralValues`). MP3 tags stay one string per frame.
- `lyrics` stops at the last FLAC block; for MP3, `readID3Frames` reads only
  TIT2/TPE1/TPE2/TALB/TLEN and skips the rest with `Seek`.

Measured result: a 12×50 MB album with 3 workers went from 321 MB of RSS to 14.6 MB. It is
guarded by `TestTaggingMemoryIndependentOfTrackSize`, `TestReadFLACMemoryIndependentOfFileSize`,
`TestReadMP3MemoryIndependentOfCover` and `TestTagFLACSkipsOversizedCover`; the
`BenchmarkMem*` benchmarks in the `mem_test.go` files give the figures.

Same rule for collections: `collectionIDs` returns only ids, and while the pages arrive
`slimPage` keeps only `collectionFields` from each item. **If `smartDiscogFilter` starts
reading a new field, add it to `collectionFields`**
(`TestSlimPageKeepsWhatSmartDiscogReads` only covers the fields it already knows).

### Terminal output: `mpb` by default, optional TUI

By default `mpb` bars are shown; `--tui` swaps them for the bubbletea screen. **They never
coexist**: with the TUI, `newProgress` returns `nil` and `mpb` is not created. The download
code only sees the `ProgressBar` interface: `*mpb.Bar` satisfies it and so does
`ui.TrackHandle`. A new display = implement those methods + a branch in `newBar`/`newProgress`.

`TrackHandle` **does not send a message per `Read`**: it accumulates bytes in an
`atomic.Int64` that the model reads on each 100 ms tick. One `p.Send()` per read saturates
bubbletea with 6 workers. Guarded by `TestTrackHandleReadSendsNothing`.

**Nothing to stdout/stderr with live bars or an active TUI.** `mpb` repaints the cursor every
150 ms and bubbletea's alt-screen swallows everything. How to write:
- In `downloader`, always `fmt.Fprintf(d.termOut(), ...)`. It returns the active
  `*mpb.Progress` (serializes against the render), `io.Discard` with the TUI, or `os.Stdout`
  if there is nothing. **Without a terminal (`> log.txt`) it returns `os.Stdout` even if there
  are bars**: mpb never paints and what was written to it stayed in a buffer that only the
  render flushes; every warning was lost
  (`TestIntegration_FailureReachesRedirectedStdout`). The free functions (`makeM3U`,
  `tagFLAC`, `cleanFormatStr`, `printBatchSummary`) take the `io.Writer` as a parameter.
- A summary is accumulated and printed after `p.Wait()` (that is how `lyrics` does it).
- An error the user must see **is returned**, not printed. Under the TUI it shows on the
  status line; in the CLI it ends up in `fatalf`. `DownloadURLs` is the half exception: it
  prints and also returns the failures joined with `errors.Join`, because it continues after
  a failure and `dl`/`lucky` exit 0 even if they fail (with `--tui` they are printed when the
  screen closes). Collections return without printing, or it would show twice. Cancelling is
  not a failure. Under the TUI a track's failure goes in its row with `failTrack`, and
  `skipTrack` gives a row to one that fails before having a bar.
- **An album that lacks a track never ends in "Completed".** The line printed when a track
  fails sits among the bars and the other tracks' lines, and the album then closed in green:
  a damaged track was easy to miss. `downloadAlbum` now closes with a red `✗ INCOMPLETE`
  block naming each failed track and its cause (`reportIncomplete`), and returns an
  `*incompleteError`. The album is not aborted: the other tracks download. The error is
  **one line** — the `tui` footer has one, and `--tui` prints it once the screen is down —
  so it carries the tracks and causes itself; under a TUI it is the only form that is seen.
  A stopped album returns `ctx.Err()` and says neither "Completed" nor "INCOMPLETE"
  (`TestIntegration_StoppedAlbumIsNeitherCompleteNorFailed`). `dl` still exits 0.
- Exceptions: `interactive.go` and `oauth.go` (they have the terminal to themselves). They
  are on the allowlist of `TestNoDirectStdoutWrites`, which scans the package. This rule was
  broken eight times before that test existed.

**The bars are repainted inside "synchronized output" markers** (`frameSync`,
`framesync.go`). mpb repaints by erasing every bar and writing them all again; a terminal
that paints in between shows the bars gone for an instant. Seen by the user under WSL,
2026-12-06; a throwaway program with the same bars flashed without the markers
(`ESC[?2026h` … `ESC[?2026l`) and not with them. bubbletea never erases first, which is
why `--tui` did not flash.

- **mpb still writes to `os.Stdout` itself.** A writer of our own that adds the markers
  (`mpb.WithOutput`) is the obvious way and was tried: mpb then no longer sees a terminal,
  draws 80 columns wide and stops trimming the bars to the height of the screen.
- So the frame is bracketed from outside. mpb asks every bar for its row before it writes
  anything: a decorator on each bar (`frames.mark`, **first in `newBar`'s
  `PrependDecorators`, and it must be on every bar**) writes the hold when a frame starts.
  The release follows an empty `p.Write`, which mpb takes in the loop that renders: it
  returns once the frame is on the terminal.
- `withBars`' cleanup waits for the last release, so a run does not end with the terminal
  told to paint nothing. A terminal without the mode ignores both markers.
- `lyrics` has its own bar and is not covered.
- Tests: `TestBarFramesAreHeld` reads the bytes real bars send. That the cleanup waits is
  not covered, and no test has a terminal: the effect was only seen by eye.

Style of the `mpb` bars (reuse it in any new visual feedback):
- bar `╢█████░░░╟`: `Lbound("╢").Filler("█").Tip("█").Padding("░").Rbound("╟")`
- fixed-width left label (`truncateStr` / `buildLabel`)
- dynamic label with `decor.Any` + `atomic.Value`
- completed: `decor.OnComplete(decor.Name(""), " \033[32m✓\033[0m")`
- `mpb.WithRefreshRate(150 * time.Millisecond)`

### Full TUI (`tui`)

`qobuz-dl tui` puts the whole program in one screen. `--tui` is something else: it only
changes the progress display of `dl`/`lucky`/`csv`. Both share `Model`.

- **Import cycle**: `downloader` imports `ui`, so the shell cannot import `downloader`.
  That is why `ui.Backend` exists, implemented by `tuiBackend`. A new menu feature = a new
  method on `Backend` and on the adapter.
- **OAuth suspends the TUI**: `tuiBackend.Login` does `p.ReleaseTerminal()`, runs the CLI
  flow and `RestoreTerminal()`. Under the TUI `captureOAuthRedirect` **does not read stdin**:
  nothing interrupts a `Scanln` in pure Go, and after the automatic capture it stayed blocked,
  stealing keys from bubbletea. So there Enter does not abandon the wait: you leave with
  Ctrl+C or after 5 minutes.
- **Starts without credentials**: if `initDownloader` fails, `runTUI` stores the error in
  `bootErr` and opens the menu anyway, because login lives there.
- Every blocking call goes in a `tea.Cmd`, never inside `Update`.
- Progress arrives via `p.Send()` from the backend; `Update` forwards to `Model` whatever it
  does not recognize.
- Every long operation has its own cancellable context: Ctrl+C cancels the work and only
  exits the program if nothing is running.
- `lyrics.FetchAll` is the bar-less version of `lyrics.Run`, for use under the TUI.
- `View()` paints only the rows that fit (`visibleTracks`). `viewChrome`/`shellChrome` are
  the fixed rows: **if you change the header or footer, change them** (`TestViewFitsTheScreen`).

### TUI language

- English lives in the code; `T()` translates at render time and `lang.go` only has the `es`
  map. A missing key shows in English, never blank.
- `SetLang` is called once from `main()`, before any `tea.Program` (it takes no lock).
- Status messages go through `T()`. **Errors** stay in English, without `T()`, as in the
  rest of the packages.
- Tests: `TestMenuRendersFullySpanish` compares the real output (a complete table does not
  detect a render site that does not consult it). `TestEnglishRenderStaysEnglish` renders in
  English and fails if any value from the `es` map appears, which is the only thing that
  catches hardcoded Spanish without accents. `readUISources` reads **directories**, not a
  list of files.

### CLI

`main()` only registers flags, handles the config shortcuts (`--version`, `--reset`,
`--show-config`, `--purge`), sets up the cancellable context and dispatches. No inline logic.

- A new subcommand = `run<Name>(ctx, args, ...)` + one line in the switch. Use
  `requireArgs` and `mustDownloader`. It goes in its own `<name>_cmd.go` only if it has
  substance (~80 lines).
- **A single `FlagSet` and `parseArgs`**. Stdlib `flag` stops at the first positional, so
  `dl <URL> -q 27` silently ignored `-q`. `parseArgs` removes one positional at a time and
  parses again; the literal `--` is split off before the loop.
- `TestAdvertisedFlagsExist` checks that every `qobuz-dl --xxx` mentioned in the sources is
  registered. It is static on purpose: running `--reset` would write the user's config.

### Name formats: validate on input, never degrade silently

`folder_format` and `track_format` are user input, and accepting them wrongly gives no
error: it gives tracks that do not exist. It happened in issue #23:

1. An unknown placeholder survived as-is in the template.
2. All 12 tracks of the album resolved to the same name.
3. The 3 workers renamed to the same destination; the last one won.
4. The rest saw the file present, skipped without warning and ended up in the DB.

Symptom: lists 12, downloads 1, no error. Therefore:

- **Unknown placeholder = error** that names the token and the valid list.
- **A `track_format` with neither `{tracknumber}` nor `{tracktitle}` is also an error.**
- `validateFormats` is called from `New`, the only point common to CLI, TUI, csv and fun.
  Quality is validated in `initDownloader`, before touching the network.
- **If `cleanFormatStr` replaces the template** (MP3 has no bit depth), it says so.
- **The name limit is per component and in bytes** (255). `limitNameBytes` trims only the
  last component, by whole runes, and appends the track id so that two long titles do not
  collide.
- `TestREADMEPlaceholderParity`: the placeholders in the README and those in
  `expandPlaceholders` must match in both directions. The README once advertised `{genre}`
  and `{composer}` when they did not exist.

### Dry run (`--dry-run`)

`Options.DryRun` makes every lookup the real run makes (metadata and `track/getFileUrl`,
which is what decides format, folder and extension) and prints the plan as `[dry-run]`
lines instead of downloading. **It writes nothing**: no audio, no extras, no folders, not
the download directory, not the DB. The one exception is the usage ledger, in the config
directory: its requests are made, and counted (see "The usage ledger").

- The branches sit where the real run touches the disk or starts downloading: `makeDir`
  (use it instead of `os.MkdirAll` for anything a download creates), `downloadExtra`,
  `downloadAlbum` and `prepareTrack`. **A new file the run writes needs its own branch**,
  or the dry run writes it.
- Names come from the same code as the real run (`finalTrackPath`, `discDir`, the tag
  builders). `TestIntegration_DryRunPlanIsWhatARunWrites` runs dry, then for real, and
  compares the announced files with the ones on disk: extend its table for a new flow.
- Since nothing reaches the disk, `dryPlan` remembers what was announced; that is also
  what reports two tracks resolving to one name (issue #23) as a `clash`.
- No bars (`newProgress` returns `nil`), so the plan goes straight to stdout. It cannot
  be combined with `--tui` or the `tui` command: the TUI discards what is printed.
- The summary is printed by `finishDryRun`, called from `DownloadURLs` and `DownloadCSV`.

### HTTP debug log (`--debug <file>`)

`internal/httplog` is a logging `http.RoundTripper`: one block per exchange with the URL,
the request headers and body, the status, and the response body **only when it is JSON**
(or a text body of at most 4 KB, which is an error message). Combined with `--dry-run` it
shows the metadata of an album without downloading it.

- **Every `http.Client` gets `Transport: httplog.Wrap(...)`** (`api.New`, `bundle.Fetch`,
  `lyrics.NewClient`, `newDownloadClient`). `Wrap` returns its argument untouched unless
  `main` called `httplog.Enable`, once, before any client exists (like `ui.SetLang`). It
  does not replace `http.DefaultTransport`: `newDownloadClient` type-asserts it.
- **A body that is not logged is not read**: audio, covers, booklets and `bundle.js` get
  one line and stream through (`TestUnloggedBodyIsNotRead`).
- **Secrets are replaced with `REDACTED`** in headers, query, form bodies and JSON fields.
  The lists are separate on purpose: `code` in a query is the OAuth code, `code` in a JSON
  answer is the error or restriction being debugged. A new credential = a new entry there.
  That includes who the account belongs to (name, email, birth date, postcode). The user
  id, the subscription and the short-lived file links are still in the log, so the file is
  created 0600.
- It goes to a file because nothing may reach the terminal with bars or a TUI. Each
  exchange is one `Write`, unbuffered: the log is complete even after `fatalf`.
- `--debug` takes a value: `--debug dl <URL>` would name the log `dl`, so a command name
  is refused as the file name.

### Every request to Qobuz names the same client

`api.SetBrowserHeaders` sets `User-Agent`, `Sec-Ch-Ua`, `Sec-Ch-Ua-Mobile` and
`Sec-Ch-Ua-Platform` (Chrome 158 on Windows, chosen by the user, 2026-12-05) on every
request to Qobuz: the API, the audio, the extras and the
bundle scrape. Before, the API claimed Firefox 83 and the CDN requests went out as
`Go-http-client/1.1`, with no header set at all.

- **A new request to Qobuz calls it**; nothing sets the headers at the transport.
- **The values go together**: the three `Sec-Ch-Ua` headers are Chromium-only, Chrome
  sends all three unasked, and they carry the version and platform `User-Agent` names.
  Change one, change the others.
- **No other client hint**: Chrome sends the rest (`-Platform-Version`, `-Arch`,
  `-Full-Version-List`…) only to a server that asked with `Accept-CH`.
- **LRCLIB keeps `qobuz-dl-go`**: it asks clients to identify themselves.
- It is four headers, not a browser: no `Origin`, `Referer` or `Sec-Fetch-*`, and the TLS
  handshake is Go's.
- Test: `TestIntegration_EveryRequestNamesTheSameClient` (API, audio and cover).
  `bundle.Fetch` is not covered: its `baseURL` is a const and no test reaches it.

### Download directory

Priority: `-d` flag > `download_dir` in `config.ini` > `./qobuz-downloader`.
`config.ResolveDir(dir, create)` expands `~` and resolves the path; `lyrics` calls it with
`create=false` (the library must exist). Do not confuse `Config.DownloadDir` (the path) with
the constant `config.DefaultFolder` (the default folder format).

**The directory is not ours**: `-d .` is the documented way to download into the CWD, so it
can be `~` or `/`. Never walk and delete from there; delete only what the run wrote, by its
path (`TestIntegration_DownloadURLsLeavesForeignFilesAlone`).

### Downloads: retries and stall timeout

`downloadWithProgress` retries up to 5 times with backoff (1/2/4/8 s) and resumes with
`Range: bytes=N-`. On giving up, the error carries the cause of the last attempt.

**A resume appends, so it must be the range asked for, of the same file** — the byte count
adds up whatever is appended (`TestResumeIsValidated`):
- The resume carries `If-Range` with the first answer's `ETag`, **byte for byte as it was
  sent**. Qobuz's CDN sends it without the quotes the standard asks for, and answers 200 to
  the same value quoted; it ignores `If-Match` (measured 2026-12-04). A weak ETag is not
  sent: it never matches there, and every resume would start over.
- A 206 must start at the offset on disk and announce the size the file had
  (`wrongRange`). A 200 to a resume is the whole file again: the server ignored the Range,
  or `If-Range` says the file changed.
- In every such case `restart` drops what is on disk and asks for the whole file, learning
  its size and ETag anew.

**A failure to write here is not a failure to fetch** (`errLocalWrite`): a full disk, a
folder that cannot be written to. `io.Copy` does not say which side failed and the type
does not either — `ENOSPC` is a `syscall.Errno`, which has the methods of a `net.Error` —
so it was retried five times with backoff, then again at every lower quality.
`copyAndCommit` watches the writer (`writeWatcher`); creating the file, writing it and
closing it all come back as `errLocalWrite`, which `isRecoverableErr` refuses and
`downloadAndTag` returns at once, with no renewal and no fallback
(`TestCopyTellsADiskFailureFromANetworkOne`, `TestIntegration_UnwritableFolderDoesNotFallBack`).

**`getFileUrl` answering fine does not guarantee the bytes**: the CDN served 1 byte of
54 MB and cut off, every time, for a 24-bit track whose 16-bit version downloaded fine. So,
once retries are exhausted, `downloadAndTag` asks for the next lower quality with
`fileURLBelow` (the same fallback as `fileURL`), unless `--no-fallback` is set.

**Links expire** (`etsp=`, ~1 h according to third parties; Akamai answers 410). A 403/410
is `errLinkExpired` and `downloadAndTag` asks for a new link **at the same quality, once per
track**, before dropping quality: previously an expired 24-bit was saved as 16. That "once"
is what makes the loop terminate: without it, a CDN that always answered 410 would keep it
alive. If you touch the loop, keep a measure that decreases on every `continue`: the quality
drops or the renewal is spent (`TestIntegration_ExpiredLinkIsRenewedAtSameQuality`).

### A download is verified before it is tagged

**A byte count that adds up says nothing about the bytes.** A resume spliced at the wrong
offset, an error page answered with 200, a body cut where no length was announced: all of
them reached the final name and the DB. And there is nothing from the server to compare
against (measured 2026-12-04): `track/getFileUrl` carries no checksum or size, the CDN's
`ETag` is not the MD5 of the file, and Qobuz leaves STREAMINFO's MD5 at zero.

So `verifyFLAC` (`flaccheck.go`) reads the stream's own checksums, without decoding: the
CRC-8 of every frame header, the CRC-16 of every frame, the frame numbers for gaps, and the
samples they add up to against STREAMINFO's total. One pass, one buffer, ~410 MB/s.

- A frame does not state its length. Its end is where the running CRC-16 is zero **and**
  the next header starts (or the file ends). A header there with the wrong number is a
  failure at once: reading on, the CRC closes again at every later frame, and a missing
  frame near the end was swallowed into the one before it.
- It runs inside `downloadWithProgress` (the `check` parameter), before the bar is
  completed, so a file that fails never shows as done.
- `errCorruptAudio` → `downloadAndTag` fetches again **once**, from the same link, and
  says so. Damaged twice, **the track fails: it never falls back to a lower quality**,
  with or without `--no-fallback`. A fallback there would pass a problem with the file off
  as a choice of format (decided by the user, 2026-12-04). That "once" is the loop's
  decreasing measure, as with the link renewal.
- It says the file is consistent with itself, not that it is the right track. MP3 has no
  frame checksum and is not checked.
- It was validated against `flac -t` on real files, on damaged copies and on 15 encoder
  settings; they agreed everywhere. If you touch the parser, do that again.
- Tests: `TestVerifyFLAC`, `TestVerifyFLACCatchesAnyDamagedByte` (every offset),
  `TestParseFrameHeaderRejectsDamage`, `TestVerifyFLACMemoryIndependentOfFileSize`,
  `TestIntegration_DamagedAudioIsNotKept`. **The fakes serve real frames**
  (`appendFakeFrame`): audio a test invents has to pass the check too.

### STREAMINFO's MD5 is filled in by the `flac` program

Qobuz leaves the signature at zero, so `flac -t` cannot compare anything. It is the MD5
of the **decoded samples**, which takes a decoder. Decided by the user, 2026-12-05: not a
decoder of our own (400–600 lines to get wrong, and a wrong signature in a good file is
worse than zeros) but the `flac` program, to decode only.

- `signFLAC` (`flacmd5.go`) runs `flac -s -d -c --force-raw-format --endian=little
  --sign=signed -` with the download on stdin, hashes stdout and writes the 16 bytes at
  offset 26 **in place**, in the `.tmp`, before tagging. Nothing is re-encoded: `flac -f`
  on the file would fill the signature too, but the frames would no longer be the ones
  Qobuz served, and it replaces our vendor string (measured, flac 1.4.3).
- **It runs in the download's `check`, after `verifyFLAC`** (`flacCheck`), so a track that
  fails it never shows as done and never takes its name.
- **`flac_md5` / `--flac-md5`: `auto`, `always`, `never`.** `auto` signs when `flac` is on
  PATH and says once when it is not; `always` fails in `initDownloader`, before login.
  `downloader.FindFLAC` resolves it into `Options.FLACPath`; empty means "do not sign",
  which is also what every test's `Options` has. Not asked of `meta` or of `-q 5`.
- **A file `flac` cannot decode is `errCorruptAudio`**: fetched once more, then the track
  fails, in `auto` as in `always`. A signature already there (Qobuz may start sending one)
  is compared, not replaced; a mismatch is `errCorruptAudio` too.
- **`flac` not running is `errMD5Tool`**, not damage: `downloadAndTag` returns at once,
  with no second fetch and no fallback, like `errLocalWrite`.
- Cost, measured 2026-12-05 on a synthetic 4-minute 24-bit/96 kHz file (77 MB): 0.77 s
  and 3 MB of RSS, one process per track. The audio goes through a pipe, never our RAM.
- Tests: `TestSignFLAC` and `TestIntegration_FLACMD5` run **the test binary as `flac`**
  (`TestMain`, `QOBUZ_DL_FAKE_FLAC`): the fakes' frames hold nothing to decode, and CI may
  have no `flac`. `TestSignFLACWithTheRealFLAC` builds a decodable stream (verbatim
  subframes), checks the signature against the samples and with `flac -t`, and **is
  skipped without `flac`**: the arguments are only proven where it is installed.
  `TestFindFLAC`, `TestFLACMD5SettledBeforeLogin`. The dry run's line is not covered.
- **Not measured**: a real Qobuz download. The check against `flac` used files it encoded
  itself and our verbatim stream, at 16 and 24 bit.

### GENRE: one comment per level, named by `genre/get`

Qobuz files an album under one genre and sends two descriptions of where it sits:
`genre` (`id`, `name`, and `path`, its ancestry as ids, root first) and `genres_list`, the
same levels as text. **`genres_list` is always French**, whatever the account's store, and
is not always the same tree (Metal is top-level in `genre.path`, under Pop/Rock→Rock in
`genres_list`). `genre.name` is in the account's language. No header, parameter or cookie
changes any of it (measured 2026-12-04, and the web player sends none): the store comes
from the account. `album.url` is always `/fr-fr/` for the same reason, and is written as-is.

- `resolveGenres` (`genres.go`) names each id of `genre.path` with `genre/get` and
  `buildFLACTags` writes **one `GENRE` comment per level, root first**. A player that
  reads a single value gets the broadest one.
- **A name is written as Qobuz gives it**: `Pop/Rock` is one genre. Nothing is split or
  joined (`formatGenres` did both, and is now MP3-only: `TCON` is untouched).
- **It runs when the metadata arrives, before any audio**: in `downloadAlbum`, and for
  loose tracks in `prepareTrack`, which is the pipeline's single resolver.
- **`resolveGenres` is the only source of `GENRE`**: it returns the names and they are
  passed down as a parameter (`genres`) next to the album metadata, which is never
  written to. `buildFLACTags` writes what it is given and has no fallback, so a flow
  that passes none writes no `GENRE` and the tests see it. It is skipped only when MP3 was **asked for** (`-q 5`), not when
  the album is delivered as MP3: an album can open with an MP3-only track and go on in FLAC.
- **`genreCache` holds every name for the run**, failures included. The album's own genre
  arrives named, so only its ancestors are asked for: at most two requests for the first
  album of a genre, usually none after. Not on disk: the names depend on the account's
  language, and a dry run writes nothing.
- A level that cannot be named is not guessed at: `GENRE` keeps the album's own genre,
  and the user is told once. `genre/get`'s own `path` runs leaf first, the reverse of the
  album's; only the album's is read.
- Tests: `TestIntegration_GenrePerLevel`, `TestIntegration_GenreLookupFails`,
  `TestIntegration_GenreOtherRuns`, `TestGenreNames`.

### ALBUMARTIST: one comment per main artist of `album.artists`

`album.artist` is a single name and not a dependable one: sometimes a pair made up for
display ("Jay Z and Kanye West", with its own id), sometimes just one of several (Stan Getz
for Getz/Gilberto). `album.artists` is the structured list, each entry with `roles`
(measured 2026-12-04 on 11 albums).

- `albumArtists` (`metadata.go`) writes **one `ALBUMARTIST` per entry whose roles include
  `main-artist`**, in Qobuz's order, the name as given. Other roles (`remixer`) are not
  whose album it is. `album.artist.name` is only the fallback when the list names none.
- FLAC only: `TPE2` still holds `album.artist.name`, and so do the `{artist}` placeholder
  and the folder name.
- Test: `TestBuildFLACTags_AlbumArtists`.

### ARTIST: one comment per main artist of `track.performers`

`track.performer` is a single name, the first main artist only (every track of Watch The
Throne says "Jay Z"). The co-artists of a track exist only in `track.performers`, the
credits as free text: `Name, Role, Role - Name, Role`. Decided by the user, 2026-12-04:
parse it.

- `parsePerformers` (`performers.go`) returns `[]Performer{Name, Roles}`; `trackArtists`
  writes **one `ARTIST` per performer with the main-artist role, in the order of the
  credits**. None there (16 % of 2,859 sampled tracks) → `track.performer.name`, then
  `album.artist.name`.
- **The string is not escaped, and it is not tidy** (measured on 177 albums):
  - The role comes as `MainArtist` and as `Main Artist`: compared without spaces or case.
  - Some labels end every entry with `\r`; an entry can have no role at all.
  - **A name can hold a comma** ("Tyler, The Creator, MainArtist") and nothing says where
    it ends; the roles are an open vocabulary (354 distinct strings), so they cannot say
    either. The names the structured fields give (`track.performer`, `album.artist`,
    `album.artists`) are passed in, and an entry that begins with one has that name. Any
    other name ends at its first comma: "Peter, Paul & Mary" came out as "Peter" because
    the structured name was "Peter, Paul and Mary". Known, not fixed.
  - **The spelling is the credits', not the structured fields'**: "Jay-Z" / "Jay Z",
    "Tool" / "TOOL", "Joao Gilberto" / "João Gilberto". For 8 % of the tracks with a main
    artist, `track.performer.name` was not among the names parsed, so `ARTIST` and
    `ALBUMARTIST` can name one artist two ways. Nothing reconciles them.
  - The main artists are not always listed with `track.performer` first.
- The whole string is written as `DESCRIPTION` (it was `PERFORMERS`), minus its carriage
  returns (`creditsText`): 26 of 177 albums had them, in no other field, and in the dry
  run each one sent the cursor back to the start of the line.
- FLAC only: `TPE1` is still `track.performer.name`.
- `lyrics` reads the **first** `ARTIST` (and `ALBUMARTIST`) of a FLAC: the last used to
  win, which would have changed every LRCLIB lookup for a track with two artists.
- Tests: `TestParsePerformers`, `TestBuildFLACTags_Artists`,
  `TestReadFLAC_FirstOfSeveralArtists`.

### COPYRIGHT is the track's notice, ALBUMCOPYRIGHT the album's

Qobuz sends a notice on the track and another on the album, and they are not copies: they
differed for 72 % of 2,867 sampled tracks. The track's is the recording's ("℗ 1960 Geffen
Records") and can vary within one album; the album's is the release's ("© 1961 Geffen
Records ℗ 2016 Geffen Records"). An album download used to write the album's on every
track and a lone track its own, so one track was tagged two ways.

- `COPYRIGHT` = `track.copyright`, falling back to the album's; `ALBUMCOPYRIGHT` =
  `album.copyright`, written even when the two are equal. Same for both flows.
- **`ALBUMCOPYRIGHT` is our own name** (decided by the user, 2026-12-04). No established
  tag holds an album-level notice and no player reads this one; it is for tag viewers.
- FLAC only: `TCOP` is as it was. Test: `TestBuildFLACTags_Copyrights`.

### The vendor string names the version that tagged the file

The tags have changed meaning several times (`PERFORMERS` → `DESCRIPTION`, `BARCODE` →
`UPC`, one `GENRE` per level), and nothing in a file said which rules it was tagged under.
The vendor string of the `VORBIS_COMMENT` block is now `qobuz-dl-go <version>` (it was
`qobuz-dl`, which is also the Python original): `metaflac --show-vendor-tag` finds the
files that predate a change.

- **The block is ours to name**: the files Qobuz serves have `STREAMINFO` and `SEEKTABLE`
  and no `VORBIS_COMMENT` at all (measured 2026-12-04 on 12 tracks, 16 and 24 bit), so no
  encoder's string is being replaced.
- The version is `main`'s `buildVersion()`, passed as `Options.Version`; `vendorString`
  builds the string, and it is a parameter down to `buildVorbisComment`, like `genres`.
  Without a version (tests, a `Downloader` built elsewhere) it is `qobuz-dl-go` alone.
- **`--version` prints the same string**, `qobuz-dl-go <version>`, and the `--debug` log
  opens with it. The binary, the commands in the usage and the config folder are still
  `qobuz-dl`. A build from a working tree says e.g. `v1.6.1-40-g06a0718-dirty` in both.
- **The module path ends in `/v2`, and has to match the major version of the tags.** The
  go command ignores a `v2.x` tag for a module without the suffix: a plain `go build` at
  the `v2.0.0` tag, whose `go.mod` had none, stamped `v1.6.2-0.<date>-<hash>`, and that
  went into the vendor string. `make build` and the release workflow never showed it:
  they inject `git describe`. A `v3` tag needs `/v3` here and in every import.
- FLAC only: ID3 has no such field. Test: `TestIntegration_VendorNamesTheVersion`.

### `album.json`: the `album/get` response, kept in the album folder

Every album download writes the body of its `album/get` response as `album.json` in the
album folder, for later use without the API (re-tagging). `qobuz-dl meta <URL...>` writes
only that.

- **The body, indented by two spaces** (asked for by the user, 2026-12-05; it was byte
  for byte before): `api.GetAlbum` returns the decoded map and the body it came from
  (`doRequestBody`); `saveAlbumJSON` writes the body through `indentJSON`, which is
  `json.Indent` and a final newline. **Only whitespace changes; nothing is decoded and
  encoded again**: that would sort the keys and write a long id as `1.2e+19`. The fake
  server answers on one line, with a key out of order and an id too long for a
  `float64`, so that a re-encode would not match.
- **It replaces a file already there**, unlike the cover and the description: it is what
  Qobuz said on this run, not something the user edits. Through `.tmp` and a rename, so a
  failed write leaves the earlier one. In a dry run it is always a `write` line.
- **Only the album flow has one.** A loose track never calls `album/get`, so a single
  track, a playlist and the csv write none.
- **`meta` is `dl` with `Options.MetaOnly`**: `downloadAlbum` returns right after
  `saveAlbumJSON`. The folder is the one a download would use, which costs the first
  track's `track/getFileUrl` (bit depth and sampling rate are in the default folder
  format) unless the album is on disk and its format remembered (see "What is on disk
  costs no link"); no cover, no description, no `genre/get`, no audio, nothing in the DB. With
  another `-q` or `--folder-format` than the download had, it lands in another folder.
  A track or playlist URL is refused in `HandleURL`, before any request.
- **`meta --no-folder` writes into `-d` itself** (asked for by the user, 2026-12-05): the
  album is already in a folder, under a name `meta` would not arrive at (renamed, another
  `-q` or `--folder-format`), and a second folder appeared beside it. `Options.NoFolder`
  makes `downloadAlbum` return right after `album/get`: no `track/getFileUrl`, no
  `makeDir`, and no `shouldSkipAlbum` — the folder is the user's, and an album a download
  would skip still has its metadata.
  - **One album**: an artist or label URL is refused in `HandleURL`, a second URL in
    `runMeta`, before the config is loaded. Each would write over the last.
  - **`-d` must exist**: `initDownloader` resolves it with `create=false`.
  - Another command with `--no-folder` is refused in `main`. Without `-d` the file lands
    in the download directory's root; nothing guards that.
- A failed write is printed and the tracks still download; under `meta` it is the error.
- **Not measured**: that a real `album/get` body holds nothing about the account. It is
  written with mode 0644 on that assumption.
- Tests: `TestIntegration_AlbumJSON`, the `album.json only` case of
  `TestIntegration_DryRunPlanIsWhatARunWrites`. Tests about which tracks reached the
  disk list them with `trackFiles`, which leaves `album.json` out. `runMeta` itself is
  only covered for its refusals (`TestMissingArgs_ExitsNonZero`,
  `TestNoFolderIsRefusedWhereItCannotApply`); that `--no-folder` needs an existing `-d`
  is not covered.

### The embedded cover is the 600 px one, also with `--og-cover`

The taggers embed `cover.jpg`, and with `--og-cover` that is the original: several
megabytes at 4000×4000 for some albums, once per track. Asked for by the user,
2026-12-05: `--og-cover` decides what `cover.jpg` is, not what goes into the files.

- With `--embed-art`, `--og-cover` and no `--no-cover` (`embedsSmallCover`),
  `fetchEmbedArt` gets `image.large` — the `_600` URL — **into memory, never onto the
  disk**, and it goes down to the taggers as a parameter (`art`), like `genres`. No
  second file in the folder, nothing for the dry run to write or a killed run to leave.
- **Any other combination is as before**: the taggers read `cover.jpg`, so without
  `--og-cover` a cover the user replaced by hand is still what is embedded. With it, a
  `cover.jpg` already there is kept but no longer embedded.
- **A failed fetch embeds nothing**, with one warning: the original in its place is what
  this avoids. A Ctrl+C there is not reported.
- An album asks once, after `collectTrackJobs` and only if a track is left to download.
  A loose track asks in `prepareTrack`; `artCache` keeps **the last image only**, which
  is enough for an album's tracks in a row and does not grow with a playlist.
- An image URL without `_600.` has no original to tell apart: nothing is fetched twice.
- Dry run: `embed   cover art (600 px, not cover.jpg)`; the image is not requested.
- **Not measured**: the size of Qobuz's `_600` images.
- Tests: `TestIntegration_OriginalCoverIsNotEmbedded`,
  `TestIntegration_NoEmbedCoverForAnAlbumOnDisk`. The MP3 `APIC` path takes the same
  bytes (`embedSource`) but no test downloads an MP3 with both flags.

### `description.txt`: the album's description, next to the cover

`album.description` with content is saved as `description.txt` in the folder `cover.jpg`
goes to (`saveDescription`, called beside `downloadCover` in both flows: the album's
metadata, and `track.album` for a loose track).

- **Written as Qobuz sends it**, markup included (it can hold `<p>` and the like): nothing
  is stripped or converted. Empty or only whitespace → no file.
- **A file already there is kept**, like the cover: it may hold the user's own edits.
- It goes through `.tmp` and a rename; a failure is printed and the tracks still download.
- It is not tied to `--no-cover`, and there is no flag to turn it off.
- Dry run: `planWrite` prints a `write` line; like the M3U, it is not counted among the
  files "to fetch".
- **Not measured**: whether `track/get`'s album carries a description. If it does not, a
  loose track simply gets no file.
- Tests: `TestIntegration_AlbumDescription`, and every case of
  `TestIntegration_DryRunPlanIsWhatARunWrites` has a description.

### Pipeline: links ahead, downloads behind

Album (`runTrackJobs`), playlist and CSV (`downloadTrackBatch`) are the same pipeline:
**one** resolver, in order, requests the link (and metadata, cover and folder for loose
tracks) and passes the job through a channel of capacity `Workers`; the workers only
download, tag and record. Requesting all the links up front was 39 % of an album at the
API's real latency (~180 ms per call), and the links aged while waiting.

- **The resolver is single on purpose**: two loose tracks from one album share `cover.jpg`,
  and it has to be on disk before tagging either.
- **It runs at most 2W+1 links ahead** of the downloads started: W wait in the channel, one
  is held by the resolver and W are held by workers that have not yet requested the audio.
  The bound is reached, so the threshold in `TestIntegration_WorkerCounts` is exact.
- **Every track in flight needs its own `.tmp`**: loose tracks all used `.01.tmp` and
  overwrote each other in parallel. Numbering them by position fixed one run and not two:
  a track fetched by its URL is always in position 1, so two runs in one album folder
  shared `.01.tmp`, and one checked, tagged and named the other's bytes. The name is now
  random, `.qobuz-dl-<16 hex>.tmp` (`TestIntegration_TwoRunsInOneFolderKeepTheirOwnAudio`).
- Each result is written by a single goroutine into its own slot (`results[i]`); they are
  read after `wg.Wait()`.

**There is no total cap per request.** An `http.Client.Timeout` of 10 min made every track
that took longer fail, whatever the speed. `newDownloadClient` sets a read deadline that
advances with each `Read` (`stallTimeout`, 60 s): it cuts a dead connection, never a slow
one. Whether the user stopped is decided with `ctx.Err()`, not by the error's type.

**The file is synced before it takes its name.** A rename can outlive a power cut that
the data does not, and a short file under a track's final name counts as downloaded on
every later run. `replaceHead` calls `Sync` on the tagged file before renaming it, and
`tagAndRename` on the download itself when tagging failed. Measured 2026-12-04: +0.3 to
0.65 s for a 50 MB track on its own, +2 % on the E2E album benchmark on ext4. The directory
is not synced (not portable to Windows). No test can cut the power: nothing guards this line.

**One idle connection per worker** (`newDownloadClient(workers)`). `net/http` keeps two
per host, and a worker's connection is idle while it checks, tags and syncs: with three
workers between tracks at once, the third connection was closed and its next track paid a
TLS handshake — 0.7 to 2 s against the CDN, which speaks HTTP/1.1. Measured against the
real CDN: one or two redials per album at the default, none at the worker count
(`TestWorkersKeepTheirConnections`).

**Only what the call itself wrote is resumed.** `downloadWithProgress` deletes whatever is
at `dest` before the first attempt: when the name repeated from one run to the next
(`.NN.tmp` by position), a `kill -9` left the `.tmp` and resuming it spliced bytes from
another file with a size that added up. With a random name nothing is found there, and the
other side of it is that **a killed run's `.qobuz-dl-*.tmp` is never reused or removed**:
it stays until the user deletes it. No sweep, for the reason under "Download directory". **A track that does not reach its final name is a failure**, not
a warning: `tagAndRename` returns the `Rename` error, or it would be in the DB without being
on disk. **`downloadExtra` writes to `.tmp` and renames**: an existing `cover.jpg` is not
requested again, so an error page or a cut-off download would stay forever.

### What is on disk costs no link

A run again must not spend `track/getFileUrl` requests on what it already has: they are
what a block is guessed to count (see "Delay between tracks"). Where a track goes depends
on the format a link reports — bit depth and sampling rate are in the default folder
name, and the extension follows the bytes — so finding a file used to need a link:

- **a loose track** (playlist, csv, track URL) asked for its link and its `track/get`
  first and looked on disk after: a playlist run again cost two requests per track;
- **an album** asked for one link to name its folder: one request per album, a hundred
  for a discography downloaded long ago.

`album/get` does not replace the link: `maximum_bit_depth` is the best the album exists
in, not what this `-q`, this subscription or a fallback is served. A guess from it that
is wrong looks in a folder that is not there and downloads the album again.

So the DB records what the link said (`db.go`; lines are appended, the last one counts):

- `<id> TAB <layout> TAB <path>`: a track and the file it is in. `skipKnownTrack` skips
  a loose track **before any request** when the path was recorded for a loose track of
  a run with the same `-q`, folder format and track format **into the same directory**
  (`looseLayout`), and the file is there. Anything else — another quality, the same
  track in its album's folder or in another playlist's — and this run would write a
  file of its own: it goes the long way, as before.
- `album=<id> TAB <layout> TAB <format> TAB <bit depth> TAB <rate>`: the format an
  album was delivered in. `albumFormat` uses it instead of the link **only when, with
  it, every track is in the DB and on disk** (`haveWholeAlbum`). With a track left to
  download the link is asked for: what Qobuz serves can change, and a folder named
  after last time's answer would hold something else. `album/get` is still sent, and
  `album.json` and the extras are written as on any run.
- `<id>` alone, as every line was: still a downloaded track. **The first run after
  finds it the long way and records the rest**, so the run after that is the free one.
- A dry run reads the records and writes none. `--no-db` has none: every track on disk
  costs its link again.
- The layout is a hash of the settings (`layoutKey`). An older binary reads a new line
  as an id it does not know: it asks for that track's link, finds the file and leaves it.
- Tests: `TestIntegration_LooseTrackOnDiskAsksNothing`,
  `TestIntegration_AlbumOnDiskAsksForNoLink`, `TestDownloadDBLines`, the "again" cases
  of `TestIntegration_DelayBetweenTracks`. **Not measured**: a real library.

### The usage ledger (`usage.log`, `qobuz-dl usage`)

Asked for by the user, 2026-12-06: know how much a run asks of Qobuz, and later cap it.
**What Qobuz counts is a guess**: the audio comes from a CDN that is sent no credentials,
so the guess is the `track/getFileUrl` requests of an account. **Only their number**: a
listener who skips through long tracks is granted hours of audio in minutes, so a
track's length says nothing (pointed out by the user), and the ledger does not hold it.

- **One line per request sent**, `<RFC 3339 time, UTC> TAB <track id> TAB <format_id>`,
  appended to `usage.log` in the config directory, mode 0600. Whatever the answer:
  Qobuz saw the request. The track id is there to tell 300 requests for 300 tracks
  from 300 for 100 with fallbacks.
- **Counted in the client, not in the downloader**: `api.Client.OnFileURL` is called by
  `GetTrackURL` as the request goes out, so the fallbacks, the renewed links, the dry
  run, `meta` and **the secret check of `CfgSetup`** are all in, and a new caller cannot
  be forgotten. Not when the client has latched on a block: nothing is sent then.
  `initDownloader` opens the ledger and sets the hook before the first request.
- **A dry run writes it.** It is the one exception to "writes nothing" (decided by the
  user, 2026-12-06): the requests are made, and it is the config directory's file, not
  the download directory's.
- **A failure to write does not stop a download**: `Ledger.Err` keeps the first one and
  `endRun` says so once the bars are down (`warnLedger`). Nothing may be printed before.
- `qobuz-dl usage` only reads: the ledger, and `config.ini` for the daily budget if
  there is one. No login, and no config is made. `--purge` leaves the ledger.
- Never pruned: about 25 bytes a request. Two runs at once append whole lines
  (`O_APPEND`); each counts the other's requests only as of its own start.
- Tests: `TestLedger`, `TestReadSkipsWhatItCannotRead`, `TestRecordFailureIsKept`,
  `TestRecordFromSeveralGoroutines`, `TestCountAndReport`, `TestOnFileURL`,
  `TestIntegration_EveryLinkIsToldToTheClientHook`, `TestUsageCommand`. **Not covered**:
  that `initDownloader` sets the hook (it logs in to the real API), and `warnLedger`.

### Daily budget (`--daily-budget N`, `daily_budget` in `config.ini`)

Asked for by the user, 2026-12-06: stop a run once N `track/getFileUrl` requests were
made in the last 24 hours, counted from the ledger. Off by default: **no number is known
to be safe**, and 200 is only what was suggested to the user (a heavy listener's day).
There is **no hourly budget** on purpose: `--delay` already bounds the rate, and the
count that matters is guessed to be the day's and the week's.

- **A rolling 24 hours** (`ledger.Day`), not the calendar day, which allows two budgets
  either side of midnight. `Ledger.Check` returns a `*ledger.BudgetError` with the count
  and **when room for one more comes**: when the `used-limit+1`th oldest is a day old.
- **Checked once per track, before its first link**: `checkBudget`, at the top of
  `fileURL`. `fileURL` is the first link of a track in every flow (the album's format
  probe, `resolveLinks`, the dry run's loop, `prepareTrack`); `fileURLAt` and
  `fileURLBelow` — a renewed link, a fallback — are not checked, so **a track that was
  started is finished** and the count can end a few over. A track that needs no link
  (see "What is on disk costs no link") is not held back by a spent budget.
- **It stops the run, it does not wait**: the wait could be most of a day.
- **The error travels like `BlockedError`**, and `stopsRun(err)` is what the loops that
  carry on past a failure ask (`isBlocked || isOverBudget`). What differs:
  - **nothing is a failure.** `resolveLinks` drops the bars without a line; a batch
    marks the entry `notReached` and keeps the error there (`batchStopped`), so a csv
    does not list it in its report; `downloadAlbum` returns the error alone, with
    neither "Completed" nor "INCOMPLETE"; the dry run does not count it as unavailable.
  - `downloadURLs` prints it once, in yellow, as `Stopped:`, not as `Error:`.
  - **Nothing remembers it but the error** (the client latches a block; nothing latches
    a budget, which can free up while the `tui` command is open). So `endRun` takes the
    run's error: `exitIfOverBudget` prints the notice last and exits **3** (decided by
    the user: a script must tell "come back later" from a failure).
- **`downloadAlbum` returns before naming a folder** when the format probe was stopped
  (`urlAnswers.stopped`): the format would be "Unknown" and the folder named after
  nothing. That holds for a blocked account too, which used to get that far.
- **Every stop gives back its turn** (`pace.release`): with a delay set, the next album
  would wait for ever for a track that never started.
- **Before login**: `initDownloader` checks first and returns the error, since logging
  in costs a request (the secret check). **Not for the `tui` command** (`cliFlags.Shell`):
  it would open with no session and the advice to log in. There the error is the
  footer's line when a download is tried.
- The pause of `--delay` before the track that is stopped is still waited out: the
  check sits after it. Not fixed.
- Tests: `TestCheck`, `TestIntegration_DailyBudget` (every flow, the resumed run, the
  turn given back), `TestStopsRun`, `TestDailyBudgetStopsBeforeLogin` (flag, config,
  status 3), `TestUsageCommand`. **Not covered**: the notice after a run that stopped
  midway and the `Daily budget:` line (both need a login), the `tui` command, `fun`.
  **Not measured**: any of it against Qobuz.

### Delay between tracks (`--delay N`, `delay` in `config.ini`)

Asked for by the user, 2026-12-06, after their account was blocked: lower the rate at
which a run asks Qobuz for tracks. **Nobody outside Qobuz knows what triggers a block**;
the guess is the number of `track/getFileUrl` calls over hours and days, and nothing
here was measured against it. It is off by default.

- **End to start, not start to start**: a track ends, the pause runs, and only then is
  the next track's link asked for. So the tracks go **one at a time** — `New` sets
  `Workers` to 1 whatever was asked — and a link is used the moment it is granted. One
  audio download at a time, each after its own link, is what a player does.
- **Each pause is drawn between N/2 and 3N/2** (`jitterDelay`): the average is N, and
  no two requests are a fixed interval apart. The jitter is cheap; the rate is the point.
- `pacer` (`pace.go`) is nil without a delay and every method of a nil pacer does
  nothing. A pipeline's resolver calls `start` before a track's first request (it waits
  for the slot the track before holds, then for the pause); the worker calls `finish`.
  **Every `start` is paired with one `finish` or one `release`**, on every path out of
  the resolver, or the next album waits for ever. `release` is for a track that asked
  nothing of Qobuz (a repeated playlist entry): no pause is owed.
- **Inside one track nothing is paused**: a quality fallback, a renewed link, a retry.
- **A track that asks for its link and downloads nothing still owes the pause**: one
  on disk that the DB does not place, one Qobuz does not serve, every track of a dry
  run. The request is what is being spaced out, not the bytes. **One the DB finds on
  disk asks nothing and owes none** (`release`), except a csv row: its search went out.
- **Between albums too**: `downloadAlbum` pauses before `album/get` and marks on the way
  out, so an artist whose albums are all skipped does not send one `album/get` after
  another. After a track that mark changes nothing: a second `mark` replaces the first.
- The flag is `-1` when not given: `--delay 0` turns off a `delay` set in `config.ini`.
- **A pause is counted down** (`waiting 4s`, whole seconds rounded up), or the run looks
  hung. The run also says once, before it starts, what it will do.
  - Bars: `pause` and `start` take the id of the track that waits, and its bar asks
    `pace.remaining` on every repaint; it shows the countdown where its figures go
    (`hiddenWhile`: mpb's `OnPredicate` asks once, when the bar is built). Only an
    album's tracks have a bar before their turn. **Between albums and between loose
    tracks the CLI shows nothing**: no bar is there yet to say it.
  - TUI: `pacer.onWait` sends `ui.MsgWaiting{Until}` and the footer counts down, for
    every wait. Nothing is active during one, so the message itself keeps the ticks going.
  - A dry run shows nothing: its plan is the output.
- **Not covered by the pause**: the pages of an artist, label or playlist, the searches
  of `lucky` and `fun`, login. A csv's search goes out after its entry's `start`, so it
  is spaced like the rest.
- Tests: `TestIntegration_DelayBetweenTracks` asserts the order of requests and pauses
  for each flow, with the pacer's `sleep` replaced so it does not wait;
  `TestIntegration_DelayStopsOnCancel`, `TestJitterDelay`. The countdown:
  `TestIntegration_WaitNamesTheTrackWaiting`, `TestBarCountsTheWaitDown` (real bars),
  `TestFooterCountsTheWaitDown`. The flag and the config key are not covered, nor a
  real wait, nor that the downloader sends `MsgWaiting`.

### Authentication and config

**A network error never carries the URL.** `*url.Error` prints the whole URL, and login puts
the token in the query: `doRequest` and `downloadWithProgress` keep only the cause
(`TestRequestErrorsHideTheQuery`).

Password authentication is broken (401 since April 2026). Two routes:
1. **OAuth** (`qobuz-dl oauth`): a local server captures the redirect with
   `user_auth_token=` or `code_autorisation=` (with `code` as fallback). Works end to end.
2. **Token** (`qobuz-dl --reset`): paste user_id + user_auth_token from DevTools.

`loadOrInitConfig(skipCredentials)` in `flags.go`: if there is a `config.ini` it loads it;
if not, with `false` it calls `config.Reset()` (asks for credentials) and with `true`
`config.InitConfig()` (preferences only). `initDownloader` passes `false`; `runOAuth` passes
`true` and saves the token with `config.SaveToken`. `runLyrics` uses `config.Load()` directly.

**Never ask for user_id/token in `oauth` or in `lyrics`.**

**When auth fails, the printed advice is the user's only way out: it has to be the right
one.** Examples that already went wrong: a `--token` flag that did not exist was advertised,
and a free account (`IneligibleError`) was told "use `--reset`", which fixes nothing because
the credentials are correct. The token route propagates the error as-is, with no advice.

**A blocked account stops the run, and says so last.** Qobuz answers 403 with
`error_code: USER_BLOCKED` on every endpoint once it has blocked an account (reported by
the user, 2026-12-05; the web player is refused the same way). It used to come back as
`HTTP 403: {…}`, once per track, after a fallback through every lower quality.

- `doRequest` returns `*api.BlockedError` for it, **before** the login's own reading of the
  status: the credentials are fine, and "use `--reset`" would loop the user through them.
  `oauthLogin` returns it without its token-auth advice for the same reason.
- **A blocked account can still log in** (seen 2026-12-05): the first refusal was then the
  secret check's own `track/getFileUrl`, and `CfgSetup`, which threw the error away, said
  "Can't find any valid app secret. Reset your credentials". It returns the block now, and
  does not try the next secret (`TestUserBlocked_AfterLogin`).
- **The client latches**: after the first one, every call but a login (`isLogin`) fails at
  once without a request. A login is still sent, and one that works clears the latch: that
  is how the `tui` command, which lives on, learns the block is over.
- The loops that carry on past a failure stop on `isBlocked`: `fileURL`/`fileURLBelow` (no
  lower quality), `resolveLinks`, `downloadTrackBatch`, `downloadAlbumCollection`,
  `downloadURLs`. `downloadAlbum` returns the error alone, not an `INCOMPLETE` block. The
  latch is what stops the requests; the stops are what keep it to one line.
- **The CLI asks the client, not the error**: `dl` prints failures and exits 0, `csv` counts
  them. `exitIfBlocked` prints the `ACCOUNT BLOCKED` notice last and exits 1.
- **The `tui` command opens on it**: `Backend.Blocked()` gives the one line, which is the
  footer of the first frame, and the header says `✗ account blocked` for as long as it
  holds — in place of the session state, since a blocked account can be signed in. It
  used to show only when the first download failed, with the advice to log in
  (`TestShellOpensOnABlockedAccount`, `TestTUIBackendReportsABlockedAccount`).
- Tests: `TestUserBlocked`, `TestIntegration_BlockedAccountStopsTheAlbum`,
  `TestIntegration_BlockedAccountStopsTheRun`. The notice itself, the batch and the
  collection stops are not covered.

### `lyrics`

- LRCLIB: `GET /api/get?track_name&artist_name&album_name&duration`. Prefers `syncedLyrics`
  over `plainLyrics`; 404 = no lyrics (not an error); 429 = one retry after `retryDelay`;
  `duration` is omitted if it is 0. 500 ms between requests (`StepDelay`).
- MP3 duration: `TLEN` → Xing/Info header → CBR estimate.
- `Run` → `runWithClient(dir, client)`: the client is injected as a parameter for tests.
- Skips files that already have an `.lrc`.

## Tests

### Rules

- Stdlib only, offline, table-driven, subtests with `t.Run`.
- Injection by parameter (`Run` → `runWithClient`), not with global clients.
- Fakes (`fakeFLAC`, `fakeMP3`) live in `*_test.go`.
- Before adding a test: check whether one already exists and extend its table.
- `cmd/qobuz-dl` shows 0 % coverage because its tests are black-box: they build the binary
  and run it as a subprocess.

### Techniques we use

- **Validate a test with mutations**: break the line on purpose and check that the test
  fails. A test that stays green with broken code proves nothing.
- **Assert on the effect itself.** Example: that the DB skips a track is not proven by
  seeing it is not re-downloaded (the `os.Stat` in `downloadAndTag` already prevents that),
  but by seeing that `track/getFileUrl` is not called.
- **Throwaway differential test** for refactors whose result can break silently: copy the
  old version as `xxxOld` into a `zz_diff_test.go`, compare with random inputs and **delete
  it before committing**.
- **Integration** (`integration_test.go`): fake Qobuz server + `rewriteTransport`, injected
  with `api.NewWithHTTP(appID, secrets, hc)` (the `baseURL` in `api` is a const).

### Traps already stepped on

- **Encodings: always use a non-ASCII character.** `string(b)` reinterprets the bytes as
  UTF-8, it does not convert from Latin-1: `Café` came out as `"Caf\xe9"`. The right way is
  `rune(b)` byte by byte. ASCII tests hid it.
- **Alignments: walk every offset.** A single datum can land on a boundary by chance
  (120 3-byte runes trimmed to 246 bytes, a multiple of 3).
- **A complete table does not cover a render site that does not consult it.** Compare real
  output.
- **`-race` locally.** CI runs `go test -race` and was red for four pushes in a row without
  anyone noticing: `stallConn.Read` read the global `stallTimeout` from the `net/http`
  goroutine, which outlives the subtest, while `t.Cleanup` restored it. A global that a test
  adjusts must not be read from goroutines that do not belong to the test; capture it when
  constructing the object. After every push, `gh run list`.
- **`defer cancel()` is no use if you first wait for whoever needs it.** `runDisplay` waited
  on `<-errc` with the `cancel` deferred, so leaving `--tui` did not stop the download.
  That is why `runUnderScreen` cancels as soon as `show` returns.
- **Never a numeric id with `%v`.** JSON decodes to `float64` and `%v` gives `1.2345678e+07`.
  In `downloader` use `idStr`; `extractUserInfo` converts it separately (`api` cannot import it).
- **Documentation is tested too**: `TestAdvertisedFlagsExist` and
  `TestREADMEPlaceholderParity` exist because the docs advertised things that did not exist.

### CI (`.github/workflows/ci.yml`)

`gofmt -l .` empty → `go vet ./...` → `go test -race -cover ./...`.

**`go 1.26` has no patch version on purpose.** `setup-go` (CI and release) reads that line:
with a fixed patch it installs exactly that one (that is how builds were using 1.24.0, with
32 stdlib vulnerabilities); without a patch it installs the latest 1.26.x. The `toolchain`
line is for local use: without it `GOTOOLCHAIN=auto` looks for a `go1.26` that does not exist.

### Benchmarks

- `go test ./internal/downloader -run '^$' -bench E2E -benchtime 1x -count 6`: album and
  playlist against the fake Qobuz with `apiDelay` (180 ms, measured) and `audioRate`. Compare
  with `benchstat` against a previous run. `t.TempDir()` lands on tmpfs: to measure disk,
  set `TMPDIR`.

## Measured and discarded

So it does not get investigated again:

- **Our own CPU** (JSON to `map`, names, tags, bars, DB, `stallConn`'s per-`Read` deadline,
  locks): all the work for an album adds up to < 1 ms against seconds of network (names
  5.5 µs, tags 3.5 µs, decoding a 12-track album 151 µs). The bottleneck is how we wait for
  the network.
- **`lyrics` in parallel**: no. It runs serially at 75–92 req/min and LRCLIB asks for
  sequential requests, ~90/min with its own User-Agent (`lrclib.net/docs.txt`).
- The 32 KB `io.Copy` buffer per attempt and the `mpb` closures per `Read`: garbage
  (~1 MB per album), not RSS.
- The RSS of `--version` (8.4 MB) is almost all binary pages. To separate our own memory
  from shared memory use `RssAnon`/`RssFile` in `/proc/<pid>/status`, not `/usr/bin/time`.
- "LRCLIB does not reuse the connection after a 404": false. It speaks HTTP/2 and the
  connection is reused (seen with `httptrace`).
- Cognitive complexity: it is penalized by **nesting**, not by the number of passes.
  Collapsing passes did not lower it; pulling the inner work out into a function did.
  Highest value today: `pickBest` (14).
- `bundle.js` does not hang, it is slow: 9.5 MB uncompressed even when gzip is requested,
  between 2 and more than 35 s over 12 downloads, with both IPs of `play.qobuz.com`. `curl`
  and Go take the same. That is why `oauth` warns about the wait, and a Ctrl+C there aborts
  instead of falling back to the config.
- **Last.fm removed** (2026-09-23): the XSPF 1.0 API always returned 404. If it comes back,
  let it be with the 2.0 API and an `api_key` in `config.ini`.
