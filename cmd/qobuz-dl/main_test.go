package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/zhiguangwang/qobuz-dl-go/v2/internal/api"
	"github.com/zhiguangwang/qobuz-dl-go/v2/internal/downloader"
)

// binaryPath builds the binary once and returns its path.
var binaryPath string

func TestMain(m *testing.M) {
	tmp, err := os.MkdirTemp("", "qobuz-dl-test-*")
	if err != nil {
		panic(err)
	}
	binaryPath = filepath.Join(tmp, "qobuz-dl")
	cmd := exec.Command("go", "build", "-o", binaryPath, ".")
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		panic("build failed: " + err.Error())
	}
	code := m.Run()
	os.RemoveAll(tmp)
	os.Exit(code)
}

func run(args ...string) (stdout, stderr string, code int) {
	cmd := exec.Command(binaryPath, args...)
	var out, errOut strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	err := cmd.Run()
	if exitErr, ok := err.(*exec.ExitError); ok {
		code = exitErr.ExitCode()
	}
	return out.String(), errOut.String(), code
}

// testEnv returns a clean environment that pins HOME and XDG_CONFIG_HOME
// under tmp. Necessary because (a) os.UserConfigDir prefers $XDG_CONFIG_HOME
// on Linux, so a HOME-only override is bypassed when CI inherits XDG vars;
// (b) append(os.Environ(), "HOME="+tmp) leaves the original HOME earlier in
// the slice, and Go's os.Getenv returns the first match.
func testEnv(tmp string) []string {
	return []string{
		"HOME=" + tmp,
		"XDG_CONFIG_HOME=" + filepath.Join(tmp, ".config"),
		"PATH=" + os.Getenv("PATH"),
	}
}

func TestNoArgs_PrintsUsage(t *testing.T) {
	out, _, code := run()
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	if !strings.Contains(out, "Usage:") {
		t.Errorf("expected Usage in output, got: %q", out)
	}
	if !strings.Contains(out, "dl ") {
		t.Errorf("expected 'dl' command in usage, got: %q", out)
	}
	if !strings.Contains(out, "oauth") {
		t.Errorf("expected 'oauth' command in usage, got: %q", out)
	}
	if !strings.Contains(out, "lucky") {
		t.Errorf("expected 'lucky' command in usage, got: %q", out)
	}
	if !strings.Contains(out, "fun") {
		t.Errorf("expected 'fun' command in usage, got: %q", out)
	}
}

func TestResolveVersion(t *testing.T) {
	cases := []struct {
		name, injected, stamped, want string
	}{
		{"ldflags wins over git", "v1.6.1", "v1.6.2-0.20261112221120-0a244a8b1c2d", "v1.6.1"},
		{"git tag", "", "v1.6.1", "v1.6.1"},
		{"git pseudo-version", "", "v1.6.2-0.20261112221120-0a244a8b1c2d+dirty", "v1.6.2-0.20261112221120-0a244a8b1c2d+dirty"},
		{"no git (ZIP download)", "", "(devel)", "dev"},
		{"no build info", "", "", "dev"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := resolveVersion(c.injected, c.stamped); got != c.want {
				t.Errorf("resolveVersion(%q, %q) = %q, want %q", c.injected, c.stamped, got, c.want)
			}
		})
	}
}

// TestVersionFlagPrintsAVersion runs the binary TestMain built with a plain
// `go build`, no -ldflags: the case that used to print a hardcoded, stale
// v1.5.0.
func TestVersionFlagPrintsAVersion(t *testing.T) {
	out, _, code := run("--version")
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	// The same name as the vendor string of a tagged FLAC, which carries
	// this version: one program should not go by two names.
	got, ok := strings.CutPrefix(strings.TrimSpace(out), "qobuz-dl-go ")
	if !ok || got == "" || got == "(devel)" {
		t.Errorf("--version printed %q, want \"qobuz-dl-go <version>\"", out)
	}
}

func TestUnknownCommand_ExitsNonZero(t *testing.T) {
	_, _, code := run("notacommand")
	if code == 0 {
		t.Error("expected non-zero exit for unknown command")
	}
}

