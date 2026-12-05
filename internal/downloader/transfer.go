package downloader

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/zhiguangwang/qobuz-dl-go/v2/internal/api"
	"github.com/zhiguangwang/qobuz-dl-go/v2/internal/httplog"
)

const maxDownloadRetries = 5

// errLinkExpired is a CDN refusing the signed URL itself (410 Gone, or 403
// for a token it no longer accepts), not the file. The links carry an expiry
// (etsp=) — about an hour, by third-party accounts — so it says to ask for a
// new link at the same quality, not that the quality cannot be served.
var errLinkExpired = errors.New("the download link has expired")

// errLocalWrite is a failure to write the file here — a full disk, a folder
// that cannot be written to — not to fetch it. Asking again does not help,
// and neither does another quality: it used to be retried five times with
// backoff as if the network had dropped, and then once more at every lower
// quality.
var errLocalWrite = errors.New("cannot write the file")

func localWrite(err error) error { return fmt.Errorf("%w: %w", errLocalWrite, err) }

// downloadWithProgress downloads rawURL to dest, updating bar as bytes arrive.
// It uses the Downloader's shared httpClient and respects the context for
// cancellation (e.g. Ctrl+C).
//
// check, when not nil, is run on the complete file and its error returned: a
// byte count that adds up says nothing about the bytes. It runs before the
// bar is completed, so a file that fails it never shows as done.
func (d *Downloader) downloadWithProgress(ctx context.Context, rawURL, dest string, bar ProgressBar, check func(path string) error) error {
	var (
		totalSize   int64  = -1 // full file size, resolved from Content-Length or Content-Range
		barCredited int64       // bytes already reflected in the bar across all attempts
		lastErr     error       // why the latest attempt failed, for the final error
		validator   string      // the ETag of the file the bytes on disk came from
	)

	// restart drops what is on disk: the next attempt asks for the whole
	// file, and learns its size anew. Its ETag too, as every answer to a
	// request for the whole file sets it.
	restart := func(why string) {
		os.Remove(dest)
		if bar != nil {
			bar.SetCurrent(0)
		}
		barCredited, totalSize = 0, -1
		lastErr = errors.New(why)
	}

	// Only bytes from this call are resumed. A file already here was left by a
	// run that died, and the name says nothing about its content: loose tracks
	// of one album share it, and the quality may differ. Resuming from it spliced
	// another file's bytes in, with a size that still added up.
	if err := os.Remove(dest); err != nil && !errors.Is(err, os.ErrNotExist) {
		return localWrite(err)
	}

	for attempt := 0; attempt < maxDownloadRetries; attempt++ {
		if err := waitBeforeRetry(ctx, attempt, d.retryDelay); err != nil {
			return err
		}

		// Bytes already saved from a previous attempt.
		offset := currentOffset(dest)

		req, err := buildRangeRequest(ctx, rawURL, offset, validator)
		if err != nil {
			return err
		}

		resp, err := d.httpClient.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// Without the URL: it is signed and names the user (uid, hmac),
			// and this message ends up in logs pasted into issues.
			var ue *url.Error
			if errors.As(err, &ue) {
				err = ue.Err
			}
			lastErr = err
			continue // network error before response — retry
		}

		// A 200 to a resume is the whole file again: the server ignored the
		// Range, or If-Range told it the file is no longer the one the bytes
		// on disk came from. Either way they are dropped. Must continue so we
		// make a fresh request with the original (non-closed) body.
		if offset > 0 && resp.StatusCode == http.StatusOK {
			resp.Body.Close()
			restart("server sent the whole file instead of the range asked for")
			continue
		}
		// A 206 is appended to what is on disk, so it has to be the range
		// asked for, of a file the same size: anything else is a splice with
		// a byte count that still adds up.
		if resp.StatusCode == http.StatusPartialContent {
			if why := wrongRange(resp.Header.Get("Content-Range"), offset, totalSize); why != "" {
				resp.Body.Close()
				restart(why)
				continue
			}
		}

		switch resp.StatusCode {
		case http.StatusOK, http.StatusPartialContent:
		case http.StatusGone, http.StatusForbidden:
			resp.Body.Close()
			return fmt.Errorf("HTTP %d: %w", resp.StatusCode, errLinkExpired)
		default:
			resp.Body.Close()
			return fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
		}

		// Resolve total file size once.
		if totalSize <= 0 {
			totalSize = resolveTotalSize(resp, offset)
		}
		if offset == 0 {
			validator = strongETag(resp.Header.Get("ETag"))
		}

		// Set bar total for display only — do NOT trigger auto-completion here.
		// The bar is explicitly completed after io.Copy returns to avoid mpb
		// closing its operateState channel while ProxyReader is still active.
		if bar != nil && totalSize > 0 {
			bar.SetTotal(totalSize, false)
		}

		// Fast-forward bar for bytes already on disk from prior attempts.
		if bar != nil && offset > barCredited {
			bar.IncrBy(int(offset - barCredited))
			barCredited = offset
		}

		f, err := openOutput(dest, offset)
		if err != nil {
			resp.Body.Close()
			return localWrite(err)
		}

		n, copyErr := copyAndCommit(f, resp.Body, bar)

		// Always close all handles before deciding what to do next. Some
		// file systems only report a failed write when the file is closed.
		resp.Body.Close()
		if err := f.Close(); err != nil && copyErr == nil {
			copyErr = localWrite(err)
		}

		barCredited += n
		written := offset + n

		if copyErr == nil {
			if totalSize > 0 && written != totalSize {
				return fmt.Errorf("incomplete download: got %d of %d bytes", written, totalSize)
			}
			if check != nil {
				if err := check(dest); err != nil {
					return err
				}
			}
			finalizeBar(bar, totalSize, written)
			return nil
		}

		// Only the caller's context means "stop": a network timeout wraps
		// context.DeadlineExceeded too, and reading it as a cancel dropped the
		// retry and deleted the partial file.
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !isRecoverableErr(copyErr) {
			return copyErr
		}
		// Recoverable (EOF / network drop) — next iteration resumes via Range header.
		lastErr = fmt.Errorf("%w after %d of %d bytes", copyErr, written, totalSize)
	}

	// The cause goes with it: "failed after 5 attempts" alone left nothing to
	// tell a dropped connection from a CDN that serves one byte and hangs up.
	return fmt.Errorf("download failed after %d attempts: %w", maxDownloadRetries, lastErr)
}

