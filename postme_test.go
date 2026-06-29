package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fatih/color"
	"github.com/spf13/cobra"
)

func init() {
	color.NoColor = true       // assert plain text
	exitFunc = func(int) {}    // keep the exit command from killing the test process
}

// ---------- stats ----------

func TestComputeStatsEmpty(t *testing.T) {
	s := computeStats(nil)
	if s.Count != 0 || s.Mean != 0 {
		t.Fatalf("expected zero: %+v", s)
	}
}

func TestComputeStatsSingle(t *testing.T) {
	s := computeStats([]float64{42})
	if s.Min != 42 || s.Max != 42 || s.Mean != 42 || s.P50 != 42 || s.P99 != 42 {
		t.Fatalf("single sample: %+v", s)
	}
}

func TestComputeStatsKnown(t *testing.T) {
	s := computeStats([]float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10})
	if s.Min != 1 || s.Max != 10 {
		t.Errorf("min/max: %v/%v", s.Min, s.Max)
	}
	if math.Abs(s.Mean-5.5) > 1e-9 {
		t.Errorf("mean: %v", s.Mean)
	}
	if s.P50 != 5 || s.P95 != 9 || s.P99 != 9 {
		t.Errorf("percentiles: %v %v %v", s.P50, s.P95, s.P99)
	}
}

// ---------- splitArgs ----------

func TestSplitArgs(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"get url", []string{"get", "url"}},
		{"get url -H 'X-Foo: bar baz'", []string{"get", "url", "-H", "X-Foo: bar baz"}},
		{`post u -d "{\"a\":1}"`, []string{"post", "u", "-d", `{"a":1}`}},
		{"a\tb\tc", []string{"a", "b", "c"}},
	}
	for _, c := range cases {
		got := splitArgs(c.in)
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("splitArgs(%q): got %#v want %#v", c.in, got, c.want)
		}
	}
}

// ---------- state ----------

func TestStateRoundTrip(t *testing.T) {
	dir := t.TempDir()
	s := LoadState(dir)
	s.Env["k"] = "v"
	s.saveEnv()
	s.Collections["a"] = Request{Method: "GET", URL: "https://x"}
	s.saveCollections()
	s.FormatMode = "compact"
	s.saveConfig()
	s.AddHistory(HistoryEntry{Request: Request{Method: "POST", URL: "https://y"}, StatusCode: 201})

	s2 := LoadState(dir)
	if s2.Env["k"] != "v" {
		t.Errorf("env not persisted: %v", s2.Env)
	}
	if s2.Collections["a"].URL != "https://x" {
		t.Errorf("collection not persisted")
	}
	if s2.FormatMode != "compact" {
		t.Errorf("format mode: %q", s2.FormatMode)
	}
	if len(s2.History) != 1 || s2.History[0].StatusCode != 201 {
		t.Errorf("history: %+v", s2.History)
	}
}

func TestStateHistoryCap(t *testing.T) {
	s := LoadState(t.TempDir())
	for i := 0; i < maxHistory+5; i++ {
		s.AddHistory(HistoryEntry{StatusCode: i})
	}
	if len(s.History) != maxHistory {
		t.Errorf("history not capped: %d", len(s.History))
	}
	if s.History[0].StatusCode != maxHistory+4 {
		t.Errorf("ordering wrong, head=%d", s.History[0].StatusCode)
	}
}

func TestStateDirEnvOverride(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("POSTME_HOME", tmp)
	if d := stateDir(); d != tmp {
		t.Errorf("POSTME_HOME ignored: %q vs %q", d, tmp)
	}
	t.Setenv("POSTME_HOME", "")
	got := stateDir()
	if !strings.HasSuffix(filepath.ToSlash(got), "/.postme") {
		t.Errorf("default dir wrong: %q", got)
	}
}

// ---------- env substitution ----------

func TestSubstituteEnv(t *testing.T) {
	env := map[string]string{"host": "ex.com", "tok": "secret"}
	cases := map[string]string{
		"":                   "",
		"plain":              "plain",
		"https://{{host}}/a": "https://ex.com/a",
		"Bearer {{tok}}":     "Bearer secret",
		"{{unknown}}":        "{{unknown}}",
		"{{tok}} {{host}}":   "secret ex.com",
	}
	for in, want := range cases {
		if got := substituteEnv(in, env); got != want {
			t.Errorf("substituteEnv(%q): got %q want %q", in, got, want)
		}
	}
}