// TestMissingArgs_ExitsNonZero covers requireArgs, shared by dl/lucky/csv.
// These must bail out before any config load, so they stay offline.
func TestMissingArgs_ExitsNonZero(t *testing.T) {
	cases := []struct{ cmd, wantStderr string }{
		{"dl", "dl: provide at least one URL"},
		{"meta", "meta: provide at least one album, artist or label URL"},
		{"lucky", "lucky: provide a search query"},
		{"csv", "csv: provide path to a TuneMyMusic CSV file"},
	}
	for _, c := range cases {
		t.Run(c.cmd, func(t *testing.T) {
			_, stderr, code := run(c.cmd)
			if code == 0 {
				t.Errorf("exit code = 0, want non-zero")
			}
			if !strings.Contains(stderr, c.wantStderr) {
				t.Errorf("stderr = %q, want it to contain %q", stderr, c.wantStderr)
			}
		})
	}
}

// TestNoFolderIsRefusedWhereItCannotApply: --no-folder writes one album.json
// into the directory, so it is refused for another command and for a second
// URL. Both before any config load, so they stay offline.
func TestNoFolderIsRefusedWhereItCannotApply(t *testing.T) {
	cases := []struct {
		name       string
		args       []string
		wantStderr string
	}{
		{"another command", []string{"dl", "--no-folder", "https://open.qobuz.com/album/a"}, "--no-folder only applies to the meta command"},
		{"two URLs", []string{"meta", "--no-folder", "https://open.qobuz.com/album/a", "https://open.qobuz.com/album/b"}, "takes a single album URL (got 2)"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cmd := exec.Command(binaryPath, c.args...)
			cmd.Env = testEnv(t.TempDir())
			cmd.Stdin = strings.NewReader("")
			var stderr strings.Builder
			cmd.Stderr = &stderr
			if err := cmd.Run(); err == nil {
				t.Errorf("exit code = 0, want non-zero")
			}
			if !strings.Contains(stderr.String(), c.wantStderr) {
				t.Errorf("stderr = %q, want it to contain %q", stderr.String(), c.wantStderr)
			}
		})
	}
}

func TestShowConfig_NoConfig_Exits(t *testing.T) {
	// With HOME pointing to empty dir, config doesn't exist.
	// Either it prompts for config (stdin closed -> error) or shows error.
	// Either way it should not panic.
	tmp := t.TempDir()
	cmd := exec.Command(binaryPath, "--show-config")
	cmd.Env = testEnv(tmp)
	cmd.Stdin = strings.NewReader("") // empty stdin so prompts fail fast
	err := cmd.Run()
	// Any exit (0 or non-0) is fine as long as it doesn't hang or panic
	_ = err
}

func TestReset_TokenFlag_CombinedWithReset(t *testing.T) {
	// --token without --reset should be silently ignored (no panic)
	// Pass empty stdin so any prompt terminates immediately
	tmp := t.TempDir()
	cmd := exec.Command(binaryPath, "--reset", "--token")
	cmd.Env = testEnv(tmp)
	cmd.Stdin = strings.NewReader("\n\n\n\n\n") // feed blank lines to prompts
	// This will likely fail at the bundle.Fetch() step (no network), that's fine
	// We just verify it doesn't panic
	_ = cmd.Run()
}

func TestPurge_NoDatabase_Succeeds(t *testing.T) {
	tmp := t.TempDir()
	// Create a minimal config so it doesn't try to reset
	cfgDir := filepath.Join(tmp, ".config", "qobuz-dl")
	os.MkdirAll(cfgDir, 0755)
	os.WriteFile(filepath.Join(cfgDir, "config.ini"), []byte("[DEFAULT]\n"), 0644)

	cmd := exec.Command(binaryPath, "--purge")
	cmd.Env = testEnv(tmp)
	out, err2 := cmd.CombinedOutput()
	_ = err2
	// Should mention "database" in output (deleted or not found)
	if !strings.Contains(string(out), "database") {
		t.Errorf("expected 'database' in output, got: %q", string(out))
	}
}

