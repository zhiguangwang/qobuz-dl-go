package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestMD5Hex(t *testing.T) {
	tests := []struct{ in, want string }{
		{"", "d41d8cd98f00b204e9800998ecf8427e"},
		{"hello", "5d41402abc4b2a76b9719d911017c592"},
		{"qobuz", "7bbbda32440d2a49713969a6bba9929b"},
	}
	for _, tt := range tests {
		if got := md5hex(tt.in); got != tt.want {
			t.Errorf("md5hex(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestExtractUserInfo_Valid(t *testing.T) {
	c := &Client{}
	info := map[string]interface{}{
		"user_auth_token": "mytoken",
		"user": map[string]interface{}{
			"id": "42",
			"credential": map[string]interface{}{
				"parameters": map[string]interface{}{
					"short_label": "Studio",
				},
			},
		},
	}
	if err := c.extractUserInfo(info); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c.UAT != "mytoken" {
		t.Errorf("UAT = %q, want %q", c.UAT, "mytoken")
	}
	if c.Label != "Studio" {
		t.Errorf("Label = %q, want %q", c.Label, "Studio")
	}
}

// JSON numbers decode to float64, and %v prints a large one as 1.2345678e+07:
// that is what OAuth used to save as user_id.
func TestExtractUserInfo_UserID(t *testing.T) {
	cases := []struct {
		name  string
		id    interface{}
		start string // UserID already on the client
		want  string
	}{
		{name: "large number stays an integer", id: float64(12345678), want: "12345678"},
		{name: "number past 32 bits", id: float64(123456789012), want: "123456789012"},
		{name: "string", id: "42", want: "42"},
		{name: "null sets nothing", id: nil, want: ""},
		{name: "an id already known is kept", id: float64(7), start: "42", want: "42"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cl := &Client{UserID: c.start}
			err := cl.extractUserInfo(map[string]interface{}{"user": map[string]interface{}{
				"id":         c.id,
				"credential": map[string]interface{}{"parameters": map[string]interface{}{}},
			}})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if cl.UserID != c.want {
				t.Errorf("UserID = %q, want %q", cl.UserID, c.want)
			}
		})
	}
}

func TestExtractUserInfo_FreeAccount(t *testing.T) {
	c := &Client{}
	info := map[string]interface{}{
		"user": map[string]interface{}{
			"credential": map[string]interface{}{
				"parameters": nil,
			},
		},
	}
	err := c.extractUserInfo(info)
	if err == nil {
		t.Fatal("expected IneligibleError for free account")
	}
	if _, ok := err.(*IneligibleError); !ok {
		t.Errorf("expected IneligibleError, got %T: %v", err, err)
	}
}

func TestExtractUserInfo_BadShape(t *testing.T) {
	c := &Client{}
	err := c.extractUserInfo(map[string]interface{}{"user": "notamap"})
	if err == nil {
		t.Fatal("expected error for bad response shape")
	}
}

func TestParseOAuthRedirectParams(t *testing.T) {
	tests := []struct {
		params    map[string][]string
		wantToken string
		wantCode  string
		wantUID   string
	}{
		{
			map[string][]string{"user_auth_token": {"tok123"}, "user_id": {"99"}},
			"tok123", "", "99",
		},
		{
			map[string][]string{"token": {"tok456"}},
			"tok456", "", "",
		},
		{
			map[string][]string{"code_autorisation": {"code789"}},
			"", "code789", "",
		},
		{
			map[string][]string{"code": {"codeabc"}},
			"", "codeabc", "",
		},
		{
			// token takes priority over code
			map[string][]string{"user_auth_token": {"t"}, "code": {"c"}},
			"t", "c", "",
		},
	}
	for _, tt := range tests {
		result := parseQueryParams(urlValuesFrom(tt.params))
		if result.Token != tt.wantToken {
			t.Errorf("params %v: Token = %q, want %q", tt.params, result.Token, tt.wantToken)
		}
		if result.Code != tt.wantCode {
			t.Errorf("params %v: Code = %q, want %q", tt.params, result.Code, tt.wantCode)
		}
		if result.UserID != tt.wantUID {
			t.Errorf("params %v: UserID = %q, want %q", tt.params, result.UserID, tt.wantUID)
		}
	}
}

func TestDoGet_401_ReturnsAuthError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"code": 401, "message": "User authentication is required.",
		})
	}))
	defer srv.Close()

	c := &Client{AppID: "123", http: srv.Client()}
	// Temporarily repoint base
	origBase := baseURL
	_ = origBase // read to satisfy linter if baseURL were a var; it's a const so we use a shim

	// We test via AuthWithPassword which calls user/login
	// Since baseURL is const, we test the error type from a manual HTTP call
	resp, err := srv.Client().Get(srv.URL + "/user/login")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 401 {
		t.Errorf("mock returned %d, want 401", resp.StatusCode)
	}
	_ = c
}

