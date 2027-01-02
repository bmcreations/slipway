package server

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bmcreations/slipway/internal/builds"
	"github.com/bmcreations/slipway/internal/notify"
)

type remoteEnv struct {
	*jobEnv
	key  string
	push *notify.Push
}

// newRemoteEnv is a job env with the remote build page on: its key made,
// and a Push keeping subscriptions in a temp dir.
func newRemoteEnv(t *testing.T) *remoteEnv {
	t.Helper()
	e := newJobEnv(t)
	dir := t.TempDir()
	kf, err := builds.NewKeyFile(filepath.Join(dir, "remote.key"))
	if err != nil {
		t.Fatal(err)
	}
	key, err := kf.Key()
	if err != nil {
		t.Fatal(err)
	}
	push, err := notify.NewPush(filepath.Join(dir, "push"), e.s.Base, nil)
	if err != nil {
		t.Fatal(err)
	}
	e.s.remote, e.s.push = kf, push
	e.s.remoteProjects = remoteProjects(e.runner.Projects())
	return &remoteEnv{jobEnv: e, key: key, push: push}
}

func (e *remoteEnv) page() string { return "/c/" + e.key + "/" }

// remote sends a request to the open handler as the page in a phone's
// browser would: from a tailnet address, and for a write with the request
// header and the page's Origin and Sec-Fetch-Site.
func (e *remoteEnv) remote(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if method != http.MethodGet && method != http.MethodHead {
		req.Header.Set(RequestHeader, "1")
		req.Header.Set("Origin", testBase)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("Content-Type", "application/json")
	}
	return e.openRaw(req, "100.64.0.7")
}

func (e *remoteEnv) openRaw(req *http.Request, addr string) *httptest.ResponseRecorder {
	req.Host = "mac.example.ts.net:18471"
	req.RemoteAddr = addr + ":5555"
	w := httptest.NewRecorder()
	e.open.ServeHTTP(w, req)
	return w
}

func decodeRemoteJob(t *testing.T, w *httptest.ResponseRecorder) RemoteJob {
	t.Helper()
	var j RemoteJob
	if err := json.Unmarshal(w.Body.Bytes(), &j); err != nil {
		t.Fatalf("%d %q: %v", w.Code, w.Body, err)
	}
	return j
}