// ---------- doRequest ----------

func TestDoRequestSetsContentTypeOnlyIfAbsent(t *testing.T) {
	var gotCT string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCT = r.Header.Get("Content-Type")
	}))
	defer srv.Close()

	res, err := doRequest(context.Background(), Request{
		Method: "POST", URL: srv.URL, Body: `{"a":1}`, ContentType: "json",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	res.Response.Body.Close()
	if gotCT != "application/json" {
		t.Errorf("auto Content-Type: %q", gotCT)
	}

	res, err = doRequest(context.Background(), Request{
		Method: "POST", URL: srv.URL,
		Headers:     map[string]string{"Content-Type": "application/custom"},
		Body:        `{"a":1}`,
		ContentType: "json",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	res.Response.Body.Close()
	if gotCT != "application/custom" {
		t.Errorf("user CT overwritten: %q", gotCT)
	}
}

func TestDoRequestEnvSubst(t *testing.T) {
	var gotPath, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
	}))
	defer srv.Close()

	res, err := doRequest(context.Background(), Request{
		Method:  "GET",
		URL:     srv.URL + "/{{p}}",
		Headers: map[string]string{"Authorization": "Bearer {{tok}}"},
	}, map[string]string{"p": "ping", "tok": "s3cr3t"})
	if err != nil {
		t.Fatal(err)
	}
	res.Response.Body.Close()
	if gotPath != "/ping" {
		t.Errorf("path: %q", gotPath)
	}
	if gotAuth != "Bearer s3cr3t" {
		t.Errorf("auth: %q", gotAuth)
	}
}

func TestDoRequestPerRequestTimeout(t *testing.T) {
	// Server delays 200ms; request times out at 50ms.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(200 * time.Millisecond):
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	_, err := doRequest(context.Background(), Request{
		Method: "GET", URL: srv.URL, Timeout: "50ms",
	}, nil)
	if err == nil {
		t.Fatal("expected timeout error")
	}
	// Friendly translation: must mention "请求超时" and the configured 50ms.
	if !strings.Contains(err.Error(), "请求超时") {
		t.Errorf("expected friendly timeout message, got %v", err)
	}
	if !strings.Contains(err.Error(), "50ms") {
		t.Errorf("expected timeout duration in message, got %v", err)
	}
	// The underlying error must still be detectable via errors.Is so callers
	// (like REPL pipelines or future retry logic) can branch on it.
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("errors.Is(err, DeadlineExceeded) must hold, got %v", err)
	}
}

func TestDoRequestConnectionRefused(t *testing.T) {
	// Pick a port that nothing is listening on. httptest.NewServer + immediate
	// Close gives us such a port without racing.
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	addr := srv.URL
	srv.Close()

	_, err := doRequest(context.Background(), Request{
		Method: "GET", URL: addr, Timeout: "2s",
	}, nil)
	if err == nil {
		t.Fatal("expected connection-refused error")
	}
	if !strings.Contains(err.Error(), "连接被拒绝") {
		t.Errorf("expected friendly refused message, got %v", err)
	}
}

func TestDoRequestDNSFailure(t *testing.T) {
	// .invalid is reserved by RFC 2606 and guaranteed not to resolve.
	_, err := doRequest(context.Background(), Request{
		Method: "GET", URL: "http://nope.invalid", Timeout: "2s",
	}, nil)
	if err == nil {
		t.Fatal("expected DNS error")
	}
	if !strings.Contains(err.Error(), "DNS 解析失败") {
		t.Errorf("expected friendly DNS message, got %v", err)
	}
}

func TestDoRequestUserCancel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	// Cancel almost immediately, on a different goroutine, to race with Do.
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	_, err := doRequest(ctx, Request{Method: "GET", URL: srv.URL, Timeout: "5s"}, nil)
	if err == nil {
		t.Fatal("expected cancel error")
	}
	if !strings.Contains(err.Error(), "请求被取消") {
		t.Errorf("expected friendly cancel message, got %v", err)
	}
}

func TestDoRequestRespectsCtx(t *testing.T) {
	// Pre-cancelled context: doRequest must surface a cancel-shaped error,
	// not a deadline / DNS / refused one.
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := doRequest(ctx, Request{Method: "GET", URL: srv.URL}, nil)
	if err == nil {
		t.Fatal("expected error from cancelled ctx")
	}
	if !strings.Contains(err.Error(), "请求被取消") {
		t.Errorf("expected friendly cancel message, got %v", err)
	}
}

func TestDoRequestInvalidTimeoutFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	if _, err := doRequest(context.Background(), Request{
		Method: "GET", URL: srv.URL, Timeout: "not-a-duration",
	}, nil); err == nil {
		t.Fatal("expected parse error for bogus timeout")
	}
}

func TestResolveTimeoutDefaults(t *testing.T) {
	d, err := resolveTimeout("")
	if err != nil {
		t.Fatal(err)
	}
	if d != defaultTimeout {
		t.Errorf("empty should fall back to default, got %v", d)
	}
}

// ---------- buildRequest (sticky merge) ----------

func TestBuildRequestBasic(t *testing.T) {
	got, err := buildRequest(buildRequestInput{
		Method:      "POST",
		URL:         "https://x",
		HeadersJSON: `{"Authorization":"Bearer t"}`,
		Data:        `{"a":1}`,
		HadHeaders:  true,
		HadBody:     true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Body != `{"a":1}` || got.ContentType != "json" {
		t.Errorf("body/type: %+v", got)
	}
	if got.Headers["Authorization"] != "Bearer t" {
		t.Errorf("header: %+v", got.Headers)
	}
}

func TestBuildRequestMultipleHeaders(t *testing.T) {
	got, err := buildRequest(buildRequestInput{
		Method:      "GET",
		URL:         "https://x",
		HeadersJSON: `{"Authorization":"Bearer t","X-Trace-Id":"abc","X-Tenant":"acme"}`,
		HadHeaders:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{
		"Authorization": "Bearer t",
		"X-Trace-Id":    "abc",
		"X-Tenant":      "acme",
	} {
		if got.Headers[k] != want {
			t.Errorf("%s: got %q want %q", k, got.Headers[k], want)
		}
	}
}

func TestBuildRequestHeadersBadJSON(t *testing.T) {
	cases := []string{
		`not json`,
		`["array","not","object"]`,
		`{"K":1}`,  // numeric value, not string
		`{"K":null}`,
	}
	for _, c := range cases {
		_, err := buildRequest(buildRequestInput{
			Method: "GET", URL: "https://x",
			HeadersJSON: c, HadHeaders: true,
		})
		if err == nil {
			t.Errorf("expected error for -h %q", c)
		}
	}
}

func TestBuildRequestEmptyHeadersJSONClearsSticky(t *testing.T) {
	// -h '' or -h '{}' explicitly resets headers; current.Headers is NOT inherited.
	cur := Request{Headers: map[string]string{"X-Old": "1"}}
	for _, in := range []string{"", "{}", "  {}  "} {
		got, err := buildRequest(buildRequestInput{
			Method: "GET", URL: "https://x",
			HeadersJSON: in, HadHeaders: true,
			Current: cur,
		})
		if err != nil {
			t.Fatalf("%q: %v", in, err)
		}
		if len(got.Headers) != 0 {
			t.Errorf("%q: expected no headers, got %+v", in, got.Headers)
		}
	}
}

func TestBuildRequestSticky(t *testing.T) {
	cur := Request{
		Headers:     map[string]string{"X-Tenant": "acme"},
		Body:        "name=foo",
		ContentType: "form",
		Timeout:     "5s",
	}
	got, _ := buildRequest(buildRequestInput{
		Method: "GET", URL: "https://x", Current: cur,
	})
	if got.Headers["X-Tenant"] != "acme" {
		t.Errorf("sticky header lost: %+v", got.Headers)
	}
	if got.Body != "name=foo" || got.ContentType != "form" {
		t.Errorf("sticky body lost: %+v", got)
	}
	if got.Timeout != "5s" {
		t.Errorf("sticky timeout lost: %q", got.Timeout)
	}
}

func TestBuildRequestHeadersDropStickiness(t *testing.T) {
	// Passing -h replaces sticky headers wholesale (no merge).
	cur := Request{Headers: map[string]string{"X-Old": "1"}}
	got, _ := buildRequest(buildRequestInput{
		Method: "GET", URL: "https://x",
		HeadersJSON: `{"X-New":"2"}`, HadHeaders: true,
		Current: cur,
	})
	if _, ok := got.Headers["X-Old"]; ok {
		t.Errorf("sticky headers should be dropped, got %+v", got.Headers)
	}
	if got.Headers["X-New"] != "2" {
		t.Errorf("X-New: %q", got.Headers["X-New"])
	}
}

func TestBuildRequestTimeoutOverridesSticky(t *testing.T) {
	cur := Request{Timeout: "5s"}
	got, err := buildRequest(buildRequestInput{
		Method: "GET", URL: "https://x",
		Timeout: "100ms", HadTimeout: true,
		Current: cur,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Timeout != "100ms" {
		t.Errorf("explicit --timeout should win, got %q", got.Timeout)
	}
}

func TestBuildRequestInvalidTimeout(t *testing.T) {
	for _, c := range []string{"abc", "0s", "-1s"} {
		_, err := buildRequest(buildRequestInput{
			Method: "GET", URL: "https://x",
			Timeout: c, HadTimeout: true,
		})
		if err == nil {
			t.Errorf("expected error for timeout %q", c)
		}
	}
}

func TestParseHeadersJSON(t *testing.T) {
	got, err := parseHeadersJSON(`{"K":"V"}`)
	if err != nil {
		t.Fatal(err)
	}
	if got["K"] != "V" {
		t.Errorf("got %+v", got)
	}

	got, err = parseHeadersJSON("")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("empty should return empty map, got %+v", got)
	}
}

func TestDetectBodyType(t *testing.T) {
	cases := map[string]string{
		`{"a":1}`:   "json",
		`[1,2]`:     "json",
		`{not json`: "raw",
		`a=1&b=2`:   "form",
		`hello`:     "raw",
	}
	for in, want := range cases {
		if got := detectBodyType(in); got != want {
			t.Errorf("detectBodyType(%q): got %q want %q", in, got, want)
		}
	}
}

// ---------- render ----------

func mkResp(status int, ct string, n int64) *http.Response {
	return &http.Response{
		StatusCode:    status,
		Header:        http.Header{"Content-Type": []string{ct}},
		ContentLength: n,
	}
}

func TestRenderPrettyJSON(t *testing.T) {
	var buf bytes.Buffer
	renderResponse(&buf, mkResp(200, "application/json", 13), []byte(`{"a":1,"b":2}`), 12.3, "pretty")
	out := buf.String()
	if !strings.Contains(out, "HTTP 200") || !strings.Contains(out, `"a": 1`) {
		t.Errorf("pretty: %q", out)
	}
}

func TestRenderCompactJSON(t *testing.T) {
	var buf bytes.Buffer
	renderResponse(&buf, mkResp(200, "application/json", 10), []byte("{\n  \"a\": 1\n}"), 1, "compact")
	if !strings.Contains(buf.String(), `{"a":1}`) {
		t.Errorf("compact: %q", buf.String())
	}
}

func TestRenderImage(t *testing.T) {
	var buf bytes.Buffer
	renderResponse(&buf, mkResp(200, "image/png", 4096), bytes.Repeat([]byte{0xFF}, 4096), 1, "pretty")
	if !strings.Contains(buf.String(), "4096 bytes") {
		t.Errorf("image summary: %q", buf.String())
	}
}

func TestRenderTextTruncation(t *testing.T) {
	var buf bytes.Buffer
	renderResponse(&buf, mkResp(200, "text/plain", 3000),
		[]byte(strings.Repeat("x", 3000)), 1, "pretty")
	if !strings.Contains(buf.String(), "...") {
		t.Error("expected truncation ellipsis")
	}
}

// ---------- cobra command integration ----------

// runRoot executes root.Execute once inside a test and captures its output.
//
// SetArgs and resetFlags must be called every time, otherwise flag values from
// the previous run will leak into this one.
func runRoot(t *testing.T, root *cobra.Command, args ...string) (string, error) {
	t.Helper()
	var buf bytes.Buffer
	root.SetOut(&buf)
	root.SetErr(&buf)
	resetFlags(root)
	root.SetArgs(args)
	root.SetContext(context.Background())
	err := root.Execute()
	return buf.String(), err
}

func TestGetCommandHitsServerAndRecordsHistory(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	state := LoadState(t.TempDir())
	root := buildRoot(state)
	out, err := runRoot(t, root, "get", srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if hits != 1 {
		t.Errorf("hits: %d", hits)
	}
	if !strings.Contains(out, "HTTP 200") {
		t.Errorf("missing status: %q", out)
	}
	if len(state.History) != 1 {
		t.Errorf("history not recorded: %d", len(state.History))
	}
}

func TestPostWithFlags(t *testing.T) {
	// End-to-end: post URL -h '{"K":"V",...}' -d body
	var gotBody, gotCT, gotAuth, gotTrace string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCT = r.Header.Get("Content-Type")
		gotAuth = r.Header.Get("Authorization")
		gotTrace = r.Header.Get("X-Trace-Id")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
	}))
	defer srv.Close()

	state := LoadState(t.TempDir())
	root := buildRoot(state)
	if _, err := runRoot(t, root, "post", srv.URL,
		"-h", `{"Authorization":"Bearer t","X-Trace-Id":"abc"}`,
		"-d", `{"a":1}`,
	); err != nil {
		t.Fatal(err)
	}
	if gotBody != `{"a":1}` {
		t.Errorf("body: %q", gotBody)
	}
	if gotCT != "application/json" {
		t.Errorf("content-type: %q", gotCT)
	}
	if gotAuth != "Bearer t" {
		t.Errorf("auth: %q", gotAuth)
	}
	if gotTrace != "abc" {
		t.Errorf("trace: %q", gotTrace)
	}
}

func TestHFlagNotConsumedByCobraHelp(t *testing.T) {
	// Regression: -h must be the headers flag, not cobra's --help shorthand.
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
	}))
	defer srv.Close()

	state := LoadState(t.TempDir())
	root := buildRoot(state)
	if _, err := runRoot(t, root, "get", srv.URL, "-h", `{"Authorization":"Bearer x"}`); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer x" {
		t.Errorf("Authorization: %q (was -h hijacked by --help?)", gotAuth)
	}
}

