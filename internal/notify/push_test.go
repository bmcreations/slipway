package notify

import (
	"context"
	"crypto/ecdh"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmcreations/slipway/internal/builds"
	"github.com/bmcreations/slipway/internal/jobs"
)

// browser is one subscribed browser: its keys, as PushManager makes them.
type browser struct {
	priv *ecdh.PrivateKey
	auth []byte
}

func newBrowser(t *testing.T) browser {
	t.Helper()
	priv, err := ecdh.P256().GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	for i := range auth {
		auth[i] = byte(i * 7)
	}
	return browser{priv: priv, auth: auth}
}

func (b browser) sub(endpoint string) Subscription {
	var s Subscription
	s.Endpoint = endpoint
	s.Keys.P256dh = b64.EncodeToString(b.priv.PublicKey().Bytes())
	s.Keys.Auth = b64.EncodeToString(b.auth)
	return s
}

// received is one request a fake push service got.
type received struct {
	path    string
	header  http.Header
	payload pushPayload
	err     error
}

// pushService is an httptest push service. Each endpoint path answers the
// status set for it, 201 by default.
type pushService struct {
	*httptest.Server
	mu     sync.Mutex
	status map[string]int
	got    []received
}

func newPushService(t *testing.T, browsers map[string]browser) *pushService {
	ps := &pushService{status: map[string]int{}}
	ps.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		rec := received{path: r.URL.Path, header: r.Header.Clone()}
		if b, ok := browsers[r.URL.Path]; ok {
			plain, err := decrypt(body, b.priv, b.auth)
			if err == nil {
				err = json.Unmarshal(plain, &rec.payload)
			}
			rec.err = err
		}
		ps.mu.Lock()
		ps.got = append(ps.got, rec)
		status := ps.status[r.URL.Path]
		ps.mu.Unlock()
		if status == 0 {
			status = http.StatusCreated
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(ps.Close)
	return ps
}

func testSubject() string { return "mailto:builds@example.com" }

func newTestPush(t *testing.T, ps *pushService) *Push {
	t.Helper()
	p, err := NewPush(filepath.Join(t.TempDir(), "push"), testSubject, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	if ps != nil {
		// Only the transport (which trusts the test certificate): the
		// client's redirect policy stays the one under test.
		p.client.Transport = ps.Client().Transport
		base, _ := url.Parse(ps.URL)
		p.allowed = func(u *url.URL) error {
			if u.Host == base.Host {
				return nil
			}
			return allowedEndpoint(u)
		}
	}
	return p
}

func TestAllowedEndpoint(t *testing.T) {
	for _, ok := range []string{
		"https://web.push.apple.com/QGuQyavXutnMH",
		"https://fcm.googleapis.com/fcm/send/abc:def",
		"https://updates.push.services.mozilla.com/wpush/v2/gAAA",
		"https://wns2-par02p.notify.windows.com/w/?token=x",
		"https://web.push.apple.com:443/x",
	} {
		u, _ := url.Parse(ok)
		if err := allowedEndpoint(u); err != nil {
			t.Errorf("%s refused: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"http://web.push.apple.com/x",           // not https
		"https://web.push.apple.com:8443/x",     // another port
		"https://push.apple.com.example.com/x",  // look-alike
		"https://evilpush.apple.com.evil/x",     // look-alike
		"https://example.com/push.apple.com",    // host is what counts
		"https://127.0.0.1/x",                   // an address
		"https://user@web.push.apple.com/x",     // credentials
		"https://notpush.apple.com/x",           // suffix without a dot
		"https://localhost/x",                   // loopback
		"https://169.254.169.254/latest/x",      // metadata address
		"https://[::1]/x",                       // IPv6 loopback
		"https://fcm.googleapis.com.attacker/x", // look-alike
	} {
		u, _ := url.Parse(bad)
		if err := allowedEndpoint(u); err == nil {
			t.Errorf("%s allowed", bad)
		}
	}
}

func TestSubscriptionsAreKept(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "push")
	p, err := NewPush(dir, testSubject, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	b := newBrowser(t)
	s := b.sub("https://web.push.apple.com/one")
	if err := p.Subscribe(s); err != nil {
		t.Fatal(err)
	}
	// Subscribing again replaces, not duplicates.
	if err := p.Subscribe(s); err != nil || p.Count() != 1 {
		t.Fatalf("resubscribe: %d %v", p.Count(), err)
	}
	fi, err := os.Stat(filepath.Join(dir, "subscriptions.json"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("subscriptions file %v %v, want 0600", fi, err)
	}
	if fi, err := os.Stat(filepath.Join(dir, "vapid.json")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("vapid file %v %v, want 0600", fi, err)
	}

	// A restart keeps both the subscription and the key it was made for.
	again, err := NewPush(dir, testSubject, t.Logf)
	if err != nil || !again.Subscribed(s.Endpoint) || again.PublicKey() != p.PublicKey() {
		t.Fatalf("after restart: %v subscribed=%v", err, again.Subscribed(s.Endpoint))
	}
	if ok, err := again.Unsubscribe(s.Endpoint); !ok || err != nil || again.Count() != 0 {
		t.Errorf("unsubscribe %v %v %d", ok, err, again.Count())
	}
	if ok, _ := again.Unsubscribe(s.Endpoint); ok {
		t.Error("a second unsubscribe found it")
	}

	// The oldest go past the cap.
	for i := range maxSubscriptions + 3 {
		if err := p.Subscribe(b.sub("https://web.push.apple.com/" + strings.Repeat("x", i+1))); err != nil {
			t.Fatal(err)
		}
	}
	if p.Count() != maxSubscriptions || p.Subscribed("https://web.push.apple.com/x") {
		t.Errorf("kept %d, oldest kept %v", p.Count(), p.Subscribed("https://web.push.apple.com/x"))
	}
	if err := p.Clear(); err != nil || p.Count() != 0 {
		t.Errorf("clear %v %d", err, p.Count())
	}
}

func TestSubscribeRefuses(t *testing.T) {
	p := newTestPush(t, nil)
	b := newBrowser(t)
	cases := map[string]Subscription{
		"host":     b.sub("https://attacker.example/push"),
		"http":     b.sub("http://web.push.apple.com/x"),
		"too long": b.sub("https://web.push.apple.com/" + strings.Repeat("a", maxEndpoint)),
	}
	bad := b.sub("https://web.push.apple.com/x")
	bad.Keys.P256dh = "AAAA"
	cases["p256dh"] = bad
	bad = b.sub("https://web.push.apple.com/x")
	bad.Keys.Auth = b64.EncodeToString([]byte("short"))
	cases["auth"] = bad
	for name, s := range cases {
		if err := p.Subscribe(s); err == nil {
			t.Errorf("%s: subscribed", name)
		}
	}
	err := p.Subscribe(b.sub("https://attacker.example/push"))
	if err == nil || !strings.Contains(err.Error(), "attacker.example") {
		t.Errorf("refusal %v should name the host", err)
	}
	if p.Count() != 0 {
		t.Errorf("kept %d", p.Count())
	}
}

func TestSendEncryptsAndSigns(t *testing.T) {
	phone, tablet := newBrowser(t), newBrowser(t)
	ps := newPushService(t, map[string]browser{"/phone": phone, "/tablet": tablet})
	p := newTestPush(t, ps)
	for path, b := range map[string]browser{"/phone": phone, "/tablet": tablet} {
		if err := p.Subscribe(b.sub(ps.URL + path)); err != nil {
			t.Fatal(err)
		}
	}
	m := Message{Title: "Example is ready to install", Body: "2026.11.3 (272.1130.1344) · main · iOS", URL: "https://mac.example.ts.net:18471/c/k/?job=j1", Tag: "j1", Urgent: true}
	sent, err := p.Send(context.Background(), m, "")
	if err != nil || sent != 2 {
		t.Fatalf("sent %d, %v", sent, err)
	}
	if len(ps.got) != 2 {
		t.Fatalf("service got %d requests", len(ps.got))
	}
	for _, r := range ps.got {
		if r.err != nil {
			t.Fatalf("%s: the browser could not read it: %v", r.path, r.err)
		}
		want := pushPayload{Title: m.Title, Body: m.Body, URL: m.URL, Tag: "j1"}
		if r.payload != want {
			t.Errorf("%s: payload %+v", r.path, r.payload)
		}
		h := r.header
		if h.Get("Content-Encoding") != "aes128gcm" || h.Get("TTL") != "86400" || h.Get("Urgency") != "high" {
			t.Errorf("%s: headers %v", r.path, h)
		}
		claims, key := checkVAPID(t, h.Get("Authorization"))
		if claims.Aud != ps.URL || claims.Sub != "mailto:builds@example.com" {
			t.Errorf("claims %+v: aud should be the push service's origin %s", claims, ps.URL)
		}
		if b64.EncodeToString(key) != p.PublicKey() {
			t.Error("k= is not serve's VAPID key")
		}
	}

	// Only one subscription, when asked.
	ps.got = nil
	if sent, err := p.Send(context.Background(), m, ps.URL+"/tablet"); err != nil || sent != 1 || len(ps.got) != 1 || ps.got[0].path != "/tablet" {
		t.Errorf("one: sent %d %v %v", sent, err, ps.got)
	}
	if _, err := p.Send(context.Background(), m, ps.URL+"/nobody"); err == nil {
		t.Error("sent to an endpoint that is not subscribed")
	}
}

func TestSendDropsGoneSubscriptions(t *testing.T) {
	a, b, c := newBrowser(t), newBrowser(t), newBrowser(t)
	ps := newPushService(t, map[string]browser{"/gone": a, "/missing": b, "/busy": c})
	ps.status["/gone"] = http.StatusGone
	ps.status["/missing"] = http.StatusNotFound
	ps.status["/busy"] = http.StatusTooManyRequests
	p := newTestPush(t, ps)
	for path, br := range map[string]browser{"/gone": a, "/missing": b, "/busy": c} {
		if err := p.Subscribe(br.sub(ps.URL + path)); err != nil {
			t.Fatal(err)
		}
	}
	sent, err := p.Send(context.Background(), Message{Title: "t", Body: "b", Tag: "j"}, "")
	if sent != 0 || err == nil || !strings.Contains(err.Error(), "429") {
		t.Errorf("sent %d, %v", sent, err)
	}
	if p.Subscribed(ps.URL+"/gone") || p.Subscribed(ps.URL+"/missing") {
		t.Error("a 404 or 410 subscription was kept")
	}
	if !p.Subscribed(ps.URL + "/busy") {
		t.Error("a 429 subscription was dropped")
	}
	// The drop is on disk too.
	again, _ := NewPush(p.dir, testSubject, t.Logf)
	if again.Count() != 1 {
		t.Errorf("after restart %d subscriptions", again.Count())
	}
}

// A push service that redirects is not followed: the redirect could point
// anywhere.
func TestSendFollowsNoRedirect(t *testing.T) {
	hit := false
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit = true }))
	defer other.Close()
	b := newBrowser(t)
	ps := newPushService(t, map[string]browser{"/r": b})
	ps.Config.Handler = http.RedirectHandler(other.URL+"/elsewhere", http.StatusTemporaryRedirect)
	p := newTestPush(t, ps)
	if err := p.Subscribe(b.sub(ps.URL + "/r")); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Send(context.Background(), Message{Title: "t"}, ""); err == nil {
		t.Error("a redirect counted as sent")
	}
	if hit {
		t.Error("the redirect was followed")
	}
}

func TestNtfy(t *testing.T) {
	var got *http.Request
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		got, body = r, string(raw)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	n, err := NewNtfy(srv.URL+"/slipway-builds", "tk_secret")
	if err != nil {
		t.Fatal(err)
	}
	m := Message{
		Title: "Example is ready to install", Body: "2026.11.3 (272.1130.1344) · main · iOS",
		URL: "https://mac.example.ts.net:18471/c/k/?job=j1", Install: "https://mac.example.ts.net:18471/i/b/",
		Tag: "j1", Urgent: true,
	}
	if err := n.Send(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	h := got.Header
	if got.Method != http.MethodPost || got.URL.Path != "/slipway-builds" || body != m.Body {
		t.Errorf("%s %s %q", got.Method, got.URL.Path, body)
	}
	want := map[string]string{
		"Title": m.Title, "Priority": "high", "Tags": "white_check_mark", "Click": m.URL,
		"Actions": "view, Install, " + m.Install, "Authorization": "Bearer tk_secret",
	}
	for k, v := range want {
		if h.Get(k) != v {
			t.Errorf("%s: %q, want %q", k, h.Get(k), v)
		}
	}

	// A non-ASCII title travels as an RFC 2047 encoded word.
	m = Message{Title: "Café build failed", Body: "x", Failed: true}
	if err := n.Send(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if h := got.Header; h.Get("Title") != "=?UTF-8?b?Q2Fmw6kgYnVpbGQgZmFpbGVk?=" || h.Get("Tags") != "x" || h.Get("Priority") != "default" || h.Get("Click") != "" {
		t.Errorf("failed message headers %v", h)
	}

	for _, bad := range []string{"ntfy.sh/topic", "https://ntfy.sh", "https://ntfy.sh/", "https://u:p@ntfy.sh/t", "https://ntfy.sh/t?auth=x", "ftp://ntfy.sh/t"} {
		if _, err := NewNtfy(bad, ""); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
	if _, err := NewNtfy("https://ntfy.sh/t", "a\nb"); err == nil {
		t.Error("a two-line token was accepted")
	}

	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
	})
	if err := n.Send(context.Background(), m); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("a 401 answered %v", err)
	}
}

func TestMessage(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, builds.ConfigFile), []byte(`{"version": 1, "name": "example", "label": "Example", "android": {"steps": [["true"]], "apk": "a.apk"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	n := New(Config{Base: "https://mac.example.ts.net:18471", PageKey: func() (string, error) { return "pagekeypagekeypagekeypagek", nil }})
	ended := time.Now()
	ok := jobs.Info{
		ID: "jabc", State: jobs.Succeeded, Project: dir, Ref: "feat/x", Platform: "ios", Ended: &ended,
		Result: json.RawMessage(`{"name": "Example", "version": "2026.11.3", "buildNumber": "272.1", "key": "buildkeybuildkeybuildkeybu", "links": {"page": "https://mac.example.ts.net:18471/i/buildkeybuildkeybuildkeybu/"}}`),
	}
	m, sent := n.Message(ok)
	if !sent || m.Title != "Example is ready to install" || m.Body != "2026.11.3 (272.1) · feat/x · iOS" || m.Failed {
		t.Errorf("succeeded: %+v", m)
	}
	if m.URL != "https://mac.example.ts.net:18471/c/pagekeypagekeypagekeypagek/?build=buildkeybuildkeybuildkeybu&job=jabc" {
		t.Errorf("url %s", m.URL)
	}
	if m.Install != "https://mac.example.ts.net:18471/i/buildkeybuildkeybuildkeybu/" {
		t.Errorf("install %s", m.Install)
	}

	// A failure has no build: the name comes from .slipway.json.
	bad := jobs.Info{ID: "jdef", State: jobs.Failed, Project: dir, Platform: "android", Error: "exit status 1\nFAILURE: Build failed"}
	m, sent = n.Message(bad)
	if !sent || m.Title != "Example build failed" || m.Body != "Android · exit status 1" || !m.Failed || m.Install != "" {
		t.Errorf("failed: %+v", m)
	}
	if m.URL != "https://mac.example.ts.net:18471/c/pagekeypagekeypagekeypagek/?job=jdef" {
		t.Errorf("failed url %s", m.URL)
	}

	for _, state := range []string{jobs.Canceled, jobs.Running, jobs.Queued} {
		if _, sent := n.Message(jobs.Info{State: state, Project: dir}); sent {
			t.Errorf("%s sent a notification", state)
		}
	}
	if got := clip(strings.Repeat("é", 200), 11); got != "ééééé…" {
		t.Errorf("clip %q", got)
	}
}

// JobFinished sends to both push and ntfy.
func TestJobFinishedSendsBoth(t *testing.T) {
	b := newBrowser(t)
	ps := newPushService(t, map[string]browser{"/p": b})
	p := newTestPush(t, ps)
	if err := p.Subscribe(b.sub(ps.URL + "/p")); err != nil {
		t.Fatal(err)
	}
	var ntfyBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		ntfyBody = string(raw)
	}))
	defer srv.Close()
	nt, _ := NewNtfy(srv.URL+"/t", "")
	dir := t.TempDir()
	n := New(Config{Base: "https://mac.example", PageKey: func() (string, error) { return "k", nil }, Push: p, Ntfy: nt, Logf: t.Logf})
	n.JobFinished(jobs.Info{ID: "j1", State: jobs.Failed, Project: dir, Platform: "ios", Error: "exit status 65"})
	if len(ps.got) != 1 || ps.got[0].payload.Title != filepath.Base(dir)+" build failed" {
		t.Errorf("push got %+v", ps.got)
	}
	if ntfyBody != "iOS · exit status 65" {
		t.Errorf("ntfy got %q", ntfyBody)
	}
}

func TestPushSubjectTracksPublicBase(t *testing.T) {
	b := newBrowser(t)
	ps := newPushService(t, map[string]browser{"/p": b})
	p := newTestPush(t, ps)
	var base string
	p.subject = func() string { return base }
	if err := p.Subscribe(b.sub(ps.URL + "/p")); err != nil {
		t.Fatal(err)
	}
	for i, origin := range []string{"https://mac.example.ts.net:29471", "https://new.example.ts.net:29471"} {
		base = origin
		if sent, err := p.Send(t.Context(), Message{}, ""); err != nil || sent != 1 {
			t.Fatalf("sent %d: %v", sent, err)
		}
		claims, _ := checkVAPID(t, ps.got[i].header.Get("Authorization"))
		if claims.Sub != base {
			t.Fatalf("sub = %q, want %q", claims.Sub, base)
		}
	}
}

func TestJobFinishedWithoutLinks(t *testing.T) {
	sent := make(chan http.Header, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent <- r.Header.Clone()
	}))
	defer srv.Close()
	nt, err := NewNtfy(srv.URL+"/topic", "")
	if err != nil {
		t.Fatal(err)
	}
	n := New(Config{Ntfy: nt, PageKey: func() (string, error) { return "unused", nil }})
	n.JobFinished(jobs.Info{State: jobs.Succeeded, Platform: "ios", Result: json.RawMessage(`{"name":"Example","links":{"page":"https://old.example.ts.net/i/key/"}}`)})
	select {
	case h := <-sent:
		if h.Get("Click") != "" || h.Get("Actions") != "" {
			t.Error("ntfy included a link while degraded")
		}
	default:
		t.Error("no ntfy notification")
	}
}