// A wrong key gets the same 404 as any unknown path, counts as a miss,
// and reaches no route behind the key.
func TestRemoteWrongKey(t *testing.T) {
	e := newRemoteEnv(t)
	nothing := e.get(t, http.MethodGet, testBase+"/nope", "192.0.2.50")
	wrong := strings.Repeat("a", len(e.key))
	for i, p := range []string{
		"/c/" + wrong + "/",
		"/c/" + wrong + "/api/projects",
		"/c/" + wrong + "/api/jobs",
		"/c/" + e.key,
		"/c/",
		"/c/" + e.key + "/../" + e.key + "/",
		"/c/" + e.key + "/%61pi/projects",
		"/c/" + e.key + "/api/../api/projects",
	} {
		w := e.openRaw(httptest.NewRequest(http.MethodGet, p, nil), fmt.Sprintf("192.0.2.%d", 60+i))
		if w.Code != 404 || w.Body.String() != nothing.Body.String() || w.Header().Get("Location") != "" {
			t.Errorf("%s: %d loc=%q\n%s", p, w.Code, w.Header().Get("Location"), w.Body)
		}
		// remote.js reads an HTML 404 as "the key was replaced" and stops.
		if ct := w.Header().Get("Content-Type"); strings.Contains(ct, "json") {
			t.Errorf("%s: Content-Type %q, want the HTML error page", p, ct)
		}
	}
	// A job the right key asks for and serve doesn't keep is a JSON 404.
	if w := e.openRaw(httptest.NewRequest(http.MethodGet, e.page()+"api/jobs/jaaaaaaaaaaaaaaaa", nil), "192.0.2.93"); w.Code != 404 || !strings.Contains(w.Header().Get("Content-Type"), "json") {
		t.Errorf("unknown job: %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	// A wrong key's POST is the same 404, before any check of its headers.
	w := e.openRaw(httptest.NewRequest(http.MethodPost, "/c/"+wrong+"/api/jobs", strings.NewReader(`{"project":"example"}`)), "192.0.2.90")
	if w.Code != 404 || w.Body.String() != nothing.Body.String() {
		t.Errorf("POST with a wrong key: %d\n%s", w.Code, w.Body)
	}
	// Misses add up per address, as on /i/.
	const scanner = "192.0.2.91"
	for i := 0; i < 5; i++ {
		e.openRaw(httptest.NewRequest(http.MethodGet, "/c/"+wrong+"/", nil), scanner)
	}
	if w := e.openRaw(httptest.NewRequest(http.MethodGet, e.page(), nil), scanner); w.Code != http.StatusTooManyRequests {
		t.Errorf("after 5 misses: %d, want 429", w.Code)
	}
	if w := e.openRaw(httptest.NewRequest(http.MethodGet, e.page(), nil), "192.0.2.92"); w.Code != 200 {
		t.Errorf("another address: %d", w.Code)
	}
	if strings.Contains(e.logs.String(), e.key) || strings.Contains(e.logs.String(), wrong) {
		t.Errorf("a key reached the log:\n%s", e.logs)
	}
}

func TestRemotePageAndAssets(t *testing.T) {
	e := newRemoteEnv(t)
	for name, ct := range remoteAssets {
		w := e.remote(t, http.MethodGet, e.page()+name, "")
		if w.Code != 200 || w.Header().Get("Content-Type") != ct {
			t.Errorf("%q: %d %q", name, w.Code, w.Header().Get("Content-Type"))
			continue
		}
		if w.Header().Get("Content-Security-Policy") != remoteCSP || w.Header().Get("Referrer-Policy") != "no-referrer" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%q: headers %v", name, w.Header())
		}
	}
	page := e.remote(t, http.MethodGet, e.page(), "").Body.String()
	for _, want := range []string{`rel="manifest"`, `src="remote.js"`, `apple-mobile-web-app-capable`, `apple-touch-icon`} {
		if !strings.Contains(page, want) {
			t.Errorf("page has no %s", want)
		}
	}
	var m struct {
		StartURL string `json:"start_url"`
		Scope    string `json:"scope"`
		Display  string `json:"display"`
	}
	if err := json.Unmarshal(e.remote(t, http.MethodGet, e.page()+"manifest.webmanifest", "").Body.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	// Relative, so the manifest names no key and moves with a rekey.
	if m.StartURL != "./" || m.Scope != "./" || m.Display != "standalone" {
		t.Errorf("manifest %+v", m)
	}
	for _, p := range []string{"index.html", "style.css", "remote.html", "web.go", "x.js", "api/"} {
		if w := e.remote(t, http.MethodGet, e.page()+p, ""); w.Code != 404 {
			t.Errorf("%s: %d", p, w.Code)
		}
	}
	if w := e.remote(t, http.MethodPost, e.page(), ""); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST page: %d", w.Code)
	}
}

// The page names projects by id and never sends a path, either way.
func TestRemoteProjectsAndJobs(t *testing.T) {
	e := newRemoteEnv(t)
	w := e.remote(t, http.MethodGet, e.page()+"api/projects", "")
	var res RemoteProjectsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if len(res.Projects) != 1 || res.Projects[0].ID != "example" || res.Projects[0].Name != "example" || strings.Join(res.Projects[0].Platforms, ",") != "android" {
		t.Fatalf("projects %+v", res.Projects)
	}
	if strings.Contains(w.Body.String(), e.project) {
		t.Errorf("projects carry a path: %s", w.Body)
	}

	w = e.remote(t, http.MethodPost, e.page()+"api/jobs", `{"project": "example"}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	j := decodeRemoteJob(t, w)
	if j.Project != "example" || j.Name != "example" || strings.Contains(w.Body.String(), e.project) {
		t.Fatalf("created %s", w.Body)
	}
	if spec := e.started(t); spec.Dir != e.project || !spec.Verify {
		t.Fatalf("spec %+v", spec)
	}
	list := e.remote(t, http.MethodGet, e.page()+"api/jobs", "")
	if !strings.Contains(list.Body.String(), j.ID) || strings.Contains(list.Body.String(), e.project) {
		t.Fatalf("list %s", list.Body)
	}
	e.fake.release <- json.RawMessage(`{"key": "abcdefghijklmnopqrstuvwxyz", "name": "Example"}`)
	deadline := time.Now().Add(10 * time.Second)
	for {
		got := decodeRemoteJob(t, e.remote(t, http.MethodGet, e.page()+"api/jobs/"+j.ID, ""))
		if got.State == "succeeded" {
			// The store has no such build: the key stays for the page.
			if got.BuildKey != "abcdefghijklmnopqrstuvwxyz" || got.Build != nil || got.LogTail == "" {
				t.Fatalf("succeeded %+v", got)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("still %s", got.State)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if w := e.remote(t, http.MethodGet, e.page()+"api/jobs/nope", ""); w.Code != 404 {
		t.Errorf("unknown job: %d", w.Code)
	}
}

// A job from the page takes a project id, a ref and a platform, and
// nothing else: not a path, not verify.
func TestRemoteJobRefusals(t *testing.T) {
	e := newRemoteEnv(t)
	for _, c := range []struct {
		body string
		code int
	}{
		{`{"project": "other"}`, http.StatusForbidden},
		{fmt.Sprintf(`{"project": %q}`, e.project), http.StatusForbidden},
		{`{"project": "example", "verify": false}`, http.StatusBadRequest},
		{`{"project": "example", "dir": "/tmp"}`, http.StatusBadRequest},
		{`{"project": "example", "ref": "--upload-pack=x"}`, http.StatusBadRequest},
		{`{"project": "example", "platform": "windows"}`, http.StatusBadRequest},
		{`{"project": "example"} {"project": "example"}`, http.StatusBadRequest},
		{`[]`, http.StatusBadRequest},
		{`{"project": "example", "ref": "` + strings.Repeat("a", 9000) + `"}`, http.StatusBadRequest},
	} {
		if w := e.remote(t, http.MethodPost, e.page()+"api/jobs", c.body); w.Code != c.code {
			t.Errorf("%.80s: %d, want %d: %s", c.body, w.Code, c.code, w.Body)
		}
	}
	if len(e.runner.List()) != 0 {
		t.Fatalf("a refused request made a job: %+v", e.runner.List())
	}
}

// Writes need the request header, and when the browser sends them, the
// page's own Origin and a same-origin Sec-Fetch-Site. Reads need none.
func TestRemoteCSRF(t *testing.T) {
	e := newRemoteEnv(t)
	send := func(method, path string, hdr map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(`{"project": "example"}`))
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		return e.openRaw(req, "100.64.0.8")
	}
	for name, hdr := range map[string]map[string]string{
		"no header":         {"Origin": testBase},
		"header 0":          {RequestHeader: "0"},
		"foreign origin":    {RequestHeader: "1", "Origin": "https://evil.example"},
		"other port":        {RequestHeader: "1", "Origin": "https://mac.example.ts.net:18456"},
		"null origin":       {RequestHeader: "1", "Origin": "null"},
		"cross-site":        {RequestHeader: "1", "Sec-Fetch-Site": "cross-site"},
		"same-site":         {RequestHeader: "1", "Sec-Fetch-Site": "same-site"},
		"none (typed, bar)": {RequestHeader: "1", "Sec-Fetch-Site": "none"},
	} {
		for _, route := range []string{"api/jobs", "api/push/subscribe"} {
			if w := send(http.MethodPost, e.page()+route, hdr); w.Code != http.StatusForbidden {
				t.Errorf("%s %s: %d %s", name, route, w.Code, w.Body)
			}
		}
	}
	if len(e.runner.List()) != 0 {
		t.Fatal("a refused write made a job")
	}
	if w := send(http.MethodOptions, e.page()+"api/jobs", map[string]string{"Origin": "https://evil.example", "Access-Control-Request-Method": "POST"}); w.Code != http.StatusMethodNotAllowed || w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("OPTIONS: %d %v", w.Code, w.Header())
	}
	// A client that sends neither Origin nor Sec-Fetch-Site, such as curl,
	// passes with the header alone.
	if w := send(http.MethodPost, e.page()+"api/jobs", map[string]string{RequestHeader: "1"}); w.Code != http.StatusAccepted {
		t.Errorf("header alone: %d %s", w.Code, w.Body)
	}
	// Reads need nothing.
	if w := send(http.MethodGet, e.page()+"api/jobs", nil); w.Code != 200 || w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("GET: %d", w.Code)
	}
}

func TestRemoteStreamAndCancel(t *testing.T) {
	e := newRemoteEnv(t)
	j := decodeRemoteJob(t, e.remote(t, http.MethodPost, e.page()+"api/jobs", `{"project": "example"}`))
	e.started(t)
	ts := httptest.NewServer(e.open)
	t.Cleanup(ts.Close)
	res, err := http.Get(ts.URL + e.page() + "api/jobs/" + j.ID + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("events: %d %s", res.StatusCode, res.Header.Get("Content-Type"))
	}
	if w := e.remote(t, http.MethodDelete, e.page()+"api/jobs/"+j.ID, ""); w.Code != 200 || !decodeRemoteJob(t, w).Canceling {
		t.Fatalf("cancel: %d %s", w.Code, w.Body)
	}
	var names []string
	var done RemoteJob
	readEvents(t, res.Body, func(ev event) {
		names = append(names, ev.name)
		if strings.Contains(ev.data, e.project) {
			t.Errorf("%s event carries a path: %s", ev.name, ev.data)
		}
		if ev.name == "done" {
			if err := json.Unmarshal([]byte(ev.data), &done); err != nil {
				t.Fatal(err)
			}
		}
	})
	if done.State != "canceled" || done.Project != "example" || names[0] != "state" {
		t.Fatalf("events %v, done %+v", names, done)
	}
	if w := e.remote(t, http.MethodDelete, e.page()+"api/jobs/nope", ""); w.Code != 404 {
		t.Errorf("cancel unknown: %d", w.Code)
	}
}

func TestRemoteLinkAndRekey(t *testing.T) {
	e := newRemoteEnv(t)
	var link RemoteLinkResponse
	w := e.do(t, httptest.NewRequest(http.MethodGet, "/api/remote/link", nil))
	if err := json.Unmarshal(w.Body.Bytes(), &link); err != nil || link.Link != testBase+e.page() {
		t.Fatalf("link: %d %s", w.Code, w.Body)
	}
	if w := e.do(t, httptest.NewRequest(http.MethodGet, "/api/remote/qr.png", nil)); w.Code != 200 || w.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("qr: %d %v", w.Code, w.Header())
	}
	if err := e.push.Subscribe(testSubscription(t, "https://web.push.apple.com/abc")); err != nil {
		t.Fatal(err)
	}
	// Rekey is POST only, and needs the loopback request header.
	if w := e.do(t, httptest.NewRequest(http.MethodGet, "/api/remote/rekey", nil)); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET rekey: %d", w.Code)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/remote/rekey", nil)
	req.Host = testAPIHost
	if w := e.raw(req); w.Code != http.StatusForbidden {
		t.Fatalf("rekey without the header: %d", w.Code)
	}
	w = e.do(t, httptest.NewRequest(http.MethodPost, "/api/remote/rekey", nil))
	var fresh RemoteLinkResponse
	if err := json.Unmarshal(w.Body.Bytes(), &fresh); err != nil || fresh.Link == link.Link || !strings.HasPrefix(fresh.Link, testBase+"/c/") {
		t.Fatalf("rekey: %d %s", w.Code, w.Body)
	}
	if w := e.remote(t, http.MethodGet, e.page(), ""); w.Code != 404 {
		t.Errorf("old page after rekey: %d", w.Code)
	}
	if w := e.remote(t, http.MethodGet, strings.TrimPrefix(fresh.Link, testBase), ""); w.Code != 200 {
		t.Errorf("new page: %d", w.Code)
	}
	if e.push.Count() != 0 {
		t.Errorf("rekey kept %d push subscriptions", e.push.Count())
	}
	// Not on the TLS listener.
	if w := e.get(t, http.MethodGet, testBase+"/api/remote/link", "192.0.2.70"); w.Code != 404 || strings.Contains(w.Body.String(), "/c/") {
		t.Errorf("link on the open listener: %d %s", w.Code, w.Body)
	}
}

// With no project to build, the page is off and so is its link.
func TestRemoteOff(t *testing.T) {
	e := newEnv(t, 0)
	kf, err := builds.NewKeyFile(filepath.Join(t.TempDir(), "remote.key"))
	if err != nil {
		t.Fatal(err)
	}
	key, _ := kf.Key()
	e.s.remote = kf
	if w := e.get(t, http.MethodGet, testBase+"/c/"+key+"/", "192.0.2.71"); w.Code != 404 {
		t.Errorf("page: %d", w.Code)
	}
	if w := e.do(t, httptest.NewRequest(http.MethodGet, "/api/remote/link", nil)); w.Code != 404 || !strings.Contains(w.Body.String(), "-project") {
		t.Errorf("link: %d %s", w.Code, w.Body)
	}
}

// testSubscription is a subscription as a browser makes one, for endpoint.
func testSubscription(t *testing.T, endpoint string) notify.Subscription {
	t.Helper()
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	_, _ = rand.Read(auth)
	var s notify.Subscription
	s.Endpoint = endpoint
	s.Keys.P256dh = base64.RawURLEncoding.EncodeToString(k.PublicKey().Bytes())
	s.Keys.Auth = base64.RawURLEncoding.EncodeToString(auth)
	return s
}

// subJSON is s as PushSubscription.toJSON() writes it.
func subJSON(s notify.Subscription) string {
	b, _ := json.Marshal(map[string]any{
		"endpoint": s.Endpoint, "expirationTime": nil,
		"keys": map[string]string{"p256dh": s.Keys.P256dh, "auth": s.Keys.Auth},
	})
	return string(b)
}

func TestRemotePushRoutes(t *testing.T) {
	e := newRemoteEnv(t)
	var cfg RemoteConfigResponse
	if err := json.Unmarshal(e.remote(t, http.MethodGet, e.page()+"api/config", "").Body.Bytes(), &cfg); err != nil {
		t.Fatal(err)
	}
	if !cfg.Push || cfg.VAPIDKey != e.push.PublicKey() || cfg.Fetch {
		t.Fatalf("config %+v", cfg)
	}
	sub := testSubscription(t, "https://web.push.apple.com/QKC1example")
	raw := subJSON(sub)
	if w := e.remote(t, http.MethodPost, e.page()+"api/push/subscribe", raw); w.Code != 200 || !e.push.Subscribed(sub.Endpoint) {
		t.Fatalf("subscribe: %d %s", w.Code, w.Body)
	}
	evil := testSubscription(t, "https://169.254.169.254/latest")
	if w := e.remote(t, http.MethodPost, e.page()+"api/push/subscribe", subJSON(evil)); w.Code != 400 || !strings.Contains(w.Body.String(), "169.254.169.254") {
		t.Fatalf("foreign endpoint: %d %s", w.Code, w.Body)
	}
	if w := e.remote(t, http.MethodPost, e.page()+"api/push/test", `{"endpoint": "https://web.push.apple.com/other"}`); w.Code != 404 {
		t.Fatalf("test for an unknown subscription: %d %s", w.Code, w.Body)
	}
	if w := e.remote(t, http.MethodGet, e.page()+"api/push/subscribe", ""); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET subscribe: %d", w.Code)
	}
	if w := e.remote(t, http.MethodPost, e.page()+"api/push/unsubscribe", fmt.Sprintf(`{"endpoint": %q}`, sub.Endpoint)); w.Code != 200 || e.push.Count() != 0 {
		t.Fatalf("unsubscribe: %d %s", w.Code, w.Body)
	}
	e.s.push = nil
	if w := e.remote(t, http.MethodPost, e.page()+"api/push/subscribe", raw); w.Code != 404 {
		t.Fatalf("push off: %d", w.Code)
	}
}

func TestRemoteRefsAndFetch(t *testing.T) {
	e := newRemoteEnv(t)
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", e.project, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q", "-b", "main")
	git("add", ".")
	git("commit", "-q", "-m", "first")
	git("branch", "feature/x")
	w := e.remote(t, http.MethodGet, e.page()+"api/projects/example/refs", "")
	body, _ := io.ReadAll(w.Body)
	if w.Code != 200 || !strings.Contains(string(body), `"feature/x"`) || !strings.Contains(string(body), `"head":"main"`) {
		t.Fatalf("refs: %d %s", w.Code, body)
	}
	if w := e.remote(t, http.MethodGet, e.page()+"api/projects/other/refs", ""); w.Code != 404 {
		t.Errorf("unknown project: %d", w.Code)
	}
	// Fetch is off unless serve allows it.
	if w := e.remote(t, http.MethodPost, e.page()+"api/projects/example/fetch", ""); w.Code != 404 || !strings.Contains(w.Body.String(), "-remote-fetch") {
		t.Errorf("fetch while off: %d %s", w.Code, w.Body)
	}
}

func TestMaskHome(t *testing.T) {
	t.Setenv("HOME", "/Users/someone")
	for in, want := range map[string]string{
		"==> check out main in /Users/someone/dev/app/.wt": "==> check out main in ~/dev/app/.wt",
		"/Users/someonex/file":                             "/Users/someonex/file",
		"no paths here":                                    "no paths here",
	} {
		if got := maskHome(in); got != want {
			t.Errorf("maskHome(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRemoteRekeyWithoutLinks(t *testing.T) {
	e := newRemoteEnv(t)
	if err := e.push.Subscribe(testSubscription(t, "https://web.push.apple.com/abc")); err != nil {
		t.Fatal(err)
	}
	const reason = "Install links are off: this Mac has no Tailscale address."
	e.s.SetPublic("", reason)
	for _, path := range []string{"link", "qr.png"} {
		w := e.do(t, httptest.NewRequest(http.MethodGet, "/api/remote/"+path, nil))
		if w.Code != 503 || !strings.Contains(w.Body.String(), reason) {
			t.Errorf("%s: %d %s", path, w.Code, w.Body)
		}
	}
	w := e.do(t, httptest.NewRequest(http.MethodPost, "/api/remote/rekey", nil))
	var res RemoteLinkResponse
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &res) != nil || res.Link != "" || res.Reason != reason || e.push.Count() != 0 {
		t.Fatalf("rekey: %d %s, subscriptions %d", w.Code, w.Body, e.push.Count())
	}
	e.s.SetPublic(testBase, "")
	if w := e.remote(t, http.MethodGet, e.page(), ""); w.Code != 404 {
		t.Errorf("old page after recovery: %d", w.Code)
	}
}