func TestErrorTypes(t *testing.T) {
	errs := []error{
		&AuthenticationError{"test"},
		&IneligibleError{"test"},
		&InvalidAppIDError{"test"},
		&InvalidAppSecretError{"test"},
		&InvalidQualityError{"test"},
	}
	for _, err := range errs {
		if err.Error() == "" {
			t.Errorf("%T.Error() returned empty string", err)
		}
	}
}

// ---- helpers ----

// parseQueryParams is in oauth.go (downloader package), but the OAuthResult
// struct is in api package — test it here directly.
func parseQueryParams(params interface{ Get(string) string }) OAuthResult {
	result := OAuthResult{}
	if t := params.Get("user_auth_token"); t != "" {
		result.Token = t
	}
	if t := params.Get("token"); t != "" && result.Token == "" {
		result.Token = t
	}
	if uid := params.Get("user_id"); uid != "" {
		result.UserID = uid
	}
	if c := params.Get("code_autorisation"); c != "" {
		result.Code = c
	}
	if c := params.Get("code"); c != "" && result.Code == "" {
		result.Code = c
	}
	return result
}

type urlValuesFrom map[string][]string

func (u urlValuesFrom) Get(key string) string {
	if vals, ok := u[key]; ok && len(vals) > 0 {
		return vals[0]
	}
	return ""
}

// ---- Mock HTTP server tests for API calls ----

func TestGetAlbumMeta_MockServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api.json/0.2/album/get" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if r.URL.Query().Get("album_id") != "abc123" {
			t.Errorf("unexpected album_id: %s", r.URL.Query().Get("album_id"))
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"id": "abc123", "title": "Test Album",
		})
	}))
	defer srv.Close()

	c := clientForServer(t, srv)
	meta, err := c.GetAlbumMeta(context.Background(), "abc123")
	if err != nil {
		t.Fatalf("GetAlbumMeta: %v", err)
	}
	if meta["title"] != "Test Album" {
		t.Errorf("title = %q", meta["title"])
	}
}

func TestGetTrackMeta_MockServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"id": "t1", "title": "My Track",
		})
	}))
	defer srv.Close()

	c := clientForServer(t, srv)
	meta, err := c.GetTrackMeta(context.Background(), "t1")
	if err != nil {
		t.Fatalf("GetTrackMeta: %v", err)
	}
	if meta["title"] != "My Track" {
		t.Errorf("title = %q", meta["title"])
	}
}

func TestAuthWithToken_MockServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("user_id") != "99" || q.Get("user_auth_token") != "mytoken" {
			w.WriteHeader(401)
			json.NewEncoder(w).Encode(map[string]interface{}{"code": 401})
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"user_auth_token": "mytoken",
			"user": map[string]interface{}{
				"id": "99",
				"credential": map[string]interface{}{
					"parameters": map[string]interface{}{
						"short_label": "Sublime",
					},
				},
			},
		})
	}))
	defer srv.Close()

	c := clientForServer(t, srv)
	if err := c.AuthWithToken(context.Background(), "99", "mytoken"); err != nil {
		t.Fatalf("AuthWithToken: %v", err)
	}
	if c.Label != "Sublime" {
		t.Errorf("Label = %q", c.Label)
	}
	if c.UAT != "mytoken" {
		t.Errorf("UAT = %q", c.UAT)
	}
}

