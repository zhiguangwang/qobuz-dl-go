package downloader

import (
	"bytes"
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

// The files Qobuz serves leave STREAMINFO's MD5 signature at zero. The
// signature is the MD5 of the decoded samples, so filling it in takes a
// decoder, and that is the flac program's: it is run on the download, its
// output is hashed, and the 16 bytes are written into the header. The audio
// frames are not touched.

// The values of flac_md5 / --flac-md5.
const (
	FLACMD5Auto   = "auto"   // sign when flac is on PATH, say so once when it is not
	FLACMD5Always = "always" // refuse to run without flac
	FLACMD5Never  = "never"  // leave the signature as Qobuz sent it
)

// FindFLAC returns the flac program to sign downloads with under mode, or ""
// when they are not to be signed: mode is never, or it is auto and there is
// no flac on PATH. An empty mode is auto.
func FindFLAC(mode string) (string, error) { return findFLAC(mode, exec.LookPath) }

func findFLAC(mode string, look func(string) (string, error)) (string, error) {
	switch mode {
	case "", FLACMD5Auto, FLACMD5Always:
	case FLACMD5Never:
		return "", nil
	default:
		return "", fmt.Errorf("invalid flac_md5 %q — valid values are %s, %s and %s\nset it with --flac-md5 or 'flac_md5' in config.ini",
			mode, FLACMD5Auto, FLACMD5Always, FLACMD5Never)
	}
	path, err := look("flac")
	if err == nil {
		return path, nil
	}
	if mode == FLACMD5Always {
		return "", fmt.Errorf("flac_md5 is %s, and the flac program it needs was not found: %w\n"+
			"install flac, or set --flac-md5 (or 'flac_md5' in config.ini) to %s or %s",
			FLACMD5Always, err, FLACMD5Auto, FLACMD5Never)
	}
	return "", nil
}

// errMD5Tool is flac itself not running — gone from where it was found, not
// executable. It says nothing about the download, so nothing is fetched
// again and no other quality is tried: the next track would fail the same.
var errMD5Tool = errors.New("cannot run flac for the MD5 signature")

// flacDecodeArgs make flac write what the signature is the MD5 of: the
// decoded samples and nothing else (no WAV header), interleaved, each one
// signed and least significant byte first. The file comes on stdin, so its
// name never matters.
var flacDecodeArgs = []string{"-s", "-d", "-c", "--force-raw-format", "--endian=little", "--sign=signed", "-"}

// The signature is the last 16 bytes of STREAMINFO, which the format puts
// first: 4 of magic, 4 of block header, 18 of the block before it.
const (
	flacMD5At   = 26
	flacMD5Size = md5.Size
)

// flacCheck is what a FLAC download has to pass before it is tagged: the
// frame check, and after it the signature, when there is a flac to make it.
func (d *Downloader) flacCheck(ctx context.Context) func(path string) error {
	if d.Opts.FLACPath == "" {
		return verifyFLAC
	}
	return func(path string) error {
		if err := verifyFLAC(path); err != nil {
			return err
		}
		return signFLAC(ctx, d.Opts.FLACPath, path)
	}
}

// signFLAC decodes the FLAC file at path with the flac program and writes
// the MD5 of its samples into STREAMINFO, in place: 16 bytes, where 16 were.
//
// A file flac cannot decode is errCorruptAudio, and so is one that already
// carries a signature its samples do not match. The file is the download's
// temporary one, so nothing that was complete is at risk from the write.
func signFLAC(ctx context.Context, flacPath, path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return localWrite(err)
	}
	defer f.Close()

	head := make([]byte, flacMD5At+flacMD5Size)
	if _, err := io.ReadFull(f, head); err != nil || string(head[:4]) != "fLaC" ||
		head[4]&0x7F != typeStreamInfo || !bytes.Equal(head[5:8], []byte{0, 0, 34}) {
		return fmt.Errorf("%w: no STREAMINFO block", errCorruptAudio)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}

	sum := md5.New()
	var said headWriter
	cmd := exec.CommandContext(ctx, flacPath, flacDecodeArgs...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = f, sum, &said
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.As(err, &exit):
			return fmt.Errorf("%w: flac could not decode it: %s", errCorruptAudio, said.oneLine(err))
		default:
			return fmt.Errorf("%w: %w", errMD5Tool, err)
		}
	}
	signature := sum.Sum(nil)

	// A signature already there is the encoder's own word on the samples:
	// it is compared, not replaced.
	if had := head[flacMD5At:]; !bytes.Equal(had, make([]byte, flacMD5Size)) {
		if !bytes.Equal(had, signature) {
			return fmt.Errorf("%w: the samples have MD5 %x, and the file says %x", errCorruptAudio, signature, had)
		}
		return nil
	}
	if _, err := f.WriteAt(signature, flacMD5At); err != nil {
		return localWrite(err)
	}
	if err := f.Close(); err != nil {
		return localWrite(err)
	}
	return nil
}

// headWriter keeps the start of what is written to it: flac's complaint is
// its first lines, and a decoder gone wrong can repeat itself without end.
type headWriter struct{ buf []byte }

func (w *headWriter) Write(p []byte) (int, error) {
	if room := 300 - len(w.buf); room > 0 {
		w.buf = append(w.buf, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

// oneLine is what was kept on a single line, or fallback when it is nothing.
func (w *headWriter) oneLine(fallback error) string {
	if s := strings.Join(strings.Fields(string(w.buf)), " "); s != "" {
		return s
	}
	return fallback.Error()
}