func TestBadHeadersJSONReturnsError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()

	state := LoadState(t.TempDir())
	root := buildRoot(state)
	if _, err := runRoot(t, root, "get", srv.URL, "-h", "not-json"); err == nil {
		t.Error("expected error for malformed JSON in -h")
	}
}

func TestTimeoutFlagEndToEnd(t *testing.T) {
	// Server stalls long enough to force the 50ms client timeout.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(300 * time.Millisecond):
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	state := LoadState(t.TempDir())
	root := buildRoot(state)
	_, err := runRoot(t, root, "get", srv.URL, "-t", "50ms")
	if err == nil {
		t.Fatal("expected timeout error from --timeout 50ms")
	}
	// Timeout flag must be remembered on state.Current so `last` / `repeat` reuse it.
	if state.Current.Timeout != "50ms" {
		t.Errorf("state.Current.Timeout = %q, want 50ms", state.Current.Timeout)
	}
}

func TestTimeoutPersistsInCollection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()

	dir := t.TempDir()
	state := LoadState(dir)
	root := buildRoot(state)
	if _, err := runRoot(t, root, "get", srv.URL, "-t", "5s"); err != nil {
		t.Fatal(err)
	}
	if _, err := runRoot(t, root, "save", "slow"); err != nil {
		t.Fatal(err)
	}
	// Reload from disk and verify the timeout survived the JSON round-trip.
	reloaded := LoadState(dir)
	if reloaded.Collections["slow"].Timeout != "5s" {
		t.Errorf("collection lost timeout: %+v", reloaded.Collections["slow"])
	}
}

