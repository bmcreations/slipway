package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmcreations/slipway/internal/board"
	"github.com/bmcreations/slipway/internal/builds"
)

// fakeBoard is a BoardSource with a fixed status and threads.
type fakeBoard struct {
	mu      sync.Mutex
	st      board.Status
	threads map[string]board.FullThread
	err     error
	reads   int
}

func (f *fakeBoard) Status() board.Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.st
}

func (f *fakeBoard) Thread(_ context.Context, id string) (board.FullThread, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	if f.err != nil {
		return board.FullThread{}, f.err
	}
	t, ok := f.threads[id]
	if !ok {
		return board.FullThread{}, &board.CallError{Verb: "read", Reason: "not_found", Msg: "no such message"}
	}
	return t, nil
}

const (
	idBlocked = "msg_0a1b2c3d-0000-4000-8000-000000000001_1"
	idWaiting = "msg_0a1b2c3d-0000-4000-8000-000000000002_1"
	idReady   = "msg_0a1b2c3d-0000-4000-8000-000000000003_1"
	idMile    = "msg_0a1b2c3d-0000-4000-8000-000000000004_1"
	idMarkup  = "msg_0a1b2c3d-0000-4000-8000-000000000005_1"
)

func fixtureStatus(now time.Time) board.Status {
	viewer := board.Viewer{Actor: "act_viewer", Principal: "prn_viewer", Kind: "person", Handle: "casey", Name: "Casey"}
	agent := board.Author{ID: "usr_agent", Kind: "agent", Handle: "helper", Name: "Helper"}
	msg := func(id, ch, text string, labels map[string]string, task *board.Task) board.Message {
		return board.Message{
			ID: id, Channel: ch, Text: text, Labels: labels, Author: agent,
			By: &board.By{Actor: "act_agent", Principal: "prn_agent"}, CreatedAt: now.Add(-2 * time.Hour), Task: task,
		}
	}
	tasks := []board.Thread{
		{Message: msg(idBlocked, "launch/ios", "Approve the release notes", map[string]string{"kind": "docs"},
			&board.Task{State: board.BlockedSt, Owner: "prn_agent", Blocked: &board.Blocked{Kind: "approval", Reason: "needs a person to sign off"}}), Replies: 2},
		{Message: msg(idReady, "launch/ios", "Cut the build", map[string]string{"kind": "chore"},
			&board.Task{State: board.Ready, Owner: "prn_agent"})},
		{Message: msg(idWaiting, "ops", "Ship it\nafter the build", map[string]string{"kind": "feature"},
			&board.Task{State: board.Waiting, Owner: "prn_viewer", Needs: []string{idReady}})},
		{Message: msg(idMarkup, "ops", `<script>alert(1)</script><b>bold</b>`, map[string]string{"kind": "bug", "x\"y": "<i>"},
			&board.Task{State: board.Ready, Owner: "prn_agent"})},
	}
	recent := []board.Thread{
		{Message: msg(idMile, "launch/ios", "Beta", map[string]string{"kind": "milestone", "date": now.AddDate(0, 0, 3).Format("2006-01-02")}, nil)},
	}
	return board.Status{Snapshot: &board.Snapshot{
		Viewer: viewer, Channels: []string{"launch/ios", "ops"}, Tasks: tasks, Recent: recent, FetchedAt: now.Add(-30 * time.Second),
	}}
}