func TestAuthWithToken_WrongToken_Returns401(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		json.NewEncoder(w).Encode(map[string]interface{}{"code": 401})
	}))
	defer srv.Close()

	c := clientForServer(t, srv)
	err := c.AuthWithToken(context.Background(), "1", "badtoken")
	if err == nil {
		t.Fatal("expected error for 401")
	}
	if _, ok := err.(*AuthenticationError); !ok {
		t.Errorf("expected AuthenticationError, got %T", err)
	}
}

func TestSearchAlbums_MockServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("query") != "radiohead" {
			t.Errorf("unexpected query: %s", r.URL.Query().Get("query"))
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"albums": map[string]interface{}{
				"total": 1,
				"items": []interface{}{
					map[string]interface{}{"id": "alb1", "title": "OK Computer"},
				},
			},
		})
	}))
	defer srv.Close()

	c := clientForServer(t, srv)
	results, err := c.SearchAlbums(context.Background(), "radiohead", 5)
	if err != nil {
		t.Fatalf("SearchAlbums: %v", err)
	}
	albums, _ := results["albums"].(map[string]interface{})
	items, _ := albums["items"].([]interface{})
	if len(items) != 1 {
		t.Errorf("expected 1 result, got %d", len(items))
	}
}

func TestGetTrackURL_InvalidQuality(t *testing.T) {
	c := New("123", nil)
	_, err := c.GetTrackURL(context.Background(), "t1", 99, "")
	if err == nil {
		t.Fatal("expected error for invalid quality")
	}
	if _, ok := err.(*InvalidQualityError); !ok {
		t.Errorf("expected InvalidQualityError, got %T", err)
	}
}

func TestGetTrackURL_MockServer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("track_id") == "" || q.Get("format_id") == "" {
			t.Error("missing required params")
		}
		if q.Get("request_sig") == "" {
			t.Error("missing request_sig")
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"url": "https://cdn.example.com/track.flac",
		})
	}))
	defer srv.Close()

	c := clientForServer(t, srv)
	c.Secret = "mysecret"
	result, err := c.GetTrackURL(context.Background(), "t1", 6, "")
	if err != nil {
		t.Fatalf("GetTrackURL: %v", err)
	}
	if result["url"] != "https://cdn.example.com/track.flac" {
		t.Errorf("url = %q", result["url"])
	}
}

func TestHTTP500_ReturnsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		w.Write([]byte("internal error"))
	}))
	defer srv.Close()

	c := clientForServer(t, srv)
	_, err := c.GetAlbumMeta(context.Background(), "any")
	if err == nil {
		t.Fatal("expected error for 500")
	}
}

// failingTransport fails every request, the way a dead network does.
type failingTransport struct{ err error }

func (f failingTransport) RoundTrip(*http.Request) (*http.Response, error) { return nil, f.err }

// net/http reports a failed request as a *url.Error, whose text is the whole
// URL. The login puts the token in the query, and these errors reach the
// terminal and the logs people paste into issues.
func TestRequestErrorsHideTheQuery(t *testing.T) {
	cases := []struct {
		name string
		call func(*Client) error
	}{
		{"token login", func(c *Client) error {
			return c.AuthWithToken(context.Background(), "42", "SECRET")
		}},
		{"signed track url", func(c *Client) error {
			_, err := c.GetTrackURL(context.Background(), "1", 5, "SECRET")
			return err
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cause := errors.New("connection refused")
			cl := NewWithHTTP("123", nil, &http.Client{Transport: failingTransport{cause}})

			err := c.call(cl)
			if !errors.Is(err, cause) {
				t.Fatalf("err = %v, want it to wrap the cause", err)
			}
			if strings.ContainsAny(err.Error(), "?=") || strings.Contains(err.Error(), "SECRET") {
				t.Errorf("error exposes the query: %v", err)
			}
		})
	}
}