// waitBeforeRetry sleeps with exponential backoff (base, 2×, 4×, 8×; base is
// 1 s outside tests) before a retry attempt. attempt 0 is the first try and
// returns immediately. Returns ctx.Err() if the context is cancelled while
// sleeping.
func waitBeforeRetry(ctx context.Context, attempt int, base time.Duration) error {
	if attempt == 0 {
		return nil
	}
	delay := time.Duration(1<<(attempt-1)) * base
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(delay):
		return nil
	}
}

// currentOffset reports the size of an existing partial file at dest, or 0 if
// the file does not exist or cannot be stat'd. Used to seed the Range header
// when resuming a download.
func currentOffset(dest string) int64 {
	if fi, err := os.Stat(dest); err == nil {
		return fi.Size()
	}
	return 0
}

// buildRangeRequest builds a GET request for rawURL, adding a "Range:
// bytes=offset-" header when offset > 0 to resume a partial download, and
// an If-Range with validator, when there is one: the range is then served
// only if the file is still the one the first bytes came from, and the whole
// file otherwise.
func buildRangeRequest(ctx context.Context, rawURL string, offset int64, validator string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	api.SetBrowserHeaders(req)
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		if validator != "" {
			req.Header.Set("If-Range", validator)
		}
	}
	return req, nil
}

