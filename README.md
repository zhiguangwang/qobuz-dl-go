# qobuz-dl-go

Download your Qobuz music to your computer — albums, tracks, playlists, whole
discographies — in CD or Hi-Res quality, with cover art, correct tags and
optional synced lyrics.

A rewrite in Go of [vitiko98/qobuz-dl](https://github.com/vitiko98/qobuz-dl).
One self-contained binary, nothing else to install.

**You need:** a Qobuz account with an active subscription. Free accounts can
browse and search, but Qobuz will not let them download tracks.

---

## Quick start

### 1. Install it

The easiest way is to download the ready-made program: no Go, no compiling.
Open the [latest release](https://github.com/zhiguangwang/qobuz-dl-go/releases/latest)
and download the file for your system:

| Your system | File to download |
|---|---|
| Windows (64-bit) | `qobuz-dl-windows-amd64.exe` |
| macOS, Apple Silicon (M1 and newer) | `qobuz-dl-darwin-arm64` |
| macOS, Intel | `qobuz-dl-darwin-amd64` |
| Linux, x86-64 (most PCs) | `qobuz-dl-linux-amd64` |
| Linux, ARM 64-bit (e.g. Raspberry Pi 4/5 with a 64-bit OS) | `qobuz-dl-linux-arm64` |

Put it in a folder of its own, then follow the steps for your system.

#### Windows

1. Rename the file to `qobuz-dl.exe`. File Explorer hides the `.exe` by
   default, so there it shows as `qobuz-dl-windows-amd64`: rename that to
   `qobuz-dl` and the `.exe` stays.
2. Open a terminal in that folder: click the File Explorer address bar, type
   `powershell` and press Enter.
3. Check that it runs:

   ```powershell
   .\qobuz-dl.exe --version
   ```

> [!IMPORTANT]
> Every command in this README is written as `./qobuz-dl ...`. On Windows,
> type `.\qobuz-dl.exe ...` instead — for example `.\qobuz-dl.exe oauth`.

#### macOS

Not sure which Mac you have? Apple menu → **About This Mac**: "Chip Apple M…"
is Apple Silicon, "Processor … Intel" is Intel. Then, in Terminal:

```bash
cd ~/Downloads                        # or wherever you put the file
mv qobuz-dl-darwin-arm64 qobuz-dl     # qobuz-dl-darwin-amd64 on an Intel Mac
chmod +x qobuz-dl
xattr -d com.apple.quarantine qobuz-dl
./qobuz-dl --version
```

`chmod +x` makes the file runnable (downloads lose that permission). The
`xattr` line removes the "downloaded from the internet" mark, without which
macOS refuses to open a program from an unregistered developer. If it answers
`No such xattr`, the mark wasn't there and nothing needs doing.

#### Linux

Not sure which file? `uname -m` prints `x86_64` for amd64 and `aarch64` for
arm64. Then:

```bash
mv qobuz-dl-linux-amd64 qobuz-dl      # qobuz-dl-linux-arm64 on ARM
chmod +x qobuz-dl
./qobuz-dl --version
```

<details>
<summary>Or build it from source</summary>

You need [Go 1.26+](https://go.dev/dl/). Get the code with `git clone` as
below, or without Git: **Code → Download ZIP** on the GitHub page, then unzip
it (the folder is called `qobuz-dl-go-main`) and open a terminal inside it.

Linux and macOS:

```bash
git clone https://github.com/zhiguangwang/qobuz-dl-go.git
cd qobuz-dl-go
go build -o qobuz-dl ./cmd/qobuz-dl/
```

Windows, in PowerShell — note the `.exe`, without it Windows won't recognise
the file as a program:

```powershell
git clone https://github.com/zhiguangwang/qobuz-dl-go.git
cd qobuz-dl-go
go build -o qobuz-dl.exe ./cmd/qobuz-dl/
```

This adds one new file, `qobuz-dl` (`qobuz-dl.exe` on Windows), next to the
source code. The source files stay where they are; the program doesn't need
them, so you can move that one file wherever you like.

</details>

### 2. Log in

```bash
./qobuz-dl oauth
```

The first run asks three simple questions (where to save music, folder name,
audio quality — pressing Enter accepts the defaults). Then it prints a Qobuz
login link and waits. Copy that link into your browser and log in, leaving the
terminal open: the program catches the login by itself and saves the token, so
you don't have to do this again.

<details>
<summary>If the browser login doesn't work</summary>

Qobuz sometimes shows a 404 page after login. Copy the URL of that page from
the address bar and pass it in:

```bash
./qobuz-dl oauth "https://www.qobuz.com/...paste-the-whole-url..."
```

Still stuck? You can enter your credentials by hand with `./qobuz-dl --reset`.
It asks for a `user_id` and a `user_auth_token`, which you find like this:

1. Log in at [play.qobuz.com](https://play.qobuz.com) in your browser
2. Press F12 → **Application** tab → **Local Storage**
3. Open the `localuser` entry and copy the `id` and `userAuthToken` values

</details>

### 3. Download something

Copy an album URL from the Qobuz website and paste it after `dl`:

```bash
./qobuz-dl dl https://www.qobuz.com/us-en/album/.../abc123
```

Files land in the folder you chose during setup (by default a
`qobuz-downloader` folder inside the one you run the command from), one
folder per album:

```
Radiohead - In Rainbows (2007) [24B-96kHz]/
  01. 15 Step.flac
  02. Bodysnatchers.flac
  album.json
  cover.jpg
  description.txt
```

`description.txt` is Qobuz's own text about the album, saved when it has one.
`album.json` is everything Qobuz says about the album, as it was received and
indented for reading: kept so the album can be worked on later (re-tagged,
say) without asking Qobuz again. A later run replaces it with the current
answer.

That's it. Everything below is optional.

### Don't like typing commands?

Then skip them. This opens the whole program as a menu:

```bash
./qobuz-dl tui
```

Search, queue things up, download, fetch lyrics, change settings — all with the
arrow keys, no commands to remember. It's the same program, just a different
way in, and you can log in from the menu too. See [Full-screen
mode](#full-screen-mode) for what's on each screen.

One catch: it needs a real terminal window. If you run it from a script or a
cron job it will stop with `could not open a new TTY` — use the regular
commands there.

---

## Options go anywhere

Write them before the command, after it, or after its arguments — all three
work:

```bash
./qobuz-dl -q 27 dl https://...
./qobuz-dl dl -q 27 https://...
./qobuz-dl dl https://... -q 27
```

This needs v1.6.0 or newer. Up to and including v1.5.0 only the
first form worked and the other two were silently ignored, which tripped up
everybody who tried them — if a setting seems to have no effect, that is why.

As usual, a literal `--` ends the options: everything after it is treated as an
argument even if it looks like a flag.

---

## What you can download

Paste any of these URLs after `dl` — one at a time or several at once:

| You paste | You get |
|---|---|
| An album URL | The whole album |
| A track URL | That single track |
| An artist URL | That artist's full discography |
| A label URL | Everything from that label |
| A Qobuz playlist URL | Every track in the playlist |

```bash
# Several at once
./qobuz-dl dl https://www.qobuz.com/album/... https://www.qobuz.com/track/...
```

Don't have a URL? Search from the terminal instead:

```bash
# Download the best-matching album for a search
./qobuz-dl lucky "Radiohead In Rainbows"

# Download the top 3 matching albums
./qobuz-dl --lucky-n 3 lucky "Radiohead"

# Search for tracks instead of albums
./qobuz-dl --lucky-type track lucky "Paranoid Android"
```

---

## Common tasks

```bash
# Best available quality (Hi-Res 24-bit)
./qobuz-dl -q 27 dl https://www.qobuz.com/album/...

# Save somewhere else, just this once
./qobuz-dl -d ~/Music dl https://www.qobuz.com/album/...

# Save into the folder you're in, without a qobuz-downloader/ in between
./qobuz-dl -d . dl https://www.qobuz.com/album/...

# Put the cover art inside the audio files (for players that want it embedded)
./qobuz-dl --embed-art dl https://www.qobuz.com/album/...

# Grab an artist's discography, skipping singles and EPs
./qobuz-dl --albums-only dl https://www.qobuz.com/interpreter/...

# ...and also skip live albums and compilations
./qobuz-dl --albums-only --smart-discog dl https://www.qobuz.com/interpreter/...

# Faster: 6 tracks downloading at the same time instead of 3
./qobuz-dl --workers 6 dl https://www.qobuz.com/album/...

# Slower on purpose: one track at a time, with a pause of 2.5 to 7.5 seconds between tracks
./qobuz-dl --delay 5 dl https://www.qobuz.com/interpreter/...

# Full-screen view with per-track bars, speed and ETA (works with dl, lucky, csv)
./qobuz-dl --tui dl https://www.qobuz.com/album/...

# See what would be downloaded, and where, without downloading anything
./qobuz-dl --dry-run dl https://www.qobuz.com/album/...

# Read the metadata Qobuz sends for an album, without downloading it
./qobuz-dl --dry-run --debug http.log dl https://www.qobuz.com/album/...
```

### Metadata only

To get `album.json` for albums you downloaded before it existed, or to refresh
it, without downloading anything else:

```bash
./qobuz-dl meta https://www.qobuz.com/us-en/album/.../abc123
```

It goes into the folder a download would use, so run it with the same `-d`,
`-q` and `--folder-format` you downloaded with. It takes album, artist and
label URLs; a track or a playlist has no `album.json` and is refused.

If the album's folder has another name (you renamed it, or downloaded it with
other settings), that would create a second folder beside it. `--no-folder`
writes `album.json` straight into the directory you give with `-d` instead:

```bash
cd "Radiohead - In Rainbows"
qobuz-dl meta --no-folder -d . https://www.qobuz.com/us-en/album/.../abc123
```

It takes one album URL, and the directory must already exist. Without `-d`
the file goes into your download directory itself.

### Audio quality

| Use `-q` | What it is |
|---|---|
| `5` | MP3 320 kbps |
| `6` | FLAC, CD quality (16-bit / 44.1 kHz) — **default** |
| `7` | Hi-Res, up to 24-bit / 96 kHz |
| `27` | Hi-Res, above 96 kHz — the maximum |

Ask for a quality the album doesn't have and you automatically get the next
best one instead, so `-q 27` is a safe default for "give me the best there is".
Use `--no-fallback` if you'd rather it skip the album than downgrade.

---

## Full-screen mode

```bash
./qobuz-dl tui
```

That opens the whole program in one screen — no commands to remember. Arrow
keys move, Enter chooses, Esc goes back, `q` quits:

```
╭────────────────────────────────────────────────────────────────────╮
│ ◈ QOBUZ-DL                           ○ not signed in  │  queue 0   │
╰────────────────────────────────────────────────────────────────────╯

  FIND
   ♫  Search albums  ·  search Qobuz and add to the queue
   ♪  Search tracks
   ◈  Search artists
   ≡  Search playlists

  QUEUE
   +  Add URL
   ▤  View the queue
   ⬇  Download the queue

  TOOLS
   ♬  Lyrics (.lrc)
   ⇪  Import CSV
   ⚙  Settings
   ✖  Clear history

  SESSION
   ⚿  Log in (OAuth)
   ⏻  Quit

──────────────────────────────────────────────────────────────────────
  ↑↓ move   ⏎ choose   esc back   q quit
```

### Language

The interface is in English. For Spanish, add one line to your config file
([where it is](#settings)):

```ini
lang = es
```

Anything else — no line at all, or a language that isn't translated — leaves it
in English. Only the full-screen interface is translated; the regular commands
are English only.

The indicator top-right tells you where you stand: `○ not signed in` until you
log in, and how many items are queued. The highlighted row explains itself in the
line next to it.

Search results are a checklist: `space` marks the ones you want, `Enter` adds
them to the queue. Queue up as much as you like from as many searches as you
like, then pick **Download the queue** and watch the per-track bars. `Ctrl+C`
during a download cancels that download and returns you to the menu; from the
menu it exits.

**Logging in** is in the menu. Picking it drops out of the full-screen view,
runs the ordinary OAuth flow — the one that prints a URL and waits for your
browser — then returns to the menu with your session live. The screen flips out
and back; that is expected. `./qobuz-dl oauth` from the command line still works
and does exactly the same thing.

You can open `tui` without being logged in: the menu is where the login lives,
so it would be no help to refuse to start. Anything needing Qobuz says so in
the footer until you log in. Fetching lyrics works either way — LRCLIB is
public.

## Interactive mode (line based)

`./qobuz-dl fun` is the older text prompt, still there if you prefer typing
commands to navigating menus:

```
qobuz > sa radiohead          search albums
qobuz > st paranoid android   search tracks
qobuz > sr radiohead          search artists
qobuz > sp workout            search playlists
qobuz > dl https://...        add a URL to the list
qobuz > q                     show the list
qobuz > rm 2                  remove item 2
qobuz > go                    download everything
qobuz > exit                  quit
```

After a search, type the numbers of the results you want (e.g. `1 3 5`) to add
them to the list. `help` shows every command.

---

## Synced lyrics

Adds karaoke-style `.lrc` lyrics files to a music library, so players like
Navidrome, Jellyfin or Plex can show lyrics scrolling in time with the song.

```bash
# Your qobuz-dl download folder
./qobuz-dl lyrics

# Any other music folder
./qobuz-dl lyrics ~/Music
```

It scans every FLAC and MP3 in the folder and its subfolders, and writes a
lyrics file next to each song (`01. Song.flac` → `01. Song.lrc`).

Worth knowing:

- **Works on any music**, not just Qobuz downloads — it doesn't even need you
  to be logged in. Lyrics come from the free [LRCLIB](https://lrclib.net)
  database.
- **Safe to re-run.** Songs that already have a lyrics file are skipped
  instantly, so you can run it again after every new download.
- **Not every song has lyrics.** Missing ones are listed at the end; the rest
  still get theirs.
- **The folder must already exist** — unlike downloading, this command won't
  create it.

---

## Importing playlists from Spotify, Apple Music, etc.

Use the free [TuneMyMusic](https://www.tunemymusic.com/) to export any playlist
as a CSV file, then hand that file to qobuz-dl:

```bash
./qobuz-dl csv my_playlist.csv

# Hi-Res, and write down anything that couldn't be downloaded
./qobuz-dl -q 27 --failed skipped.csv csv my_playlist.csv
```

Each song is searched on Qobuz and downloaded. At the end you get a summary:

```
=== CSV Batch Summary ===
  Total processed: 50
  Downloaded:      45
  Not found:        3
  Errors:           2
  Failed tracks saved to: skipped.csv
```

The `--failed` file lists what didn't work and why, so you can look those few
up by hand.

---

## Troubleshooting

**Windows asks which program to open `qobuz-dl` with, or the browser tries to download it**
The file is missing its `.exe` ending, so Windows doesn't see it as a program.
Rename it to `qobuz-dl.exe` and run `.\qobuz-dl.exe oauth`. When building from
source, use `go build -o qobuz-dl.exe ./cmd/qobuz-dl/`.

**macOS says the program can't be opened or its developer can't be verified**
Run `xattr -d com.apple.quarantine qobuz-dl` in its folder, then try again.

**"Free accounts are not eligible to download tracks"**
Your Qobuz plan doesn't include downloads. A paid subscription is required —
this isn't something the tool can work around.

**Login stopped working / "unauthorized" errors**
Tokens expire. Run `./qobuz-dl oauth` again.

**A flag seems to do nothing**
Check your version with `./qobuz-dl --version`. Up to v1.5.0, options only
worked before the command and anything after it was silently ignored. Update,
or put the options first. See [Options go anywhere](#options-go-anywhere).

**Nothing downloads, everything is "skipped"**
qobuz-dl remembers what it already downloaded and won't fetch it twice. To
force it:

```bash
./qobuz-dl --no-db dl https://...   # ignore the memory this once
./qobuz-dl --purge                  # forget everything permanently
```

**Where did my files go? / What are my settings?**

```bash
./qobuz-dl --show-config
```

**I want to start over**
`./qobuz-dl --reset` re-runs the whole setup.

---

## Settings

Your answers from the first run are saved in a config file you can edit by hand:

- **Linux**: `~/.config/qobuz-dl/config.ini`
- **macOS**: `~/Library/Application Support/qobuz-dl/config.ini`
- **Windows**: `%APPDATA%\qobuz-dl\config.ini`

If the `XDG_CONFIG_HOME` environment variable is set, it wins on all three:
`$XDG_CONFIG_HOME/qobuz-dl/config.ini`.

Run `./qobuz-dl --show-config` to see where it is and what's in it, or
`./qobuz-dl --reset` to answer the setup questions again.

### Renaming folders and files

Folder and file names are built from a template. The defaults:

```
folder_format = {artist} - {album} ({year}) [{bit_depth}B-{sampling_rate}kHz]
track_format  = {tracknumber}. {tracktitle}
```

Which produces `Radiohead - In Rainbows (2007) [24B-96kHz]/01. 15 Step.flac`.
Change them in the config file, or per run with `--folder-format` /
`--track-format`. Available pieces:

In `folder_format`: `{artist}` `{album}` `{year}` `{bit_depth}`
`{sampling_rate}` `{format}`

In `track_format`: `{tracknumber}` `{tracktitle}` `{artist}` `{albumartist}`
`{bit_depth}` `{sampling_rate}` `{version}`

When Qobuz says a track belongs to a larger work, as on classical albums,
`{tracktitle}` puts the work first: `01. Il Barbiere di Siviglia - Overture.flac`
rather than `01. Overture.flac`. The title tag written into the file gets the
same name. A title that already names the work is left alone, however the
two are spaced and punctuated.

`{tracknumber}` has as many digits as the longest disc of the album needs:
`1` on a disc of up to nine tracks, `01` up to 99, `001` from 100 on. The
`Disc N` folders of a multi-disc album are numbered the same way, `Disc 01`
once there are ten. Tracks from a playlist, a CSV or a track URL always get
two digits.

A `track_format` must contain `{tracknumber}` or `{tracktitle}` — without one
every track of an album would resolve to the same filename. Anything outside
these lists is rejected at startup, naming the offending placeholder.

MP3 downloads (`-q 5`) have no bit depth or sampling rate, so a format asking
for `{bit_depth}` or `{sampling_rate}` is replaced by a default one for that
run — including any subfolder structure you configured. The run says so when it
happens. Use `{format}`, which reads `FLAC` or `MP3`, to keep your own template
at every quality.

#### Characters a file name cannot have

Some characters in a title cannot be part of a file or folder name. Each one
is replaced by what you would write instead, on every system, so a library
looks the same on Windows, macOS and Linux:

| In the title | In the name | Example |
|---|---|---|
| `:` followed by a space | ` - ` | `Dvořák: Rusalka` → `Dvořák - Rusalka` |
| `:` anywhere else | `-` | `12:30` → `12-30` |
| `:` at the end | removed | `Prelude:` → `Prelude` |
| `"` | `'` | `"Italian"` → `'Italian'` |
| `/` `\` `\|` | `-` | `AC/DC` → `AC-DC` |
| `?` | removed | `Who Are You?` → `Who Are You` |
| `*` `<` `>` | `_` | `M*A*S*H` → `M_A_S_H` |
| line breaks, tabs | a space | |

Repeated spaces become one, and spaces at either end are removed. So

```
Mendelssohn: Symphony No. 4 in A Major, Op. 90 "Italian": I. Allegro vivace
```

is saved as

```
Mendelssohn - Symphony No. 4 in A Major, Op. 90 'Italian' - I. Allegro vivace
```

A title made only of removed characters, like `???`, keeps one `_` per
character instead of ending up empty. This only affects names on disk: the
tags written into the file keep the original title. A `/` you write in a
format (`{artist}/{album}`) still makes a subfolder.

### Where files are saved

In order of priority: the `-d` flag → `download_dir` in the config file →
a `qobuz-downloader` folder inside the one you run the command from.

Relative paths count from the folder you run the command from, and are worked
out again on every run. So `-d .` saves straight into your current folder, and

```
download_dir = .
```

in the config file makes that the default. `lyrics` without a path then scans
the current folder too.

### MD5 signature of FLAC files

A FLAC file has room for an MD5 signature of its audio, which lets
`flac -t` and other tools tell whether the file has been damaged since. Qobuz
leaves it empty. If the [`flac`](https://xiph.org/flac/) program is installed,
qobuz-dl uses it to compute the signature of every FLAC it downloads and
writes it into the file. The audio itself is not re-encoded or changed.

```
flac_md5 = auto
```

| Value | With `flac` installed | Without it |
|---|---|---|
| `auto` (default) | The signature is written | It stays empty, and the run says so once |
| `always` | The signature is written | The run refuses to start |
| `never` | It stays empty | It stays empty |

`--flac-md5 <value>` sets it for one run. `flac` is found through your `PATH`:
`apt install flac`, `brew install flac`, or the download on the FLAC site for
Windows. A track `flac` cannot decode is downloaded once more and, if it
still cannot, is not kept.

### Delay between tracks

By default qobuz-dl downloads three tracks at once, as fast as it can. If you
would rather ask less of Qobuz per minute — for a whole discography, say —
set a delay:

```
delay = 5
```

With a delay of N seconds, tracks are downloaded one at a time, and after each
one qobuz-dl waits before asking Qobuz for the next. Each wait is picked at
random between half of N and one and a half times N (2.5 to 7.5 seconds for
`delay = 5`), so it averages N. `workers` is ignored while a delay is set.
During a wait the next track's bar counts it down (`waiting 4s`), and so does
the footer of the full-screen view.

`--delay N` sets it for one run, and `--delay 0` turns off the one in the
config file. `--dry-run` keeps the waits too: it downloads nothing, but it
asks Qobuz about every track.

This lowers how fast a run goes. Nobody outside Qobuz knows what makes it
block an account, so it is a precaution, not a guarantee.

### How much you have asked of Qobuz

Before it downloads a track, qobuz-dl asks Qobuz for a link to it. Those
requests are the best guess at what Qobuz counts against an account, so
qobuz-dl writes each one down, with its time, in `usage.log` next to
`config.ini`. See the totals with:

```bash
./qobuz-dl usage
```

```
                requests    tracks
Last hour             14        14
Last 24 hours        212       198
Last 7 days         1034       990
Last 30 days        1034       990
All recorded        1034       990   since 2026-12-06
```

"Requests" can be more than "tracks": a track that is not available at the
quality you asked for is asked for again at a lower one, and a link that
expires is asked for again.

Worth knowing:

- **A track you already have costs nothing.** Running the same album,
  playlist or CSV again asks Qobuz for no link for the tracks that are
  already downloaded. (The first run after updating to this version still
  asks once for each, to learn where they are.) With `--no-db`, every track
  costs a request again.
- **`--dry-run` counts.** It downloads nothing, but it asks for a link per
  track to know the format, and Qobuz sees those requests like any other.
  The ledger is the one file a dry run writes.
- **So does logging in**: each run checks its credentials with one such
  request.
- `--purge` does not delete the ledger. To start it over, delete `usage.log`.
- It only knows what this program asked on this computer: not the web
  player, the apps, or another machine.

### Daily budget

To cap how many tracks qobuz-dl asks Qobuz for in a day, set a budget in the
config file:

```
daily_budget = 200
```

Once that many track requests were made in the last 24 hours — any 24 hours,
not the calendar day — the run stops:

- tracks that are already downloading are finished;
- no other track, album or URL is started;
- the album it stopped in is neither "Completed" nor "INCOMPLETE": it is
  simply not finished yet;
- the last thing printed says how many requests were made and when the next
  one frees up, and the program exits with status 3 (not 1, so a script can
  tell "come back later" from a failure).

Run the same command again later and it carries on where it stopped: what is
already downloaded costs no request (an album that was left half done costs
one, to name its folder again).

A run that starts with the budget already spent stops before logging in.

`--daily-budget N` sets it for one run, and `--daily-budget 0` turns off the
one in the config file. `./qobuz-dl usage` shows where the budget stands.

The count can end a few requests over the budget: it is checked before each
track, not inside one, so a track that falls back to a lower quality is
still finished. Two runs at the same time each count only their own
requests after they start.

Which number? Nobody outside Qobuz knows what is safe. 200 is about the
most a person who listens all day and skips a lot would reach, and 10 to 15
albums. If you know roughly how much you downloaded before an account was
blocked, stay well under that.

---

## All options

They can go before the command, after it or after its arguments (see
[Options go anywhere](#options-go-anywhere)).

| Flag | What it does |
|---|---|
| `-d <dir>` | Save to this folder instead of the configured one |
| `-q <5\|6\|7\|27>` | Audio quality (see table above) |
| `--embed-art` | Put cover art inside the audio files (always the 600 px image, also with `--og-cover`) |
| `--og-cover` | Download `cover.jpg` at maximum resolution |
| `--no-cover` | Don't download cover art at all |
| `--albums-only` | Skip singles and EPs |
| `--smart-discog` | Also skip live albums and compilations |
| `--no-m3u` | Don't create `.m3u` playlist files |
| `--no-fallback` | Skip albums rather than downloading a lower quality |
| `--workers N` | How many tracks to download at once (default 3) |
| `--delay N` | Wait about N seconds between one track and the next, and download one track at a time (see [Delay between tracks](#delay-between-tracks)) |
| `--daily-budget N` | Stop once N tracks were asked of Qobuz in the last 24 hours, and exit with status 3 (see [Daily budget](#daily-budget)) |
| `--tui` | Full-screen download view for `dl`/`lucky`/`csv` (see also the `tui` command) |
| `--no-db` | Re-download even things you already have |
| `--flac-md5 <auto\|always\|never>` | Fill in the MD5 signature of FLAC files using the `flac` program (see [MD5 signature of FLAC files](#md5-signature-of-flac-files)) |
| `--dry-run` | Download nothing: print the folders, files and tags the run would write (`dl`/`lucky`/`csv`/`fun`) |
| `--no-folder` | With `meta`: write `album.json` into the `-d` directory itself, not a folder named after the album (one album URL) |
| `--debug <file>` | Log every HTTP request and the JSON Qobuz answers to `<file>`, with tokens and keys redacted (any command) |
| `--folder-format` | Album folder name template |
| `--track-format` | Track file name template |
| `--lucky-type` | What `lucky` searches: `album`, `track`, `artist`, `playlist` |
| `--lucky-n` | How many results `lucky` downloads (default 1) |
| `--failed <file>` | For `csv`: save the failures to this file |
| `-r`, `--reset` | Re-run setup |
| `-s`, `--show-config` | Show settings and where they live |
| `-p`, `--purge` | Forget the download history |
| `-v`, `--version` | Print the version |

### Commands

| Command | What it does |
|---|---|
| `dl <URL...>` | Download one or more URLs |
| `meta <URL...>` | Save only `album.json` into each album's folder, downloading nothing else (album, artist or label URLs) |
| `lucky <words>` | Search, then download the top result(s) |
| `tui` | Full-screen interface: menu, search, queue, downloads, lyrics |
| `fun` | Line-based interactive search-and-download mode |
| `csv <file>` | Download a playlist exported from TuneMyMusic |
| `lyrics [folder]` | Fetch `.lrc` lyrics for a music library |
| `usage` | Show how many tracks were asked of Qobuz lately (see [How much you have asked of Qobuz](#how-much-you-have-asked-of-qobuz)) |
| `oauth [url\|code]` | Log in |

---

## For developers

Pure Go, no cgo, no external tools like ffmpeg. FLAC (Vorbis Comment) and MP3
(ID3v2.3) tagging are implemented in-repo; audio parsing dependencies are
deliberately avoided. The dependency list is stdlib plus `mpb` (progress
bars), `bubbletea` and `lipgloss` (the full-screen interface) and their
Unicode/ANSI helpers.

```
cmd/qobuz-dl/        CLI entry point
internal/api/        Qobuz HTTP API client
internal/bundle/     Scraper for app_id / secrets / private_key from bundle.js
internal/config/     INI config reader/writer
internal/downloader/ Download logic, FLAC/MP3 tagging, collections, OAuth
internal/lyrics/     .lrc fetcher: audio metadata reader (FLAC/MP3), LRCLIB client
internal/ui/         Full-screen interface (bubbletea): tui command and --tui view
```

```bash
go build ./...
go vet ./...
go test -race -cover ./...   # as CI runs it
```

See [CLAUDE.md](CLAUDE.md) for architecture notes and testing conventions.

## Credits

Based on [vitiko98/qobuz-dl](https://github.com/vitiko98/qobuz-dl) and its OAuth
PR [#331](https://github.com/vitiko98/qobuz-dl/pull/331). All credit for the
original design and reverse engineering goes to the upstream project and its
contributors.

## License

See [LICENSE](LICENSE).