func newBoardEnv(t *testing.T) (*env, *fakeBoard, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := builds.NewStore(filepath.Join(dir, "builds"))
	if err != nil {
		t.Fatal(err)
	}
	keys, err := builds.NewProjectKeys(filepath.Join(dir, "keys.json"))
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(dir, "board.key")
	bk, err := builds.NewKeyFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	fb := &fakeBoard{st: fixtureStatus(time.Now()), threads: map[string]board.FullThread{}}
	fb.threads[idBlocked] = board.FullThread{
		Message: fb.st.Snapshot.Tasks[0].Message,
		Replies: []board.Message{
			{ID: "msg_0a1b2c3d-0000-4000-8000-000000000001_2", Text: "first reply <img src=x>", Author: board.Author{Name: "Helper", Kind: "agent"}, CreatedAt: time.Now().Add(-time.Hour)},
			{ID: "msg_0a1b2c3d-0000-4000-8000-000000000001_3", Text: "second reply", Author: board.Author{Name: "Casey", Kind: "person"}, CreatedAt: time.Now().Add(-time.Minute)},
		},
	}
	logs := &logBuf{}
	s, err := New(Config{Store: st, Keys: keys, PublicBase: testBase, Logf: logs.logf, Board: fb, BoardKey: bk})
	if err != nil {
		t.Fatal(err)
	}
	return &env{s: s, api: s.APIHandler(testPort), open: s.OpenHandler(), store: st, logs: logs}, fb, keyPath
}

func (e *env) boardLink(t *testing.T) string {
	t.Helper()
	w := e.do(t, httptest.NewRequest(http.MethodGet, "/api/board/link", nil))
	if w.Code != 200 {
		t.Fatalf("link: %d %s", w.Code, w.Body)
	}
	var r BoardLinkResponse
	if err := json.Unmarshal(w.Body.Bytes(), &r); err != nil {
		t.Fatal(err)
	}
	return r.Link
}

var absURL = regexp.MustCompile(`(?i)(href|action|src)="(/|https?:)`)

// noAbsoluteLinks checks every link on a page is relative, so it works at
// /board/, /b/<key>/ and under loupe's /api/ext/slipway/board/.
func noAbsoluteLinks(t *testing.T, name, body string) {
	t.Helper()
	if m := absURL.FindString(body); m != "" {
		t.Errorf("%s: a link that is not relative: %s", name, m)
	}
	if strings.Contains(body, "<script") {
		t.Errorf("%s: the page carries a script", name)
	}
}

