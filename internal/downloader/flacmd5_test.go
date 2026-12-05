package downloader

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeFLACEnv makes the test binary stand in for the flac program: the fakes
// serve frames with nothing to decode in them, and flac may not be installed.
// "ok" answers with everything after STREAMINFO as if it were the samples,
// "fail" as flac does for a file it cannot decode.
const fakeFLACEnv = "QOBUZ_DL_FAKE_FLAC"

func TestMain(m *testing.M) {
	if mode := os.Getenv(fakeFLACEnv); mode != "" {
		os.Exit(fakeFLACMain(mode))
	}
	os.Exit(m.Run())
}

func fakeFLACMain(mode string) int {
	if !slices.Equal(os.Args[1:], flacDecodeArgs) {
		fmt.Fprintf(os.Stderr, "fake flac: run with %q", os.Args[1:])
		return 3
	}
	in, err := io.ReadAll(os.Stdin)
	if err != nil || len(in) < flacMD5At+flacMD5Size {
		fmt.Fprintf(os.Stderr, "fake flac: read %d bytes: %v", len(in), err)
		return 3
	}
	if mode == "hang" {
		time.Sleep(time.Minute)
	}
	if mode == "fail" {
		fmt.Fprint(os.Stderr, "\n-: ERROR while decoding data\n   state = FLAC__STREAM_DECODER_READ_FRAME\n")
		return 1
	}
	os.Stdout.Write(fakeSamples(in))
	return 0
}

// fakeSamples is what the fake flac decodes a file to.
func fakeSamples(file []byte) []byte { return file[flacMD5At+flacMD5Size:] }

// useFakeFLAC makes the test binary answer as flac in mode, and returns it.
func useFakeFLAC(t *testing.T, mode string) string {
	t.Helper()
	t.Setenv(fakeFLACEnv, mode)
	// Under -race a process waits a second before it exits. Read at start-up
	// only, so it changes nothing for the tests themselves.
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	return os.Args[0]
}

func signatureOf(file []byte) []byte { return file[flacMD5At : flacMD5At+flacMD5Size] }