// strongETag returns etag as the server sent it, or "" when it cannot go in
// an If-Range: a weak one never matches there, and every resume would start
// over.
//
// As sent, byte for byte: Qobuz's CDN sends its ETag without the quotes the
// standard asks for, and answers 200 to the same value with quotes added
// (measured 2026-12-04).
func strongETag(etag string) string {
	if strings.HasPrefix(etag, "W/") {
		return ""
	}
	return etag
}

// wrongRange says why a 206 with the given Content-Range ("bytes
// START-END/TOTAL") cannot be appended at offset to a file known to be total
// bytes long (unknown when not positive), or returns "".
func wrongRange(contentRange string, offset, total int64) string {
	span, size, _ := strings.Cut(strings.TrimPrefix(contentRange, "bytes "), "/")
	first, _, _ := strings.Cut(span, "-")
	start, err := strconv.ParseInt(first, 10, 64)
	if err != nil {
		return fmt.Sprintf("server sent a range it does not describe (Content-Range %q)", contentRange)
	}
	if start != offset {
		return fmt.Sprintf("server sent the range from byte %d, not from %d", start, offset)
	}
	// "*" is a size the server does not know: nothing to compare.
	if n, err := strconv.ParseInt(size, 10, 64); err == nil && total > 0 && n != total {
		return fmt.Sprintf("the file changed size during the download, from %d bytes to %d", total, n)
	}
	return ""
}

// resolveTotalSize derives the full file size from a response. It prefers the
// "Content-Range: bytes N-M/TOTAL" trailer on a 206 reply, falls back to
// offset + Content-Length, and returns -1 when neither yields a positive
// value.
func resolveTotalSize(resp *http.Response, offset int64) int64 {
	if resp.StatusCode == http.StatusPartialContent {
		if cr := resp.Header.Get("Content-Range"); cr != "" {
			if idx := strings.LastIndex(cr, "/"); idx >= 0 {
				if t, err := strconv.ParseInt(cr[idx+1:], 10, 64); err == nil && t > 0 {
					return t
				}
			}
		}
	}
	if resp.ContentLength > 0 {
		return offset + resp.ContentLength
	}
	return -1
}

// openOutput opens the destination file for writing. When offset == 0 it
// creates a fresh file (truncating any leftover); otherwise it opens the
// existing file in append-only mode to resume.
func openOutput(dest string, offset int64) (*os.File, error) {
	if offset == 0 {
		return os.Create(dest)
	}
	return os.OpenFile(dest, os.O_APPEND|os.O_WRONLY, 0644)
}

// copyAndCommit pipes body into f, optionally wrapping body in bar's
// ProxyReader so the progress bar advances live as bytes arrive. The proxy
// reader is closed before returning so its goroutine settles; the caller
// retains ownership of body and f.
//
// An error from writing f comes back as errLocalWrite. io.Copy does not say
// which side failed, and the error's type does not either: ENOSPC is a
// syscall.Errno, which has the methods of a net.Error.
func copyAndCommit(f *os.File, body io.Reader, bar ProgressBar) (int64, error) {
	reader := body
	var pr io.ReadCloser
	if bar != nil {
		pr = bar.ProxyReader(body)
		reader = pr
	}
	dst := writeWatcher{w: f}
	n, err := io.Copy(&dst, reader)
	if pr != nil {
		pr.Close()
	}
	if dst.err != nil {
		err = localWrite(dst.err)
	}
	return n, err
}

// writeWatcher remembers the error its writer returned.
type writeWatcher struct {
	w   io.Writer
	err error
}

func (ww *writeWatcher) Write(p []byte) (int, error) {
	n, err := ww.w.Write(p)
	if err != nil {
		ww.err = err
	}
	return n, err
}

// finalizeBar marks bar complete after io.Copy has fully returned. Doing it
// here (and not during SetTotal) prevents mpb from closing its internal
// operateState channel while ProxyReader is still active.
func finalizeBar(bar ProgressBar, totalSize, written int64) {
	if bar == nil {
		return
	}
	completedAt := totalSize
	if completedAt <= 0 {
		completedAt = written
	}
	bar.SetTotal(completedAt, true)
}