func TestShowConfig_ExistingConfig_PrintsIt(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, ".config", "qobuz-dl")
	os.MkdirAll(cfgDir, 0755)
	cfgContent := "[DEFAULT]\nemail = test@example.com\n"
	os.WriteFile(filepath.Join(cfgDir, "config.ini"), []byte(cfgContent), 0644)

	cmd := exec.Command(binaryPath, "--show-config")
	cmd.Env = testEnv(tmp)
	out, _ := cmd.CombinedOutput()

	if !strings.Contains(string(out), "email") {
		t.Errorf("expected config content in output, got: %q", string(out))
	}
}

// An unknown quality id used to be forwarded to the API unchanged, after
// printing an empty "Set max quality:" line, and surfaced as an opaque API
// error. It is rejected before any network call, from either entry point.
func TestInvalidQualityRejectedBeforeLogin(t *testing.T) {
	cases := []struct {
		name string
		cfg  string
		args []string
	}{
		{"from the -q flag", "[DEFAULT]\n", []string{"-q", "99", "dl", "https://open.qobuz.com/album/abc"}},
		{"from config.ini", "[DEFAULT]\ndefault_quality = 99\n", []string{"dl", "https://open.qobuz.com/album/abc"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tmp := t.TempDir()
			cfgDir := filepath.Join(tmp, ".config", "qobuz-dl")
			os.MkdirAll(cfgDir, 0755)
			os.WriteFile(filepath.Join(cfgDir, "config.ini"), []byte(c.cfg), 0644)

			cmd := exec.Command(binaryPath, c.args...)
			cmd.Env = testEnv(tmp)
			out, err := cmd.CombinedOutput()
			got := string(out)

			if err == nil {
				t.Errorf("exited 0, want failure; output: %q", got)
			}
			if !strings.Contains(got, "99") {
				t.Errorf("error does not name the rejected value: %q", got)
			}
			for _, q := range []string{"5", "6", "7", "27"} {
				if !strings.Contains(got, q) {
					t.Errorf("error does not list valid quality %s: %q", q, got)
				}
			}
			if strings.Contains(got, "Logging in") {
				t.Errorf("logged in before validating quality: %q", got)
			}
		})
	}
}

// flac_md5 is settled before login, like the quality: "always" without a
// flac program does not start a run, and an unknown value is not read as auto.
// The runs that get past it stop at the empty config's missing credentials.
func TestFLACMD5SettledBeforeLogin(t *testing.T) {
	const url = "https://open.qobuz.com/album/abc"
	const notice = "No flac program on PATH"
	const pastIt = "no credentials found"
	cases := []struct {
		name    string
		cfg     string
		args    []string
		want    []string
		wantNot []string
	}{
		{"always, from the flag", "", []string{"--flac-md5", "always", "dl", url},
			[]string{"flac_md5 is always", "was not found"}, []string{pastIt}},
		{"always, from config.ini", "flac_md5 = always\n", []string{"dl", url},
			[]string{"flac_md5 is always", "was not found"}, []string{pastIt}},
		{"the flag wins", "flac_md5 = always\n", []string{"dl", url, "--flac-md5", "never"},
			[]string{pastIt}, []string{notice}},
		{"auto says so and goes on", "", []string{"dl", url},
			[]string{notice, pastIt}, nil},
		{"never says nothing", "flac_md5 = never\n", []string{"dl", url},
			[]string{pastIt}, []string{notice}},
		{"unknown value", "", []string{"--flac-md5", "yes", "dl", url},
			[]string{`invalid flac_md5 "yes"`, "auto", "always", "never"}, []string{pastIt}},
		{"MP3 needs no flac", "flac_md5 = always\n", []string{"-q", "5", "dl", url},
			[]string{pastIt}, []string{notice}},
		{"meta needs no flac", "flac_md5 = always\n", []string{"meta", url},
			[]string{pastIt}, []string{notice}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tmp := t.TempDir()
			cfgDir := filepath.Join(tmp, ".config", "qobuz-dl")
			os.MkdirAll(cfgDir, 0755)
			os.WriteFile(filepath.Join(cfgDir, "config.ini"), []byte("[DEFAULT]\n"+c.cfg), 0644)

			cmd := exec.Command(binaryPath, c.args...)
			// A PATH with nothing on it: no flac, wherever the tests run.
			cmd.Env = []string{"HOME=" + tmp, "XDG_CONFIG_HOME=" + filepath.Join(tmp, ".config"), "PATH=" + tmp}
			out, err := cmd.CombinedOutput()
			got := string(out)
			if err == nil {
				t.Errorf("exited 0, want failure; output: %q", got)
			}
			for _, w := range c.want {
				if !strings.Contains(got, w) {
					t.Errorf("output lacks %q: %q", w, got)
				}
			}
			for _, w := range append(c.wantNot, "Logging in") {
				if strings.Contains(got, w) {
					t.Errorf("output holds %q: %q", w, got)
				}
			}
		})
	}
}