func TestBoardOff(t *testing.T) {
	e := newEnv(t, 0)
	w := e.do(t, httptest.NewRequest(http.MethodGet, "/board/", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "-board-url") {
		t.Fatalf("/board/ when off: %d\n%s", w.Code, w.Body)
	}
	for _, p := range []string{"/api/board", "/api/board/link", "/api/board/qr.png"} {
		if w := e.do(t, httptest.NewRequest(http.MethodGet, p, nil)); w.Code != 404 || !strings.Contains(errorOf(t, w), "-board-url") {
			t.Errorf("%s when off: %d %s", p, w.Code, w.Body)
		}
	}
	if w := e.do(t, httptest.NewRequest(http.MethodPost, "/api/board/rekey", nil)); w.Code != 404 {
		t.Errorf("rekey when off: %d", w.Code)
	}
	// With the board off, /b/ is 404 for any key, and a miss.
	addr := "192.0.2.60"
	for i := 0; i < missLimit; i++ {
		if w := e.get(t, http.MethodGet, testBase+"/b/"+builds.NewKey()+"/", addr); w.Code != 404 {
			t.Fatalf("/b/ when off: %d", w.Code)
		}
	}
	if w := e.get(t, http.MethodGet, testBase+"/b/"+builds.NewKey()+"/", addr); w.Code != 429 {
		t.Fatalf("misses on /b/ when off were not counted: %d", w.Code)
	}
}

func TestBoardNeedsBothSourceAndKey(t *testing.T) {
	dir := t.TempDir()
	st, _ := builds.NewStore(filepath.Join(dir, "builds"))
	keys, _ := builds.NewProjectKeys(filepath.Join(dir, "keys.json"))
	if _, err := New(Config{Store: st, Keys: keys, PublicBase: testBase, Board: &fakeBoard{}}); err == nil {
		t.Fatal("a board with no key was accepted")
	}
}

func TestBoardRedirectIsRelative(t *testing.T) {
	e, _, _ := newBoardEnv(t)
	w := e.do(t, httptest.NewRequest(http.MethodGet, "/board", nil))
	if w.Code != http.StatusFound || w.Header().Get("Location") != "board/" {
		t.Fatalf("/board: %d Location %q, want 302 board/", w.Code, w.Header().Get("Location"))
	}
}

func TestBoardPage(t *testing.T) {
	e, _, _ := newBoardEnv(t)
	w := e.do(t, httptest.NewRequest(http.MethodGet, "/board/", nil))
	body := w.Body.String()
	if w.Code != 200 || w.Header().Get("Content-Type") != "text/html; charset=utf-8" {
		t.Fatalf("/board/: %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") {
		t.Errorf("CSP %q", csp)
	}
	noAbsoluteLinks(t, "/board/", body)
	for _, want := range []string{
		"Needs you", "Milestones", "Approve the release notes", "needs a person to sign off",
		`href="t/` + idBlocked + `"`, // a card opens its thread, relatively
		`href="../">Builds</a>`,      // and back to the Builds page
		"Ship it\nafter the build",   // newlines kept
		"Cut the build",              // what the waiting task waits on
		`action="./"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/board/ lacks %q", want)
		}
	}
	// Markup in a task is text.
	if strings.Contains(body, "<script>alert") || strings.Contains(body, "<b>bold") || strings.Contains(body, "<i>") {
		t.Error("markup in a task rendered as markup")
	}
	if !strings.Contains(body, "&lt;script&gt;alert(1)&lt;/script&gt;&lt;b&gt;bold&lt;/b&gt;") {
		t.Error("markup in a task is not shown as text")
	}
}

func TestBoardFilterInQuery(t *testing.T) {
	e, _, _ := newBoardEnv(t)
	w := e.do(t, httptest.NewRequest(http.MethodGet, "/board/?channel=ops&state=waiting&q=ship&group=kind", nil))
	body := w.Body.String()
	if w.Code != 200 {
		t.Fatalf("%d", w.Code)
	}
	main := body[strings.Index(body, `class="main"`):]
	if !strings.Contains(main, "Ship it") || strings.Contains(main, "Cut the build</p>") {
		t.Errorf("the filter did not apply:\n%s", main)
	}
	for _, want := range []string{`<option value="ops" selected>`, `<option value="waiting" selected>`, `value="ship"`, `<option value="kind" selected>`} {
		if !strings.Contains(body, want) {
			t.Errorf("the form does not keep %s", want)
		}
	}
}

func TestBoardThreadPage(t *testing.T) {
	e, fb, _ := newBoardEnv(t)
	w := e.do(t, httptest.NewRequest(http.MethodGet, "/board/t/"+idBlocked, nil))
	body := w.Body.String()
	if w.Code != 200 {
		t.Fatalf("thread: %d\n%s", w.Code, body)
	}
	noAbsoluteLinks(t, "thread", body)
	for _, want := range []string{"Approve the release notes", "first reply &lt;img src=x&gt;", "second reply", `href="../">Board</a>`, `href="../../">Builds</a>`, "Replies <span class=\"n\">2</span>"} {
		if !strings.Contains(body, want) {
			t.Errorf("thread lacks %q", want)
		}
	}
	if strings.Contains(body, "<img src=x>") {
		t.Error("markup in a reply rendered as markup")
	}

	// A thread the board doesn't have is 404; an ID that isn't one never
	// reaches the board.
	if w := e.do(t, httptest.NewRequest(http.MethodGet, "/board/t/"+idReady, nil)); w.Code != 404 {
		t.Errorf("unknown thread: %d", w.Code)
	}
	reads := fb.reads
	for _, p := range []string{"/board/t/nope", "/board/t/msg_x_1", "/board/t/" + idBlocked + "/x", "/board/x"} {
		w := e.do(t, httptest.NewRequest(http.MethodGet, p, nil))
		if w.Code != 404 {
			t.Errorf("%s: %d", p, w.Code)
		}
		noAbsoluteLinks(t, p, w.Body.String())
	}
	if fb.reads != reads {
		t.Errorf("an ID that isn't one reached the board (%d reads)", fb.reads-reads)
	}
	// The way back from a 404 lands on the board page.
	w = e.do(t, httptest.NewRequest(http.MethodGet, "/board/x", nil))
	if !strings.Contains(w.Body.String(), `href="./">Back to the board`) {
		t.Errorf("/board/x: no way back\n%s", w.Body)
	}
	w = e.do(t, httptest.NewRequest(http.MethodGet, "/board/t/nope", nil))
	if !strings.Contains(w.Body.String(), `href="./../">Back to the board`) {
		t.Errorf("/board/t/nope: no way back\n%s", w.Body)
	}

	// A thread read the cache refuses is 503 and says so.
	fb.mu.Lock()
	fb.err = board.ErrBusy
	fb.mu.Unlock()
	w = e.do(t, httptest.NewRequest(http.MethodGet, "/board/t/"+idBlocked, nil))
	if w.Code != 503 || !strings.Contains(w.Body.String(), "too many thread reads") {
		t.Errorf("busy: %d\n%s", w.Code, w.Body)
	}
}

func TestBoardStale(t *testing.T) {
	e, fb, _ := newBoardEnv(t)
	since := time.Now().Add(-5 * time.Minute)
	fb.mu.Lock()
	fb.st.StaleSince, fb.st.Error = &since, "vercel board tasks: exit status 1: not signed in"
	fb.mu.Unlock()
	w := e.do(t, httptest.NewRequest(http.MethodGet, "/board/", nil))
	body := w.Body.String()
	if !strings.Contains(body, "Couldn't read the board. The first failed read was 5m ago") {
		t.Errorf("no stale banner:\n%s", body)
	}
	if !strings.Contains(body, "not signed in") || !strings.Contains(body, "Approve the release notes") {
		t.Error("the stale page lost the error or the last good snapshot")
	}

	// Before any read worked, the page says so and shows no empty board.
	fb.mu.Lock()
	fb.st.Snapshot = nil
	fb.mu.Unlock()
	body = e.do(t, httptest.NewRequest(http.MethodGet, "/board/", nil)).Body.String()
	if !strings.Contains(body, "Couldn't read the board yet") {
		t.Errorf("no banner before the first read:\n%s", body)
	}
	if strings.Contains(body, "No tasks match") || strings.Contains(body, "Nothing waits on you") {
		t.Error("a failed read showed as an empty board")
	}
}

func TestBoardAPI(t *testing.T) {
	e, _, keyPath := newBoardEnv(t)
	w := e.do(t, httptest.NewRequest(http.MethodGet, "/api/board", nil))
	var st board.Status
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &st) != nil || st.Snapshot == nil || len(st.Snapshot.Tasks) != 4 {
		t.Fatalf("/api/board: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(keyPath); !os.IsNotExist(err) {
		t.Fatal("the board key was made before the link was asked for")
	}
	link := e.boardLink(t)
	if !strings.HasPrefix(link, testBase+"/b/") || !strings.HasSuffix(link, "/") {
		t.Fatalf("link %q", link)
	}
	key := strings.TrimSuffix(strings.TrimPrefix(link, testBase+"/b/"), "/")
	if !builds.ValidKey(key) || len(key) != len(builds.NewKey()) {
		t.Fatalf("key %q is not an install-length key", key)
	}
	if fi, err := os.Stat(keyPath); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("board.key: %v %v", fi, err)
	}
	if again := e.boardLink(t); again != link {
		t.Fatalf("the link changed between asks: %q then %q", link, again)
	}
	w = e.do(t, httptest.NewRequest(http.MethodGet, "/api/board/qr.png", nil))
	if w.Code != 200 || w.Header().Get("Content-Type") != "image/png" || !strings.HasPrefix(w.Body.String(), "\x89PNG") {
		t.Errorf("qr.png: %d %q", w.Code, w.Header().Get("Content-Type"))
	}
	// Rekey is POST only, and needs the request header.
	if w := e.do(t, httptest.NewRequest(http.MethodGet, "/api/board/rekey", nil)); w.Code != 405 {
		t.Errorf("GET rekey: %d", w.Code)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/board/rekey", nil)
	req.Host = testAPIHost
	if w := e.raw(req); w.Code != 403 {
		t.Errorf("rekey with no request header: %d", w.Code)
	}
	if w := e.do(t, httptest.NewRequest(http.MethodPost, "/api/board/link", nil)); w.Code != 405 {
		t.Errorf("POST link: %d", w.Code)
	}
	if w := e.do(t, httptest.NewRequest(http.MethodGet, "/api/board/nope", nil)); w.Code != 404 {
		t.Errorf("/api/board/nope: %d", w.Code)
	}
}

func TestBoardLinkOnTailnet(t *testing.T) {
	e, fb, _ := newBoardEnv(t)
	link := e.boardLink(t)
	key := strings.TrimSuffix(strings.TrimPrefix(link, testBase+"/b/"), "/")
	const phone = "192.0.2.70"

	w := e.get(t, http.MethodGet, link, phone)
	body := w.Body.String()
	if w.Code != 200 || !strings.Contains(body, "Approve the release notes") {
		t.Fatalf("board link: %d\n%s", w.Code, body)
	}
	if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") {
		t.Errorf("CSP %q", csp)
	}
	if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Error("the board link lacks the open headers")
	}
	noAbsoluteLinks(t, "board link", body)
	// /b/ has no Builds page next to it.
	if strings.Contains(body, ">Builds</a>") {
		t.Error("the tailnet page links to a Builds page it doesn't have")
	}
	if w := e.get(t, http.MethodHead, link, phone); w.Code != 200 {
		t.Errorf("HEAD: %d", w.Code)
	}

	// A thread under the link.
	w = e.get(t, http.MethodGet, link+"t/"+idBlocked, phone)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "second reply") {
		t.Fatalf("thread under the link: %d\n%s", w.Code, w.Body)
	}
	noAbsoluteLinks(t, "thread under the link", w.Body.String())
	if strings.Contains(w.Body.String(), ">Builds</a>") {
		t.Error("the tailnet thread page links to a Builds page")
	}
	if w := e.get(t, http.MethodGet, link+"t/nope", phone); w.Code != 404 {
		t.Errorf("bad thread id under the link: %d", w.Code)
	}

	// Nothing but GET and HEAD.
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
		if w := e.get(t, m, link, phone); w.Code != 405 {
			t.Errorf("%s on the link: %d", m, w.Code)
		}
	}

	// The full key never reaches the log; its first characters do.
	logs := e.logs.String()
	if strings.Contains(logs, key) {
		t.Errorf("the log holds the board key:\n%s", logs)
	}
	if !strings.Contains(logs, "board: GET "+builds.Redact(key)+" page from "+phone+": 200") {
		t.Errorf("the log lacks the redacted open:\n%s", logs)
	}

	// A read that fails renders the last good snapshot, not an error page.
	since := time.Now().Add(-time.Minute)
	fb.mu.Lock()
	fb.st.StaleSince, fb.st.Error = &since, "boom"
	fb.mu.Unlock()
	if w := e.get(t, http.MethodGet, link, phone); w.Code != 200 || !strings.Contains(w.Body.String(), "Approve the release notes") {
		t.Errorf("stale board link: %d", w.Code)
	}
}

func TestBoardWrongKeyAndRekey(t *testing.T) {
	e, _, _ := newBoardEnv(t)
	link := e.boardLink(t)
	key := strings.TrimSuffix(strings.TrimPrefix(link, testBase+"/b/"), "/")

	// No slash after the key, a malformed key and an unknown key are all
	// 404, and all count as misses.
	const scanner = "192.0.2.80"
	for i, p := range []string{"/b/" + key, "/b/nope/", "/b/" + builds.NewKey() + "/", "/b/" + builds.NewKey() + "/t/" + idBlocked} {
		w := e.get(t, http.MethodGet, testBase+p, scanner)
		if w.Code != 404 || w.Header().Get("Location") != "" {
			t.Fatalf("%d %s: %d loc=%q", i, p, w.Code, w.Header().Get("Location"))
		}
		if strings.Contains(w.Body.String(), "Approve") {
			t.Fatalf("%s showed the board", p)
		}
	}
	if w := e.get(t, http.MethodGet, testBase+"/b/"+builds.NewKey()+"/", scanner); w.Code != 404 {
		t.Fatalf("5th miss: %d", w.Code)
	}
	if w := e.get(t, http.MethodGet, link, scanner); w.Code != 429 {
		t.Fatalf("after %d misses the right key got %d, want 429", missLimit, w.Code)
	}
	// Another address is not held up.
	if w := e.get(t, http.MethodGet, link, "192.0.2.81"); w.Code != 200 {
		t.Fatalf("another address: %d", w.Code)
	}
	if strings.Contains(e.logs.String(), key) {
		t.Error("the log holds the board key")
	}

	// Rekey: the old link stops working, the new one works.
	w := e.do(t, httptest.NewRequest(http.MethodPost, "/api/board/rekey", nil))
	var r BoardLinkResponse
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &r) != nil || r.Link == link || !strings.HasPrefix(r.Link, testBase+"/b/") {
		t.Fatalf("rekey: %d %s", w.Code, w.Body)
	}
	if w := e.get(t, http.MethodGet, link, "192.0.2.82"); w.Code != 404 {
		t.Errorf("old link after rekey: %d", w.Code)
	}
	if w := e.get(t, http.MethodGet, r.Link, "192.0.2.82"); w.Code != 200 {
		t.Errorf("new link after rekey: %d", w.Code)
	}
	if got := e.boardLink(t); got != r.Link {
		t.Errorf("link after rekey %q, want %q", got, r.Link)
	}
	if !strings.Contains(e.logs.String(), "rekey: board") {
		t.Error("rekey is not logged")
	}
}

func TestBoardOpenTraversal(t *testing.T) {
	e, _, _ := newBoardEnv(t)
	link := e.boardLink(t)
	key := strings.TrimSuffix(strings.TrimPrefix(link, testBase+"/b/"), "/")
	for i, p := range []string{
		"/b/" + key + "/../../api/board",
		"/b/" + key + "/..%2f..%2fapi%2fboard",
		"/b/%2e%2e/api/board",
		"/b//api/board",
		"/b/" + key + "//t/" + idBlocked,
		"/b/" + key + "/./",
		"/b/" + key + "/../" + key + "/",
		"/b/" + key + "/api/board",
	} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		req.RemoteAddr = fmt.Sprintf("192.0.2.%d:5555", 150+i)
		w := httptest.NewRecorder()
		e.open.ServeHTTP(w, req)
		if w.Code != 404 || w.Header().Get("Location") != "" {
			t.Errorf("%s: %d loc=%q, want 404", p, w.Code, w.Header().Get("Location"))
		}
		if strings.Contains(w.Body.String(), "Approve") || strings.Contains(w.Body.String(), `"snapshot"`) {
			t.Errorf("%s leaked the board", p)
		}
	}
	// The loopback routes are not on the tailnet listener.
	for i, p := range []string{"/board/", "/board/t/" + idBlocked, "/api/board", "/api/board/link", "/b", "/b/"} {
		w := e.get(t, http.MethodGet, testBase+p, fmt.Sprintf("192.0.2.%d", 170+i))
		if w.Code != 404 || strings.Contains(w.Body.String(), "Approve") || strings.Contains(w.Body.String(), key) {
			t.Errorf("%s on the tailnet: %d", p, w.Code)
		}
	}
}