// stallTimeout is how long a download connection may go without receiving a
// byte before it is dropped and the transfer resumed by Range. It bounds a dead
// connection, not the transfer: a slow download that keeps moving never hits
// it. The old whole-request limit (http.Client.Timeout, 10 minutes) failed
// every track that took longer than that, whatever its speed.
var stallTimeout = 60 * time.Second

// newDownloadClient returns the HTTP client for audio and extras. Every read
// on its connections carries a stallTimeout deadline, which also covers
// waiting for the response headers.
// ponytail: the deadline is per connection; over HTTP/2 a single stalled
// stream sharing a live connection is not caught. Per-stream idle timers
// if that ever shows up.
//
// It keeps one idle connection per worker. net/http keeps two per host, and
// a worker's connection is idle while it checks, tags and syncs the track it
// just fetched: with three workers between tracks at once the third
// connection was closed, and its next track paid a new TLS handshake (0.7 to
// 2 s against Qobuz's CDN, which speaks HTTP/1.1; measured 2026-12-04, one
// or two redials per album at the default, none at the worker count).
func newDownloadClient(workers int) *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConnsPerHost = max(workers, http.DefaultMaxIdleConnsPerHost)
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	// Read once here: the conns are read from net/http's own goroutines,
	// which outlive the request and must not touch the global.
	stall := stallTimeout
	t.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dialer.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return stallConn{c, stall}, nil
	}
	return &http.Client{Transport: httplog.Wrap(t)}
}

// stallConn pushes the read deadline forward before every read, so it only
// fires after timeout without data.
type stallConn struct {
	net.Conn
	timeout time.Duration
}

func (c stallConn) Read(b []byte) (int, error) {
	if err := c.SetReadDeadline(time.Now().Add(c.timeout)); err != nil {
		return 0, err
	}
	return c.Conn.Read(b)
}

func isRecoverableErr(err error) bool {
	if errors.Is(err, errLocalWrite) {
		return false
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

// downloadExtra fetches a supplementary file (cover art, booklet PDF).
// Uses the shared httpClient and context; logs errors instead of silently
// ignoring them. The file only takes its name once complete: a dest that exists
// is never fetched again, so an error page or a cut transfer would stay for good.
func (d *Downloader) downloadExtra(ctx context.Context, rawURL, dest string) {
	if d.Opts.DryRun {
		d.planExtra(rawURL, dest)
		return
	}
	if _, err := os.Stat(dest); err == nil {
		fmt.Fprintf(d.termOut(), "\033[90m%s already downloaded\033[0m\n", filepath.Base(dest))
		return
	}
	fmt.Fprintf(d.termOut(), "\033[90mDownloading %s...\033[0m\n", filepath.Base(dest))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		fmt.Fprintf(d.termOut(), "\033[31mCould not create request for %s: %v\033[0m\n", filepath.Base(dest), err)
		return
	}
	api.SetBrowserHeaders(req)
	resp, err := d.httpClient.Do(req)
	if err != nil {
		fmt.Fprintf(d.termOut(), "\033[31mCould not download %s: %v\033[0m\n", filepath.Base(dest), err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(d.termOut(), "\033[31mCould not download %s: HTTP %d\033[0m\n", filepath.Base(dest), resp.StatusCode)
		return
	}
	tmp := dest + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		fmt.Fprintf(d.termOut(), "\033[31mCould not create file %s: %v\033[0m\n", filepath.Base(dest), err)
		return
	}
	_, err = io.Copy(f, resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, dest)
	}
	if err != nil {
		os.Remove(tmp)
		fmt.Fprintf(d.termOut(), "\033[31mError writing %s: %v\033[0m\n", filepath.Base(dest), err)
	}
}
