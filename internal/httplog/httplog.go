// Package httplog writes the HTTP exchanges of the program to a debug log
// (the --debug flag): every request with its URL and headers, and every
// response with its status and, when it is JSON, its body.
//
// It is for reading what Qobuz answers — album and track metadata above all —
// so three things hold:
//   - Audio, covers, booklets and bundle.js get one line each. Only JSON
//     bodies (and short text ones, which are error messages) are read here;
//     anything else streams through untouched, so the audio still never
//     passes through RAM.
//   - Secrets are replaced before they are written: the log is exactly what
//     gets pasted into a bug report.
//   - Each exchange is written with a single Write, so concurrent downloads
//     do not interleave.
package httplog

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	redacted = "REDACTED"
	// maxTextBody is the most a non-JSON text body may hold and still be
	// logged: an error message fits, an HTML page does not.
	maxTextBody = 4 << 10
	// maxRequestBody bounds the request bodies copied into the log.
	maxRequestBody = 64 << 10
)

// What is never written. Query and form parameters have their own list: a
// "code" there is the OAuth code, while a "code" in a JSON answer is an error
// number or a restriction name, which is the very thing being debugged.
var (
	secretHeaders = []string{"X-User-Auth-Token", "Authorization", "Cookie", "Proxy-Authorization"}
	secretParams  = []string{"user_auth_token", "token", "private_key", "request_sig", "code", "code_autorisation", "password", "email", "username"}
	// The second row is who the account belongs to, as user/login answers it.
	secretFields = []string{"user_auth_token", "token", "private_key", "password",
		"email", "login", "firstname", "lastname", "display_name", "birthdate", "age", "zipcode", "avatar"}
)

// log is one debug log. Blocks are numbered in the order they are written.
type log struct {
	mu sync.Mutex
	w  io.Writer
	n  int
}

func (l *log) write(block *bytes.Buffer) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.n++
	fmt.Fprintf(l.w, "#%d %s\n", l.n, block.Bytes()) //nolint:errcheck // a failing debug log must not fail the request
}

var active atomic.Pointer[log]

// Enable sends the exchanges of every client built from now on to w. It is
// called once from main, before any client exists.
func Enable(w io.Writer) { active.Store(&log{w: w}) }

// Wrap returns rt with logging, or rt itself when no log is enabled. A nil rt
// stands for http.DefaultTransport, as it does in http.Client, so
// http.Client{Transport: httplog.Wrap(nil)} is the default client either way.
//
// The log is picked here, not per request: a client keeps the one it was
// built with.
func Wrap(rt http.RoundTripper) http.RoundTripper {
	l := active.Load()
	if l == nil {
		return rt
	}
	return newTransport(l, rt)
}

// New returns rt logging to w, whatever Enable was given.
func New(w io.Writer, rt http.RoundTripper) http.RoundTripper {
	return newTransport(&log{w: w}, rt)
}

func newTransport(l *log, rt http.RoundTripper) http.RoundTripper {
	if rt == nil {
		rt = http.DefaultTransport
	}
	return &transport{base: rt, log: l}
}

type transport struct {
	base http.RoundTripper
	log  *log
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	start := time.Now()
	resp, err := t.base.RoundTrip(req)

	var b bytes.Buffer
	writeRequest(&b, req, start)
	if err != nil {
		// A transport's error names the host at most; it is http.Client that
		// adds the URL, above this.
		fmt.Fprintf(&b, "! failed after %s: %v\n", since(start), err)
	} else {
		writeResponse(&b, resp, start)
	}
	t.log.write(&b)
	return resp, err
}

func since(start time.Time) time.Duration { return time.Since(start).Round(time.Millisecond) }

func writeRequest(b *bytes.Buffer, req *http.Request, start time.Time) {
	fmt.Fprintf(b, "%s %s %s\n", start.Format("2006-01-02T15:04:05.000Z07:00"), req.Method, redactURL(req.URL))
	for _, name := range slices.Sorted(maps.Keys(req.Header)) {
		for _, v := range req.Header[name] {
			if slices.Contains(secretHeaders, name) {
				v = redacted
			}
			fmt.Fprintf(b, "> %s: %s\n", name, v)
		}
	}
	if body := requestBody(req); body != "" {
		fmt.Fprintf(b, ">\n> %s\n", strings.ReplaceAll(body, "\n", "\n> "))
	}
}

