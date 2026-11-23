package loupereg

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type seen struct {
	method, path, query, auth, contentType string
	body                                   Extension
}

// fakeLoupe records what reaches /api/extensions and answers with status.
type fakeLoupe struct {
	srv    *httptest.Server
	status atomic.Int32
	mu     sync.Mutex
	reqs   []seen
	posts  chan struct{}
}

func newFakeLoupe(t *testing.T) *fakeLoupe {
	t.Helper()
	f := &fakeLoupe{posts: make(chan struct{}, 100)}
	f.status.Store(http.StatusOK)
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := seen{method: r.Method, path: r.URL.Path, query: r.URL.RawQuery, auth: r.Header.Get("Authorization"), contentType: r.Header.Get("Content-Type")}
		if r.Method == http.MethodPost {
			raw, _ := io.ReadAll(r.Body)
			dec := json.NewDecoder(strings.NewReader(string(raw)))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&s.body); err != nil {
				t.Errorf("body %q: %v", raw, err)
			}
		}
		f.mu.Lock()
		f.reqs = append(f.reqs, s)
		f.mu.Unlock()
		code := int(f.status.Load())
		w.WriteHeader(code)
		if code != http.StatusOK {
			fmt.Fprint(w, `{"error":"not now"}`)
		}
		if r.Method == http.MethodPost {
			f.posts <- struct{}{}
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeLoupe) requests() []seen {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]seen(nil), f.reqs...)
}

func (f *fakeLoupe) waitPosts(t *testing.T, n int) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for i := 0; i < n; i++ {
		select {
		case <-f.posts:
		case <-deadline:
			t.Fatalf("saw %d of %d registrations", i, n)
		}
	}
}

type lines struct {
	mu sync.Mutex
	l  []string
}

func (l *lines) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.l = append(l.l, fmt.Sprintf(format, args...))
}

func (l *lines) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.l...)
}

func tokenFile(t *testing.T, token string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

var ext = Extension{Name: "slipway", URL: "http://127.0.0.1:18470", Label: "Builds", Page: "/"}

func TestRegisterRepeatsAndUnregisters(t *testing.T) {
	t.Setenv("LOUPE_TOKEN", "")
	f := newFakeLoupe(t)
	logs := &lines{}
	r := &Registrar{
		Loupe: f.srv.URL, Ext: ext, Interval: 20 * time.Millisecond,
		Token: TokenSource(tokenFile(t, "test-token-1"), true), Logf: logs.logf,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		r.Run(ctx)
		close(done)
	}()
	f.waitPosts(t, 3)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after its context ended")
	}
	stop, cancelStop := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelStop()
	if err := r.Unregister(stop); err != nil {
		t.Fatalf("unregister: %v", err)
	}

	reqs := f.requests()
	last := reqs[len(reqs)-1]
	if last.method != http.MethodDelete || last.path != "/api/extensions" || last.query != "name=slipway" || last.auth != "Bearer test-token-1" {
		t.Fatalf("unregister sent %+v", last)
	}
	posts := reqs[:len(reqs)-1]
	if len(posts) < 3 {
		t.Fatalf("%d registrations", len(posts))
	}
	for _, s := range posts {
		if s.method != http.MethodPost || s.path != "/api/extensions" || s.auth != "Bearer test-token-1" ||
			s.contentType != "application/json" || s.body != ext {
			t.Fatalf("registration sent %+v", s)
		}
	}
	// The body carries page even though older loupe builds ignore it.
	raw, _ := json.Marshal(ext)
	if string(raw) != `{"name":"slipway","url":"http://127.0.0.1:18470","label":"Builds","page":"/"}` {
		t.Fatalf("body %s", raw)
	}
	if got := logs.all(); len(got) != 1 || !strings.Contains(got[0], "registered slipway") {
		t.Fatalf("logged %q, want one line for the first registration", got)
	}
}

// A failure is logged once when it starts and once when it clears, not on
// every attempt.
func TestLogsOncePerChange(t *testing.T) {
	t.Setenv("LOUPE_TOKEN", "")
	f := newFakeLoupe(t)
	logs := &lines{}
	r := &Registrar{
		Loupe: f.srv.URL, Ext: ext, Interval: 10 * time.Millisecond,
		Token: TokenSource(tokenFile(t, "test-token-2"), true), Logf: logs.logf,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		r.Run(ctx)
		close(done)
	}()
	f.waitPosts(t, 2)
	f.status.Store(http.StatusServiceUnavailable)
	f.waitPosts(t, 5)
	f.status.Store(http.StatusOK)
	f.waitPosts(t, 4)
	cancel()
	<-done

	got := logs.all()
	if len(got) != 3 ||
		!strings.Contains(got[0], "registered slipway") ||
		!strings.Contains(got[1], "registration failed") || !strings.Contains(got[1], "503") ||
		!strings.Contains(got[2], "again") {
		t.Fatalf("logged %q", got)
	}
	for _, l := range got {
		if strings.Contains(l, "test-token-2") {
			t.Fatalf("a log line holds the token: %q", l)
		}
	}
}

func TestTokenSource(t *testing.T) {
	file := tokenFile(t, "from-file")
	t.Setenv("LOUPE_TOKEN", "from-env")
	if got, err := TokenSource(file, false)(); err != nil || got != "from-env" {
		t.Fatalf("env over the default file: %q %v", got, err)
	}
	if got, err := TokenSource(file, true)(); err != nil || got != "from-file" {
		t.Fatalf("an explicit file over env: %q %v", got, err)
	}
	t.Setenv("LOUPE_TOKEN", "")
	if got, err := TokenSource(file, false)(); err != nil || got != "from-file" {
		t.Fatalf("the default file: %q %v", got, err)
	}
	missing := filepath.Join(t.TempDir(), "none")
	if _, err := TokenSource(missing, false)(); err == nil || !strings.Contains(err.Error(), "LOUPE_TOKEN") {
		t.Fatalf("missing file: %v", err)
	}
	empty := tokenFile(t, "  ")
	if _, err := TokenSource(empty, true)(); err == nil {
		t.Fatal("empty token accepted")
	}
}

// With no token there is nothing to send, and loupe never sees a request.
func TestNoTokenSendsNothing(t *testing.T) {
	t.Setenv("LOUPE_TOKEN", "")
	f := newFakeLoupe(t)
	r := &Registrar{Loupe: f.srv.URL, Ext: ext, Token: TokenSource(filepath.Join(t.TempDir(), "none"), true)}
	if err := r.Register(context.Background()); err == nil {
		t.Fatal("registered with no token")
	}
	if n := len(f.requests()); n != 0 {
		t.Fatalf("%d requests reached loupe", n)
	}
}

func TestDefaultClientChecksCertsOffLoopback(t *testing.T) {
	for origin, skip := range map[string]bool{
		"https://localhost:18456":          true,
		"https://127.0.0.1:18456":          true,
		"https://[::1]:18456":              true,
		"https://mac.example.ts.net:18456": false,
		"https://192.0.2.1:18456":          false,
	} {
		tr := DefaultClient(origin).Transport.(*http.Transport)
		got := tr.TLSClientConfig != nil && tr.TLSClientConfig.InsecureSkipVerify
		if got != skip {
			t.Errorf("%s: skips certificate checks %v, want %v", origin, got, skip)
		}
	}
}

func TestCheckOrigin(t *testing.T) {
	for _, ok := range []string{"https://localhost:18456", "http://127.0.0.1:18456", "https://localhost:18456/"} {
		if err := CheckOrigin(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"localhost:18456", "ftp://localhost", "https://", "https://localhost:18456/api"} {
		if err := CheckOrigin(bad); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}