func TestEnvSubstFlowsThroughGet(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
	}))
	defer srv.Close()

	state := LoadState(t.TempDir())
	root := buildRoot(state)
	if _, err := runRoot(t, root, "set", "p=ping"); err != nil {
		t.Fatal(err)
	}
	if _, err := runRoot(t, root, "get", srv.URL+"/{{p}}"); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/ping" {
		t.Errorf("env subst failed: %q", gotPath)
	}
}

func TestFlagsResetBetweenRuns(t *testing.T) {
	// Critical regression: cobra shares the same command tree in REPL mode, so
	// without resetFlags the second get would carry the first run's -d / -H.
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
	}))
	defer srv.Close()

	state := LoadState(t.TempDir())
	root := buildRoot(state)
	if _, err := runRoot(t, root, "post", srv.URL, "-d", `first`); err != nil {
		t.Fatal(err)
	}
	// Second call has no -d; buildRequest must not treat the previous "first"
	// as the new body. Note: state.Current.Body == "first", so stickiness would
	// refill it — that's the expected behavior. What we test here is flag
	// reuse: after clearing stickiness, check whether the cobra flag was reset.
	state.Current = Request{Method: "GET", Headers: map[string]string{}}
	if _, err := runRoot(t, root, "post", srv.URL); err != nil {
		t.Fatal(err)
	}
	if len(bodies) != 2 || bodies[0] != "first" || bodies[1] != "" {
		t.Errorf("bodies: %#v", bodies)
	}
}

