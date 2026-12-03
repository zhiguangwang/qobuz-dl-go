package httplog

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// roundTripFunc lets a test stand in for the network.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// exchange sends one request through a logging client to a server answering
// with ctype and body, and returns the log and the body the caller received.
func exchange(t *testing.T, method, query, reqBody, ctype, body string, header http.Header) (logged, received string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", ctype)
		// Stated, as a real server does: past ~2 KB the test server would
		// switch to chunks, and the size rule would never be reached.
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		io.WriteString(w, body)
	}))
	defer srv.Close()

	var buf bytes.Buffer
	client := &http.Client{Transport: New(&buf, nil)}
	var rb io.Reader
	if reqBody != "" {
		rb = strings.NewReader(reqBody)
	}
	req, err := http.NewRequest(method, srv.URL+"/api.json/0.2/album/get"+query, rb)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header[k] = v
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return buf.String(), string(got)
}

func TestLogsJSONAndRedactsSecrets(t *testing.T) {
	const secret = "s3cr3t-value"
	cases := []struct {
		name    string
		method  string
		query   string
		reqBody string
		header  http.Header
		ctype   string
		body    string
		want    []string // must be in the log
		wantNot []string // must not
	}{
		{
			name: "album metadata is logged readable, non-ASCII and ids intact",
			// "Café" in UTF-8, an id a float64 cannot hold exactly, and a URL
			// whose "&" a default encoder would turn into \u0026.
			method: "GET", query: "?album_id=abc&app_id=123", ctype: "application/json",
			body: `{"id":9007199254740993,"title":"Café","image":{"large":"https://x/y?a=1&b=2"},"tracks":{"items":[{"id":1,"isrc":"FR1"}]}}`,
			want: []string{
				"GET http://", "/api.json/0.2/album/get?album_id=abc&app_id=123",
				"< 200 OK · application/json · ",
				`"title": "Café"`, `"id": 9007199254740993`, `"large": "https://x/y?a=1&b=2"`, `"isrc": "FR1"`,
			},
		},
		{
			name:   "token header and query parameters",
			method: "GET", query: "?user_id=7&user_auth_token=" + secret + "&request_sig=" + secret + "&code=" + secret,
			header: http.Header{"X-User-Auth-Token": {secret}, "X-App-Id": {"123"}},
			ctype:  "application/json", body: `{}`,
			want:    []string{"> X-User-Auth-Token: REDACTED", "> X-App-Id: 123", "user_id=7", "user_auth_token=REDACTED", "request_sig=REDACTED", "code=REDACTED"},
			wantNot: []string{secret},
		},
		{
			name:   "secret fields at any depth of the answer, but not an error code",
			method: "GET", ctype: "application/json; charset=utf-8",
			body:    `{"user_auth_token":"` + secret + `","user":{"email":"` + secret + `","firstname":"` + secret + `","lastname":"` + secret + `","login":"` + secret + `","display_name":"` + secret + `","birthdate":"` + secret + `","zipcode":"` + secret + `","age":41,"avatar":"` + secret + `","id":7,"country_code":"FR"},"list":[{"token":"` + secret + `"}],"code":400,"restrictions":[{"code":"FormatRestrictedByFormatAvailability"}]}`,
			want:    []string{`"user_auth_token": "REDACTED"`, `"email": "REDACTED"`, `"token": "REDACTED"`, `"code": 400`, `"code": "FormatRestrictedByFormatAvailability"`, `"id": 7`, `"age": "REDACTED"`, `"country_code": "FR"`},
			wantNot: []string{secret},
		},
		{
			name:   "form body of the OAuth exchange",
			method: "POST", reqBody: "app_id=123&code=" + secret + "&private_key=" + secret,
			ctype: "application/json", body: `{"token":"` + secret + `"}`,
			want:    []string{"> app_id=123&code=REDACTED&private_key=REDACTED"},
			wantNot: []string{secret},
		},
		{
			name:   "plain request body is kept as sent",
			method: "POST", reqBody: "extra=partner", ctype: "application/json", body: `{}`,
			want: []string{"> extra=partner"},
		},
		{
			name:   "audio is one line",
			method: "GET", ctype: "audio/flac", body: "fLaC-not-for-the-log",
			want:    []string{"< 200 OK · audio/flac · 20 bytes · ", "(body not logged)"},
			wantNot: []string{"fLaC"},
		},
		{
			name:   "a short text error is logged",
			method: "GET", ctype: "text/plain", body: "Forbidden: bad signature",
			want: []string{"Forbidden: bad signature"},
		},
		{
			name:   "a page is not",
			method: "GET", ctype: "text/html", body: strings.Repeat("<p>page</p>", 1000),
			want:    []string{"(body not logged)"},
			wantNot: []string{"<p>page</p>"},
		},
		{
			name:   "JSON that does not parse is logged as it came",
			method: "GET", ctype: "application/json", body: `{"broken":`,
			want: []string{`{"broken":`},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			logged, received := exchange(t, c.method, c.query, c.reqBody, c.ctype, c.body, c.header)
			if received != c.body {
				t.Errorf("the caller received %q, want the body untouched: %q", received, c.body)
			}
			for _, w := range c.want {
				if !strings.Contains(logged, w) {
					t.Errorf("log lacks %q:\n%s", w, logged)
				}
			}
			for _, w := range c.wantNot {
				if strings.Contains(logged, w) {
					t.Errorf("log contains %q:\n%s", w, logged)
				}
			}
		})
	}
}