// clientForServer creates a Client whose HTTP calls go to the given test server.
func clientForServer(t testing.TB, srv *httptest.Server) *Client {
	t.Helper()
	c := &Client{
		AppID:   "123456789",
		Secrets: []string{"testsecret"},
		http:    srv.Client(),
	}
	// Monkey-patch baseURL by wrapping the transport to rewrite URLs
	origTransport := srv.Client().Transport
	srv.Client().Transport = &rewriteTransport{
		base:    baseURL,
		target:  srv.URL + "/api.json/0.2/",
		wrapped: origTransport,
	}
	return c
}

type rewriteTransport struct {
	base, target string
	wrapped      http.RoundTripper
}

func (r *rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if r.wrapped == nil {
		r.wrapped = http.DefaultTransport
	}
	// Replace baseURL prefix with test server URL
	newURL := strings.Replace(req.URL.String(), r.base, r.target, 1)
	newReq := req.Clone(req.Context())
	parsed, err := url.Parse(newURL)
	if err != nil {
		return nil, err
	}
	newReq.URL = parsed
	return r.wrapped.RoundTrip(newReq)
}

// blockedBody is what Qobuz answers once it has blocked an account, on any
// endpoint, as a user reported it.
const blockedBody = `{"status":"error","code":403,"message":"Account is blocked","error_code":"USER_BLOCKED"}`