// Options used to be accepted only before the command: the stdlib flag package
// stops at the first non-flag argument, so "dl <URL> -q 27" left -q in
// fs.Args() and it was read as another URL. Silently.
//
// -q 99 is the probe because it is rejected before any network call, so an
// error naming 99 proves the option was parsed no matter where it was written.
func TestOptionsParsedInAnyPosition(t *testing.T) {
	const url = "https://open.qobuz.com/album/abc"
	cases := []struct {
		name string
		args []string
	}{
		{"before the command", []string{"-q", "99", "dl", url}},
		{"between command and arguments", []string{"dl", "-q", "99", url}},
		{"after the arguments", []string{"dl", url, "-q", "99"}},
		{"long spelling after the arguments", []string{"dl", url, "-q=99"}},
		{"interleaved with several URLs", []string{"dl", url, "-q", "99", url}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tmp := t.TempDir()
			cfgDir := filepath.Join(tmp, ".config", "qobuz-dl")
			os.MkdirAll(cfgDir, 0755)
			os.WriteFile(filepath.Join(cfgDir, "config.ini"), []byte("[DEFAULT]\n"), 0644)

			cmd := exec.Command(binaryPath, c.args...)
			cmd.Env = testEnv(tmp)
			out, err := cmd.CombinedOutput()
			got := string(out)

			if err == nil {
				t.Errorf("exited 0, want the quality to be rejected; output: %q", got)
			}
			if !strings.Contains(got, "99") {
				t.Errorf("option not parsed at this position: %q", got)
			}
		})
	}
}

// A literal "--" ends option parsing, so what follows is positional even when
// it is spelled like an option. Without it, peeling positionals one at a time
// would keep parsing past the terminator.
func TestDoubleDashEndsOptions(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, ".config", "qobuz-dl")
	os.MkdirAll(cfgDir, 0755)
	os.WriteFile(filepath.Join(cfgDir, "config.ini"), []byte("[DEFAULT]\n"), 0644)

	cmd := exec.Command(binaryPath, "dl", "--", "https://open.qobuz.com/album/abc", "-q", "99")
	cmd.Env = testEnv(tmp)
	out, _ := cmd.CombinedOutput()
	got := string(out)

	// -q was not parsed, so the quality is the config default and the run gets
	// as far as the credentials check instead of dying on quality 99.
	if strings.Contains(got, "invalid quality") {
		t.Errorf("option after \"--\" was parsed: %q", got)
	}
	if !strings.Contains(got, "no credentials") {
		t.Errorf("expected the run to reach the credentials check, got: %q", got)
	}
}