// requestBody returns the body req was sent with, when it can be read again.
// The API posts form-encoded parameters, which are redacted like a query.
func requestBody(req *http.Request) string {
	if req.GetBody == nil || req.ContentLength <= 0 || req.ContentLength > maxRequestBody {
		return ""
	}
	rc, err := req.GetBody()
	if err != nil {
		return ""
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		return ""
	}
	if pretty, ok := prettyJSON(data); ok {
		return strings.TrimRight(pretty, "\n")
	}
	if vals, err := url.ParseQuery(string(data)); err == nil && redactValues(vals) {
		return vals.Encode()
	}
	return string(data)
}

// redactURL returns u as text with its secret query parameters replaced. A
// URL without any is returned as it was sent, parameter order included.
func redactURL(u *url.URL) string {
	vals := u.Query()
	if !redactValues(vals) && u.User == nil {
		return u.String()
	}
	c := *u
	c.User = nil
	c.RawQuery = vals.Encode()
	return c.String()
}

// redactValues replaces the secret parameters in vals and reports whether
// there were any.
func redactValues(vals url.Values) bool {
	found := false
	for name := range vals {
		if slices.Contains(secretParams, strings.ToLower(name)) {
			vals[name] = []string{redacted}
			found = true
		}
	}
	return found
}

func writeResponse(b *bytes.Buffer, resp *http.Response, start time.Time) {
	ctype := resp.Header.Get("Content-Type")
	media, _, _ := mime.ParseMediaType(ctype)
	isJSON := media == "application/json" || strings.HasSuffix(media, "+json")
	isShortText := strings.HasPrefix(media, "text/") && resp.ContentLength >= 0 && resp.ContentLength <= maxTextBody

	if !isJSON && !isShortText || resp.Request != nil && resp.Request.Method == http.MethodHead {
		size := "unknown size"
		if resp.ContentLength >= 0 {
			size = fmt.Sprintf("%d bytes", resp.ContentLength)
		}
		fmt.Fprintf(b, "< %s · %s · %s · %s (body not logged)\n", resp.Status, orDash(ctype), size, since(start))
		return
	}

	// Read it all, then hand the caller the same bytes — and the same error,
	// if the read was cut short.
	data, err := io.ReadAll(resp.Body)
	var rest io.Reader = bytes.NewReader(data)
	if err != nil {
		rest = io.MultiReader(rest, failingReader{err})
	}
	resp.Body = struct {
		io.Reader
		io.Closer
	}{rest, resp.Body}

	fmt.Fprintf(b, "< %s · %s · %d bytes · %s\n", resp.Status, orDash(ctype), len(data), since(start))
	if err != nil {
		fmt.Fprintf(b, "! body cut short: %v\n", err)
	}
	if pretty, ok := prettyJSON(data); ok {
		b.WriteString(pretty)
	} else if len(data) > 0 {
		b.Write(data)
		b.WriteByte('\n')
	}
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

// prettyJSON returns data indented, with its secret fields replaced, and
// whether data was JSON at all. Numbers are written back digit for digit, not
// through a float64, and "&" in a URL stays an "&".
func prettyJSON(data []byte) (string, bool) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v interface{}
	if err := dec.Decode(&v); err != nil {
		return "", false
	}
	if _, err := dec.Token(); err != io.EOF {
		return "", false // something after the value: not one JSON document
	}
	redactJSON(v)

	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return "", false
	}
	return out.String(), true
}

// redactJSON replaces the secret fields anywhere inside v, in place.
func redactJSON(v interface{}) {
	switch x := v.(type) {
	case map[string]interface{}:
		for k, child := range x {
			if slices.Contains(secretFields, strings.ToLower(k)) && child != nil {
				x[k] = redacted
				continue
			}
			redactJSON(child)
		}
	case []interface{}:
		for _, child := range x {
			redactJSON(child)
		}
	}
}