func TestFindFLAC(t *testing.T) {
	found := func(string) (string, error) { return "/usr/bin/flac", nil }
	missing := func(string) (string, error) { return "", exec.ErrNotFound }
	cases := []struct {
		name, mode string
		look       func(string) (string, error)
		want       string
		wantErr    string
	}{
		{"auto, found", "auto", found, "/usr/bin/flac", ""},
		{"auto, missing", "auto", missing, "", ""},
		{"unset is auto, found", "", found, "/usr/bin/flac", ""},
		{"unset is auto, missing", "", missing, "", ""},
		{"always, found", "always", found, "/usr/bin/flac", ""},
		{"always, missing", "always", missing, "", "the flac program it needs was not found"},
		{"never, found", "never", found, "", ""},
		{"never, missing", "never", missing, "", ""},
		{"unknown", "yes", found, "", `invalid flac_md5 "yes"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := findFLAC(c.mode, c.look)
			if got != c.want {
				t.Errorf("path = %q, want %q", got, c.want)
			}
			switch {
			case c.wantErr == "" && err != nil:
				t.Errorf("err = %v", err)
			case c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)):
				t.Errorf("err = %v, want one with %q", err, c.wantErr)
			}
		})
	}
}

func TestSignFLAC(t *testing.T) {
	plain, _ := fakeStream(false, 400, 300)
	right := md5.Sum(fakeSamples(plain))
	signed := bytes.Clone(plain)
	copy(signatureOf(signed), right[:])
	wrong := bytes.Clone(plain)
	copy(signatureOf(wrong), bytes.Repeat([]byte{0xAB}, flacMD5Size))
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	timedOut, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	cases := []struct {
		name    string
		file    []byte
		mode    string // of the fake flac; "" = no flac where it should be
		ctx     context.Context
		want    []byte // the file afterwards
		wantErr error
		wantMsg string
	}{
		{"an empty signature is filled in", plain, "ok", context.Background(), signed, nil, ""},
		{"a right one is left", signed, "ok", context.Background(), signed, nil, ""},
		{"a wrong one is damage", wrong, "ok", context.Background(), wrong, errCorruptAudio, "the file says abababab"},
		{"what flac cannot decode is damage", plain, "fail", context.Background(), plain, errCorruptAudio,
			"flac could not decode it: -: ERROR while decoding data state = FLAC__STREAM_DECODER_READ_FRAME"},
		{"flac gone", plain, "", context.Background(), plain, errMD5Tool, ""},
		{"stopped", plain, "ok", cancelled, plain, context.Canceled, ""},
		// Killed, flac exits like one that failed: it is still the run that
		// stopped, not the file that is damaged.
		{"stopped while decoding", plain, "hang", timedOut, plain, context.DeadlineExceeded, ""},
		{"not a FLAC", []byte(strings.Repeat("<html>", 20)), "ok", context.Background(), nil, errCorruptAudio, "no STREAMINFO"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			flacPath := filepath.Join(t.TempDir(), "no-flac-here")
			if c.mode != "" {
				flacPath = useFakeFLAC(t, c.mode)
			}
			path := writeTemp(t, c.file)
			err := signFLAC(c.ctx, flacPath, path)
			if !errors.Is(err, c.wantErr) {
				t.Fatalf("err = %v, want %v", err, c.wantErr)
			}
			for _, other := range []error{errCorruptAudio, errMD5Tool} {
				if other != c.wantErr && errors.Is(err, other) {
					t.Errorf("err = %v, which is also %v", err, other)
				}
			}
			if c.wantMsg != "" && !strings.Contains(err.Error(), c.wantMsg) {
				t.Errorf("err = %q, want it to hold %q", err, c.wantMsg)
			}
			if c.wantErr != nil && strings.Contains(err.Error(), "\n") {
				t.Errorf("the error takes more than one line: %q", err)
			}
			if c.want == nil {
				c.want = c.file
			}
			if got, _ := os.ReadFile(path); !bytes.Equal(got, c.want) {
				t.Errorf("signature afterwards = %x, want %x (same audio: %v)",
					signatureOf(got), signatureOf(c.want), bytes.Equal(fakeSamples(got), fakeSamples(c.want)))
			}
		})
	}
}

// realStream is a FLAC file the flac program decodes — two channels of 16
// bits in verbatim subframes, the samples stored as they are — and the
// samples as its signature hashes them.
func realStream(frames int) (file, pcm []byte) {
	info := make([]byte, 34)
	binary.BigEndian.PutUint16(info[0:], fakeBlockSize)
	binary.BigEndian.PutUint16(info[2:], fakeBlockSize)
	binary.BigEndian.PutUint64(info[10:], 44100<<44|1<<41|15<<36|uint64(frames)*fakeBlockSize)
	file = append([]byte("fLaC"), 0x80, 0, 0, 34)
	file = append(file, info...)

	rng := rand.New(rand.NewPCG(1, 2))
	for n := 0; n < frames; n++ {
		var channels [2][]byte
		for i := 0; i < fakeBlockSize; i++ {
			for ch := range channels {
				s := uint16(rng.Uint32()) // every value, the negative ones too
				channels[ch] = binary.BigEndian.AppendUint16(channels[ch], s)
				pcm = binary.LittleEndian.AppendUint16(pcm, s)
			}
		}
		var audio []byte
		for _, samples := range channels {
			audio = append(append(audio, 0x02), samples...) // a verbatim subframe
		}
		file = appendFrame(file, uint64(n), false, audio)
	}
	return file, pcm
}

// The fake flac proves the plumbing. This is the claim itself: what the real
// one writes for flacDecodeArgs is what the signature is the MD5 of, and a
// file signed that way passes flac's own test, which compares the two.
func TestSignFLACWithTheRealFLAC(t *testing.T) {
	flacPath, err := FindFLAC(FLACMD5Auto)
	if err != nil || flacPath == "" {
		t.Skip("no flac program on PATH")
	}
	file, pcm := realStream(3)
	path := writeTemp(t, file)
	if err := verifyFLAC(path); err != nil {
		t.Fatalf("the stream fails our own check: %v", err)
	}
	if err := signFLAC(context.Background(), flacPath, path); err != nil {
		t.Fatalf("signFLAC: %v", err)
	}
	got, _ := os.ReadFile(path)
	if want := md5.Sum(pcm); !bytes.Equal(signatureOf(got), want[:]) {
		t.Errorf("signature = %x, want the MD5 of the samples, %x", signatureOf(got), want)
	}
	if !bytes.Equal(fakeSamples(got), fakeSamples(file)) || !bytes.Equal(got[:flacMD5At], file[:flacMD5At]) {
		t.Error("more than the signature changed")
	}
	if out, err := exec.Command(flacPath, "-t", "-s", path).CombinedOutput(); err != nil {
		t.Errorf("flac -t: %v\n%s", err, out)
	}

	// And a signature that is not the samples' is told, by flac and by us.
	copy(signatureOf(got), bytes.Repeat([]byte{1}, flacMD5Size))
	path = writeTemp(t, got)
	if err := exec.Command(flacPath, "-t", "-s", path).Run(); err == nil {
		t.Error("flac -t passes a file with a wrong signature")
	}
	if err := signFLAC(context.Background(), flacPath, path); !errors.Is(err, errCorruptAudio) {
		t.Errorf("signFLAC on a wrong signature: %v, want errCorruptAudio", err)
	}
}

// TestIntegration_FLACMD5: with a flac program, every FLAC of an album ends
// up with the signature of its samples, under its tags; one flac cannot
// decode is fetched once more and then fails, at no lower quality; and a
// flac that does not run fails the track at once.
func TestIntegration_FLACMD5(t *testing.T) {
	cases := []struct {
		name      string
		mode      string // of the fake flac; "" = none where Options says, "off" = no FLACPath
		wantAudio int    // audio requests per track
		wantErr   string // in the album's error; "" = it completes
	}{
		{"signed", "ok", 1, ""},
		{"not asked for", "off", 1, ""},
		{"flac cannot decode it", "fail", 2, "the audio failed its integrity check: flac could not decode it"},
		{"flac does not run", "", 1, "cannot run flac for the MD5 signature"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := newFakeQobuz(t, threeTracks())
			d, dir := newTestDownloader(t, q, func(o *Options) {
				o.QualityFallback = true
				switch c.mode {
				case "off":
				case "":
					o.FLACPath = filepath.Join(t.TempDir(), "no-flac-here")
				default:
					o.FLACPath = useFakeFLAC(t, c.mode)
				}
			})
			var err error
			out := captureStdout(t, func() { err = d.downloadAlbum(context.Background(), "alb1", dir) })
			if c.wantErr == "" {
				wantFailedTracks(t, err, 0)
			} else {
				wantFailedTracks(t, err, 3)
				if !strings.Contains(err.Error(), c.wantErr) {
					t.Errorf("err = %v, want it to hold %q", err, c.wantErr)
				}
			}
			if strings.Contains(out, "Quality fallback") {
				t.Errorf("a lower quality was tried:\n%s", out)
			}
			if want := []string{"101@7", "102@7", "103@7"}; !slices.Equal(q.fileReqs, want) {
				t.Errorf("getFileUrl requests = %v, want %v", q.fileReqs, want)
			}

			var files []string
			for _, f := range relFiles(t, dir) {
				if strings.HasSuffix(f, ".flac") {
					files = append(files, f)
				}
			}
			if want := map[bool]int{true: 3, false: 0}[c.wantErr == ""]; len(files) != want {
				t.Errorf("%d tracks on disk, want %d: %v", len(files), want, files)
			}
			for _, f := range relFiles(t, dir) {
				if strings.Contains(f, ".tmp") {
					t.Errorf("temporary file left behind: %s", f)
				}
			}
			for id := 101; id <= 103; id++ {
				if got := q.count(fmt.Sprintf("/%d.flac", id)); got != c.wantAudio {
					t.Errorf("track %d's audio was requested %d times, want %d", id, got, c.wantAudio)
				}
			}
			for i, f := range files {
				id := 101 + i
				got, rerr := os.ReadFile(filepath.Join(dir, filepath.FromSlash(f)))
				if rerr != nil {
					t.Fatal(rerr)
				}
				want := make([]byte, flacMD5Size)
				if c.mode == "ok" {
					sum := md5.Sum(fakeSamples(fakeTrackHead(id)))
					want = sum[:]
				}
				if !bytes.Equal(signatureOf(got), want) {
					t.Errorf("%s: signature = %x, want %x", f, signatureOf(got), want)
				}
				// Under the tags, and with the audio as it was served.
				if !bytes.Contains(got, []byte("TITLE=")) || !bytes.HasSuffix(got, servedAudio(id, 0)) {
					t.Errorf("%s: the tags or the audio are not what they were", f)
				}
			}
		})
	}
}