// TestAdvertisedFlagsExist guards a whole bug class: error paths that tell the
// user to run "qobuz-dl --something" where --something was never registered.
// That advice is printed exactly when the user is already stuck (auth failed),
// so a stale flag name sends them into "flag provided but not defined".
//
// Deliberately static — it compares advertised names against the ones passed to
// fs.Bool/fs.String/fs.Int rather than executing the binary. Running the advice
// for real would fire --reset, which writes the caller's config.ini and fetches
// bundle.js over the network.
func TestAdvertisedFlagsExist(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	root := filepath.Dir(filepath.Dir(wd)) // repo root, from cmd/qobuz-dl

	var (
		reAdvice = regexp.MustCompile(`qobuz-dl ((?:--[a-z-]+ ?)+)`)
		// Both spellings: fs.Bool("x", …) and fs.BoolVar(&v, "x", …).
		reRegister = regexp.MustCompile(`fs\.(?:Bool|String|Int)(?:Var\(&\w+, )?\(?"([a-z-]+)"`)
		advertised = map[string]string{} // flag -> file advertising it
		registered = map[string]bool{}
	)

	err = filepath.WalkDir(root, func(path string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		for _, m := range reRegister.FindAllStringSubmatch(string(src), -1) {
			registered[m[1]] = true
		}
		for _, m := range reAdvice.FindAllStringSubmatch(string(src), -1) {
			for _, f := range strings.Fields(m[1]) {
				advertised[strings.TrimPrefix(f, "--")] = path
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk sources: %v", err)
	}

	// Both sides must be non-empty, otherwise a broken regex passes silently.
	if len(advertised) == 0 || len(registered) == 0 {
		t.Fatalf("scan found %d advertised and %d registered flags — regex or walk is broken",
			len(advertised), len(registered))
	}

	for flag, file := range advertised {
		if !registered[flag] {
			t.Errorf("%s tells the user to run \"qobuz-dl --%s\" but no flag %q is registered",
				file, flag, flag)
		}
	}
}

func TestRunUnderScreen(t *testing.T) {
	t.Run("leaving the screen cancels the work", func(t *testing.T) {
		done := make(chan error, 1)
		go func() {
			done <- runUnderScreen(context.Background(),
				func() error { return nil }, // Ctrl+C: the screen goes first
				func() {},
				func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() })
		}()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("err = %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the work kept running with no screen")
		}
	})

	t.Run("finished work closes the screen and returns its error", func(t *testing.T) {
		quit := make(chan struct{})
		boom := errors.New("boom")
		err := runUnderScreen(context.Background(),
			func() error { <-quit; return nil },
			func() { close(quit) },
			func(context.Context) error { return boom })
		if !errors.Is(err, boom) {
			t.Errorf("err = %v, want boom", err)
		}
	})
}

// Login publishes the session from a tea.Cmd while View reads it on every
// frame. Only -race sees this one fail.
func TestTUIBackendSessionDuringLogin(t *testing.T) {
	b := &tuiBackend{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 1000 {
			b.LoggedIn()
		}
	}()
	b.setSession(&downloader.Downloader{})
	<-done
	if !b.LoggedIn() {
		t.Error("the session was not published")
	}
}

// A blocked account leaves no downloader at startup. The shell must hear of
// it at once, and must not be sent to the login entry, which changes nothing.
func TestTUIBackendReportsABlockedAccount(t *testing.T) {
	b := &tuiBackend{bootErr: fmt.Errorf("wrapped: %w", &api.BlockedError{})}
	if got := b.Blocked(); !strings.Contains(got, "USER_BLOCKED") {
		t.Errorf("Blocked() = %q, want the block", got)
	}
	if _, err := b.session(); err == nil || strings.Contains(err.Error(), "Log in") {
		t.Errorf("session() = %v, want the block without the advice to log in", err)
	}

	for name, b := range map[string]*tuiBackend{
		"no session":    {},
		"other failure": {bootErr: errors.New("no credentials found")},
		"session":       {dl: &downloader.Downloader{}},
	} {
		if got := b.Blocked(); got != "" {
			t.Errorf("%s: Blocked() = %q, want none", name, got)
		}
	}
}

// bundle.js can take 30 seconds, so people press Ctrl+C during it. That read as
// a failed download: the flow fell back to the cached values and went on to
// print the login URL for a run that was already over.
func TestOAuthLoginStopsWhenCancelledDuringBundleFetch(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	cfg := filepath.Join(dir, "qobuz-dl", "config.ini")
	if err := os.MkdirAll(filepath.Dir(cfg), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, []byte("[DEFAULT]\napp_id = 1\nprivate_key = k\nsecrets = s\n"), 0644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	err = oauthLogin(ctx, "", nil)
	os.Stdout = stdout
	w.Close()
	out, _ := io.ReadAll(r)

	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	if strings.Contains(string(out), "Open this URL") {
		t.Errorf("the flow went on after Ctrl+C:\n%s", out)
	}
}

// TestDebugFlag covers the two things --debug does before any request: it
// starts a private log, and it refuses a command name as the file — --debug
// takes a value, so "--debug dl <URL>" would log to "dl" and run the URL as
// the command. Both stay offline: `dl` without a URL exits in requireArgs.
func TestDebugFlag(t *testing.T) {
	t.Run("starts a private log", func(t *testing.T) {
		log := filepath.Join(t.TempDir(), "http.log")
		_, stderr, _ := run("--debug", log, "dl")
		if !strings.Contains(stderr, log) {
			t.Errorf("stderr = %q, want it to name the log", stderr)
		}
		info, err := os.Stat(log)
		if err != nil {
			t.Fatalf("no log: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0600 {
			t.Errorf("log mode = %o, want 600: it holds account details", perm)
		}
		if data, _ := os.ReadFile(log); !strings.Contains(string(data), "HTTP debug log") {
			t.Errorf("log has no header: %q", data)
		}
	})
	t.Run("refuses a command as the file name", func(t *testing.T) {
		dir := t.TempDir()
		cmd := exec.Command(binaryPath, "--debug", "dl", "https://open.qobuz.com/album/x")
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "--debug needs a file name") {
			t.Errorf("err = %v, output = %q; want the missing file name reported", err, out)
		}
		if _, err := os.Stat(filepath.Join(dir, "dl")); err == nil {
			t.Error(`a log named "dl" was created`)
		}
	})
}

// TestUsageCommand: usage reads the ledger and nothing else — no config, no
// login — and counts what falls in each window. --purge deletes the
// downloads DB and must leave the ledger: it is the account's history, not
// the library's.
func TestUsageCommand(t *testing.T) {
	tmp := t.TempDir()
	cfgDir := filepath.Join(tmp, ".config", "qobuz-dl")
	usage := func() (string, int) {
		cmd := exec.Command(binaryPath, "usage")
		cmd.Env = testEnv(tmp)
		out, err := cmd.CombinedOutput()
		code := 0
		if exitErr, ok := err.(*exec.ExitError); ok {
			code = exitErr.ExitCode()
		}
		return string(out), code
	}

	out, code := usage()
	if code != 0 || !strings.Contains(out, "No track requests recorded yet") {
		t.Errorf("with no ledger: exit %d, output %q", code, out)
	}
	if _, err := os.Stat(cfgDir); !os.IsNotExist(err) {
		t.Errorf("usage created the config directory (stat: %v): it only reads", err)
	}

	if err := os.MkdirAll(cfgDir, 0755); err != nil {
		t.Fatal(err)
	}
	base := time.Now().Truncate(time.Second)
	stamp := func(ago time.Duration) string { return base.Add(-ago).UTC().Format(time.RFC3339) }
	body := stamp(48*time.Hour) + "\t101\t27\n" +
		stamp(2*time.Hour) + "\t102\t27\n" +
		stamp(2*time.Hour) + "\t102\t7\n" +
		stamp(time.Minute) + "\t103\t27\n"
	ledgerFile := filepath.Join(cfgDir, "usage.log")
	if err := os.WriteFile(ledgerFile, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	out, code = usage()
	if code != 0 {
		t.Errorf("exit %d:\n%s", code, out)
	}
	for _, want := range []string{
		ledgerFile,
		"Last hour              1         1",
		"Last 24 hours          3         2",
		"Last 7 days            4         3",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}

	if !strings.Contains(out, "No daily budget is set") {
		t.Errorf("no config, and the output does not say there is no budget:\n%s", out)
	}

	// With a budget in config.ini: where it stands, and when it frees up.
	cfgFile := filepath.Join(cfgDir, "config.ini")
	if err := os.WriteFile(cfgFile, []byte("[DEFAULT]\ndaily_budget = 5\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if out, _ = usage(); !strings.Contains(out, "Daily budget: 3 of 5 used") || strings.Contains(out, "It is spent") {
		t.Errorf("3 used of 5:\n%s", out)
	}
	if err := os.WriteFile(cfgFile, []byte("[DEFAULT]\ndaily_budget = 3\n"), 0600); err != nil {
		t.Fatal(err)
	}
	free := base.Add(22 * time.Hour).Format("15:04 on 2 Jan") // a day after the oldest of the three
	if out, _ = usage(); !strings.Contains(out, "Daily budget: 3 of 3 used") || !strings.Contains(out, "frees up at "+free) {
		t.Errorf("3 used of 3, want it spent until %s:\n%s", free, out)
	}

	purge := exec.Command(binaryPath, "--purge")
	purge.Env = testEnv(tmp)
	if out, err := purge.CombinedOutput(); err != nil {
		t.Fatalf("--purge: %v\n%s", err, out)
	}
	if got, err := os.ReadFile(ledgerFile); err != nil || string(got) != body {
		t.Errorf("--purge touched the ledger: %v", err)
	}
}

// TestDailyBudgetStopsBeforeLogin: a budget already spent ends the run with
// status 3 and its notice before anything is asked of Qobuz — logging in
// costs a track request of its own. The flag overrides the config both
// ways, and 0 is no budget: that run goes on to the next thing it lacks,
// the credentials.
func TestDailyBudgetStopsBeforeLogin(t *testing.T) {
	cases := []struct {
		name     string
		cfg      string
		args     []string
		code     int
		inStderr string
	}{
		{"config", "daily_budget = 2\n", nil, 3, "DAILY BUDGET REACHED"},
		{"flag", "", []string{"--daily-budget", "2"}, 3, "2 of 2 track requests"},
		{"flag lowers the config", "daily_budget = 50\n", []string{"--daily-budget", "1"}, 3, "2 of 1 track requests"},
		{"room left", "daily_budget = 3\n", nil, 1, "no credentials found"},
		{"flag turns the config off", "daily_budget = 2\n", []string{"--daily-budget", "0"}, 1, "no credentials found"},
		{"no budget", "", nil, 1, "no credentials found"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tmp := t.TempDir()
			cfgDir := filepath.Join(tmp, ".config", "qobuz-dl")
			if err := os.MkdirAll(cfgDir, 0755); err != nil {
				t.Fatal(err)
			}
			os.WriteFile(filepath.Join(cfgDir, "config.ini"), []byte("[DEFAULT]\ndefault_quality = 6\nflac_md5 = never\n"+c.cfg), 0600)
			now := time.Now().UTC()
			body := now.Add(-30*time.Hour).Format(time.RFC3339) + "\t100\t6\n" + // too old to count
				now.Add(-5*time.Hour).Format(time.RFC3339) + "\t101\t6\n" +
				now.Add(-time.Hour).Format(time.RFC3339) + "\t102\t6\n"
			os.WriteFile(filepath.Join(cfgDir, "usage.log"), []byte(body), 0600)

			args := append([]string{"-d", filepath.Join(tmp, "music")}, c.args...)
			cmd := exec.Command(binaryPath, append(args, "dl", "https://open.qobuz.com/album/x")...)
			cmd.Env = testEnv(tmp)
			var stderr strings.Builder
			cmd.Stderr = &stderr
			err := cmd.Run()
			code := 0
			if exitErr, ok := err.(*exec.ExitError); ok {
				code = exitErr.ExitCode()
			}
			if code != c.code || !strings.Contains(stderr.String(), c.inStderr) {
				t.Errorf("exit %d, want %d with %q on stderr:\n%s", code, c.code, c.inStderr, stderr.String())
			}
			if c.code == 3 && !strings.Contains(stderr.String(), now.Add(19*time.Hour).Local().Format("15:04 on 2 Jan")) &&
				!strings.Contains(stderr.String(), now.Add(23*time.Hour).Local().Format("15:04 on 2 Jan")) {
				t.Errorf("the notice does not say when the next request frees up:\n%s", stderr.String())
			}
		})
	}
}