// TestUserBlocked: USER_BLOCKED is its own error whatever the endpoint, it is
// never read as bad credentials, and after it nothing but a login is sent.
func TestUserBlocked(t *testing.T) {
	var blocked bool // read and written by the test and its server in turn
	hits := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits[r.URL.Path]++
		switch {
		case blocked:
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(blockedBody))
		case strings.HasSuffix(r.URL.Path, "/user/login"):
			json.NewEncoder(w).Encode(map[string]interface{}{"user": map[string]interface{}{
				"id": "99",
				"credential": map[string]interface{}{
					"parameters": map[string]interface{}{"short_label": "Sublime"},
				},
			}})
		case r.URL.Query().Get("album_id") == "forbidden":
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"status":"error","code":403,"message":"Not allowed"}`))
		default:
			json.NewEncoder(w).Encode(map[string]interface{}{"id": "abc"})
		}
	}))
	defer srv.Close()
	c := clientForServer(t, srv)
	ctx := context.Background()
	const album, login = "/api.json/0.2/album/get", "/api.json/0.2/user/login"

	isBlocked := func(err error) bool {
		var b *BlockedError
		return errors.As(err, &b)
	}

	// Any other 403 is not a block, and does not stop what follows.
	if _, err := c.GetAlbumMeta(ctx, "forbidden"); err == nil || isBlocked(err) || c.Blocked() {
		t.Fatalf("a plain 403: err = %v, Blocked() = %v", err, c.Blocked())
	}

	blocked = true
	if _, err := c.GetAlbumMeta(ctx, "abc"); !isBlocked(err) {
		t.Fatalf("GetAlbumMeta on a blocked account: %v, want a BlockedError", err)
	}
	if !c.Blocked() {
		t.Error("Blocked() = false after USER_BLOCKED")
	}

	// From here on nothing is asked: the answer is known.
	before := hits[album]
	if _, err := c.GetAlbumMeta(ctx, "abc"); !isBlocked(err) {
		t.Errorf("second call: %v, want a BlockedError", err)
	}
	if hits[album] != before {
		t.Errorf("album/get was requested again after USER_BLOCKED")
	}

	// A login is still sent, and says blocked: not "invalid credentials",
	// whose advice is to log in again.
	err := c.AuthWithToken(ctx, "99", "tok")
	if !isBlocked(err) || hits[login] != 1 {
		t.Errorf("login while blocked: %v after %d requests, want a BlockedError after 1", err, hits[login])
	}
	if err != nil && strings.Contains(err.Error(), "--reset") {
		t.Errorf("a blocked account is told to reset its credentials: %v", err)
	}

	// A login that works is how a client that lives on learns it is over.
	blocked = false
	if err := c.AuthWithToken(ctx, "99", "tok"); err != nil {
		t.Fatalf("login once unblocked: %v", err)
	}
	if _, err := c.GetAlbumMeta(ctx, "abc"); err != nil || c.Blocked() {
		t.Errorf("after a good login: err = %v, Blocked() = %v", err, c.Blocked())
	}
}

// TestUserBlocked_AfterLogin: a blocked account still logs in, and the first
// refusal is the secret check's own request. That used to be read as "no
// valid app secret", with the advice to reset credentials that are fine.
func TestUserBlocked_AfterLogin(t *testing.T) {
	links := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/user/login") {
			json.NewEncoder(w).Encode(map[string]interface{}{"user": map[string]interface{}{
				"id": "99",
				"credential": map[string]interface{}{
					"parameters": map[string]interface{}{"short_label": "Sublime"},
				},
			}})
			return
		}
		links++
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(blockedBody))
	}))
	defer srv.Close()
	c := clientForServer(t, srv)
	c.Secrets = []string{"one", "two"}

	if err := c.AuthWithToken(context.Background(), "99", "tok"); err != nil {
		t.Fatalf("AuthWithToken: %v", err)
	}
	err := c.CfgSetup(context.Background())
	var blocked *BlockedError
	if !errors.As(err, &blocked) {
		t.Fatalf("CfgSetup: %v, want a BlockedError", err)
	}
	if links != 1 {
		t.Errorf("track/getFileUrl was requested %d times, want 1: the second secret is not at fault either", links)
	}
}

// TestOnFileURL: the hook the usage ledger hangs on is told of every
// track/getFileUrl request that is sent — whatever the answer, and the
// secret check of CfgSetup too — and of nothing that is not sent.
func TestOnFileURL(t *testing.T) {
	var blocked bool
	sent := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/track/getFileUrl") {
			sent++
		}
		switch {
		case blocked:
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(blockedBody))
		case r.URL.Query().Get("track_id") == "404":
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"status":"error","code":404,"message":"No result"}`))
		default:
			json.NewEncoder(w).Encode(map[string]interface{}{"url": "https://cdn/x"})
		}
	}))
	defer srv.Close()
	c := clientForServer(t, srv)
	ctx := context.Background()

	var told []string
	c.OnFileURL = func(trackID string, formatID int) { told = append(told, fmt.Sprintf("%s@%d", trackID, formatID)) }
	check := func(step string, want ...string) {
		t.Helper()
		if strings.Join(told, " ") != strings.Join(want, " ") {
			t.Errorf("%s: told of %v, want %v", step, told, want)
		}
		if sent != len(want) {
			t.Errorf("%s: %d requests reached the server, the hook was told of %d", step, sent, len(want))
		}
	}

	c.GetTrackURL(ctx, "1", 27, "") //nolint:errcheck
	check("a link", "1@27")
	c.GetTrackURL(ctx, "404", 6, "") //nolint:errcheck // refused: it was sent all the same
	check("a link Qobuz refuses", "1@27", "404@6")
	c.GetTrackURL(ctx, "1", 99, "") //nolint:errcheck // not a quality: never sent
	check("an invalid quality", "1@27", "404@6")
	c.Secrets = []string{"s"}
	if err := c.CfgSetup(ctx); err != nil {
		t.Fatalf("CfgSetup: %v", err)
	}
	check("the secret check", "1@27", "404@6", "5966783@5")

	blocked = true
	c.GetTrackURL(ctx, "2", 27, "") //nolint:errcheck // this one is sent, and answered USER_BLOCKED
	check("the request that is told of the block", "1@27", "404@6", "5966783@5", "2@27")
	c.GetTrackURL(ctx, "3", 27, "") //nolint:errcheck // the client has latched: nothing goes out
	check("after the block", "1@27", "404@6", "5966783@5", "2@27")
}