func TestSaveAndLoadCollection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()

	state := LoadState(t.TempDir())
	root := buildRoot(state)
	if _, err := runRoot(t, root, "get", srv.URL+"/a"); err != nil {
		t.Fatal(err)
	}
	if _, err := runRoot(t, root, "save", "alpha"); err != nil {
		t.Fatal(err)
	}
	state.Current = Request{Method: "GET", Headers: map[string]string{}} // reset
	if _, err := runRoot(t, root, "load", "alpha"); err != nil {
		t.Fatal(err)
	}
	if state.Current.URL != srv.URL+"/a" {
		t.Errorf("load did not restore URL: %q", state.Current.URL)
	}
}

func TestRepeatComputesStats(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
	}))
	defer srv.Close()

	state := LoadState(t.TempDir())
	root := buildRoot(state)
	if _, err := runRoot(t, root, "get", srv.URL); err != nil {
		t.Fatal(err)
	}
	out, err := runRoot(t, root, "repeat", "20", "-c", "5")
	if err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(&hits); got != 21 {
		t.Errorf("expected 21 hits, got %d", got)
	}
	for _, marker := range []string{"p50=", "p95=", "p99=", "min=", "max="} {
		if !strings.Contains(out, marker) {
			t.Errorf("missing %q in: %q", marker, out)
		}
	}
}

func TestHistoryClear(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()

	state := LoadState(t.TempDir())
	root := buildRoot(state)
	for i := 0; i < 3; i++ {
		runRoot(t, root, "get", srv.URL)
	}
	if len(state.History) != 3 {
		t.Fatalf("history: %d", len(state.History))
	}
	if _, err := runRoot(t, root, "history", "clear"); err != nil {
		t.Fatal(err)
	}
	if len(state.History) != 0 {
		t.Errorf("not cleared: %d", len(state.History))
	}
}

func TestLastReplays(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
	}))
	defer srv.Close()

	state := LoadState(t.TempDir())
	root := buildRoot(state)
	runRoot(t, root, "get", srv.URL)
	runRoot(t, root, "last")
	if atomic.LoadInt32(&hits) != 2 {
		t.Errorf("expected 2, got %d", hits)
	}
}

func TestFormatCommandValidates(t *testing.T) {
	state := LoadState(t.TempDir())
	root := buildRoot(state)
	if _, err := runRoot(t, root, "format", "compact"); err != nil {
		t.Fatal(err)
	}
	if state.FormatMode != "compact" {
		t.Errorf("not set: %q", state.FormatMode)
	}
	if _, err := runRoot(t, root, "format", "bogus"); err == nil {
		t.Error("expected error")
	}
}

func TestEnvSubcommandTree(t *testing.T) {
	state := LoadState(t.TempDir())
	root := buildRoot(state)
	// env with no subcommand -> list
	if _, err := runRoot(t, root, "env"); err != nil {
		t.Fatal(err)
	}
	// explicit env list
	if _, err := runRoot(t, root, "env", "list"); err != nil {
		t.Fatal(err)
	}
	// env <unknown>: cobra passes the extra arg to the parent's RunE (our
	// envList); we only verify it doesn't panic.
	_, _ = runRoot(t, root, "env", "bogus")
}

func TestAliases(t *testing.T) {
	state := LoadState(t.TempDir())
	root := buildRoot(state)
	// clear is an alias for cls; quit is an alias for exit (exit doesn't really
	// quit because exitFunc has been replaced).
	if _, err := runRoot(t, root, "clear"); err != nil {
		t.Errorf("clear alias: %v", err)
	}
	if _, err := runRoot(t, root, "quit"); err != nil {
		t.Errorf("quit alias: %v", err)
	}
}

func TestUnknownCommand(t *testing.T) {
	state := LoadState(t.TempDir())
	root := buildRoot(state)
	if _, err := runRoot(t, root, "definitelynotacommand"); err == nil {
		t.Error("expected error for unknown command")
	}
}