// TestUnloggedBodyIsNotRead: the audio must stream to the caller, not be
// buffered here first.
func TestUnloggedBodyIsNotRead(t *testing.T) {
	read := 0
	body := readerFunc(func(p []byte) (int, error) { read++; return 0, io.EOF })
	rt := New(io.Discard, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			Status: "200 OK", StatusCode: 200, ContentLength: 50 << 20,
			Header: http.Header{"Content-Type": {"audio/flac"}}, Body: io.NopCloser(body), Request: r,
		}, nil
	}))
	req, _ := http.NewRequest("GET", "http://cdn.example/track.flac", nil)
	if _, err := rt.RoundTrip(req); err != nil {
		t.Fatal(err)
	}
	if read != 0 {
		t.Errorf("the audio body was read %d times by the log", read)
	}
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// TestFailuresAreLogged: a request that never got an answer is in the log
// too, and on login its query carries the token.
func TestFailuresAreLogged(t *testing.T) {
	const secret = "s3cr3t-value"
	var buf bytes.Buffer
	client := &http.Client{Transport: New(&buf, roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("connection refused")
	}))}
	_, err := client.Get("http://qobuz.example/user/login?user_auth_token=" + secret)
	if err == nil {
		t.Fatal("want the error back")
	}
	logged := buf.String()
	if !strings.Contains(logged, "connection refused") || !strings.Contains(logged, "user_auth_token=REDACTED") {
		t.Errorf("failure not logged:\n%s", logged)
	}
	if strings.Contains(logged, secret) {
		t.Errorf("log contains the token:\n%s", logged)
	}
}

// TestCutBodyReachesTheCaller: reading the body for the log must not hide
// that it was cut short.
func TestCutBodyReachesTheCaller(t *testing.T) {
	cut := errors.New("connection reset")
	var buf bytes.Buffer
	rt := New(&buf, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := io.MultiReader(strings.NewReader(`{"title":"Ca`), failingReader{cut})
		return &http.Response{
			Status: "200 OK", StatusCode: 200, ContentLength: -1,
			Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(body), Request: r,
		}, nil
	}))
	req, _ := http.NewRequest("GET", "http://qobuz.example/album/get", nil)
	resp, err := rt.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(resp.Body)
	if !errors.Is(err, cut) || string(got) != `{"title":"Ca` {
		t.Errorf("caller read %q, %v; want the partial body and the error", got, err)
	}
	if !strings.Contains(buf.String(), "body cut short: connection reset") {
		t.Errorf("log does not say the body was cut:\n%s", buf.String())
	}
}

// TestConcurrentExchangesDoNotInterleave: the workers download at once.
func TestConcurrentExchangesDoNotInterleave(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"n":%q}`, r.URL.Query().Get("n"))
	}))
	defer srv.Close()

	var buf bytes.Buffer
	client := &http.Client{Transport: New(&buf, nil)}
	const n = 40
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			resp, err := client.Get(fmt.Sprintf("%s/?n=%d", srv.URL, i))
			if err != nil {
				t.Error(err)
				return
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		})
	}
	wg.Wait()

	// Every block is "#k <request>", its headers, the status line, and the
	// body of that same request.
	blocks := strings.Split(strings.TrimPrefix(buf.String(), "#"), "\n#")
	if len(blocks) != n {
		t.Fatalf("%d blocks, want %d", len(blocks), n)
	}
	for i, b := range blocks {
		var k, got int
		if _, err := fmt.Sscanf(b, "%d ", &k); err != nil || k != i+1 {
			t.Errorf("block %d is numbered %d", i+1, k)
		}
		q := b[strings.Index(b, "/?n=")+4:]
		fmt.Sscanf(q, "%d", &got)
		if !strings.Contains(b, fmt.Sprintf(`"n": "%d"`, got)) || strings.Count(b, `"n":`) != 1 {
			t.Errorf("block %d mixes exchanges:\n%s", i+1, b)
		}
	}
}

// TestWrapIsANoOpUntilEnabled: without --debug the clients are the ones they
// always were.
func TestWrapIsANoOpUntilEnabled(t *testing.T) {
	t.Cleanup(func() { active.Store(nil) })
	base := roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("x") })
	if got := Wrap(nil); got != nil {
		t.Errorf("Wrap(nil) = %v before Enable, want nil", got)
	}
	if _, same := Wrap(base).(roundTripFunc); !same {
		t.Error("Wrap changed the transport before Enable")
	}
	Enable(io.Discard)
	if _, wrapped := Wrap(nil).(*transport); !wrapped {
		t.Error("Wrap(nil) does not log after Enable")
	}
}
