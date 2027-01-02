package server

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmcreations/slipway/internal/builds"
	"github.com/bmcreations/slipway/web"
)

const (
	testBase    = "https://mac.example.ts.net:18471"
	testPort    = 18470
	testAPIHost = "127.0.0.1:18470"
	// loupeOrigin is the Origin a page opened through loupe sends.
	loupeOrigin = "https://mac.example.ts.net:18456"
)

func zipNamed(t *testing.T, names ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, n := range names {
		w, err := zw.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte("x"))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// logBuf collects log lines, to check what reaches the log.
type logBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *logBuf) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintf(&l.b, format+"\n", args...)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type env struct {
	s         *Server
	api, open http.Handler
	store     *builds.Store
	statusDir string
	logs      *logBuf
}

func newEnv(t *testing.T, maxUpload int64) *env {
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
	logs := &logBuf{}
	statusDir := filepath.Join(dir, "status")
	s, err := New(Config{Store: st, Keys: keys, StatusDir: statusDir, PublicBase: testBase + "/", MaxUpload: maxUpload, Logf: logs.logf})
	if err != nil {
		t.Fatal(err)
	}
	return &env{s: s, api: s.APIHandler(testPort), open: s.OpenHandler(), store: st, statusDir: statusDir, logs: logs}
}

// do sends req to the API handler as the page would, directly on
// loopback: Host is the listener, and anything but GET and HEAD carries
// the request header.
func (e *env) do(t *testing.T, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	req.Host = testAPIHost
	req.RemoteAddr = "127.0.0.1:50000"
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		req.Header.Set(RequestHeader, "1")
	}
	w := httptest.NewRecorder()
	e.api.ServeHTTP(w, req)
	return w
}

// raw sends req to the API handler exactly as given.
func (e *env) raw(req *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	e.api.ServeHTTP(w, req)
	return w
}

// get fetches an install link from the open handler, from addr, with no
// credential of any kind.
func (e *env) get(t *testing.T, method, link, addr string) *httptest.ResponseRecorder {
	t.Helper()
	p := strings.TrimPrefix(link, testBase)
	req := httptest.NewRequest(method, p, nil)
	req.Host = "mac.example.ts.net:18471"
	req.RemoteAddr = addr + ":5555"
	w := httptest.NewRecorder()
	e.open.ServeHTTP(w, req)
	return w
}

type part struct{ name, value string }

func uploadBody(t *testing.T, app []byte, meta any, logText string, fields ...part) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, f := range fields {
		_ = mw.WriteField(f.name, f.value)
	}
	if meta != nil {
		mp, _ := mw.CreateFormField("meta")
		_ = json.NewEncoder(mp).Encode(meta)
	}
	if app != nil {
		fp, _ := mw.CreateFormFile("file", "app")
		_, _ = fp.Write(app)
	}
	if logText != "" {
		lp, _ := mw.CreateFormFile("log", "build.log")
		_, _ = lp.Write([]byte(logText))
	}
	_ = mw.Close()
	return &buf, mw.FormDataContentType()
}

func uploadReq(t *testing.T, query string, app []byte, meta any, logText string, fields ...part) *http.Request {
	t.Helper()
	body, ct := uploadBody(t, app, meta, logText, fields...)
	req := httptest.NewRequest(http.MethodPost, "/api/builds"+query, body)
	req.Header.Set("Content-Type", ct)
	return req
}

func (e *env) upload(t *testing.T, project, platform string, app []byte, meta builds.Meta) (*httptest.ResponseRecorder, BuildInfo) {
	t.Helper()
	w := e.do(t, uploadReq(t, "?project="+project+"&platform="+platform, app, meta, "line one\nline two\n"))
	var bi BuildInfo
	if w.Code == http.StatusCreated {
		if err := json.Unmarshal(w.Body.Bytes(), &bi); err != nil {
			t.Fatal(err)
		}
	}
	return w, bi
}

var iosMeta = builds.Meta{
	Commit: "0123abcd", Branch: "main", Configuration: "Debug", BundleID: "com.example.app",
	Name: "Example & <Co>", Version: "1.4", BuildNumber: "272.1122.2158",
	Signing: &builds.Signing{Kind: "development", Team: "ABCDE12345", ProvisionedDevices: 3},
}

var ipa = func(t *testing.T) []byte {
	return zipNamed(t, "Payload/Example.app/Info.plist", "Payload/Example.app/Example")
}

func (e *env) uploadIOS(t *testing.T) BuildInfo {
	t.Helper()
	w, bi := e.upload(t, "example", "ios", ipa(t), iosMeta)
	if w.Code != http.StatusCreated {
		t.Fatalf("upload: %d %s", w.Code, w.Body)
	}
	return bi
}

func errorOf(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var er ErrorResponse
	if err := json.Unmarshal(w.Body.Bytes(), &er); err != nil || er.Error == "" {
		t.Fatalf("%d: body is not a JSON error: %q", w.Code, w.Body)
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("%d: error Content-Type %q", w.Code, ct)
	}
	return er.Error
}

func noCORS(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	for k := range w.Header() {
		if strings.HasPrefix(strings.ToLower(k), "access-control-") {
			t.Fatalf("response grants CORS: %s: %s", k, w.Header().Get(k))
		}
	}
}

func TestPublicBase(t *testing.T) {
	for in, want := range map[string]string{
		"https://mac.example.ts.net:18471":  "https://mac.example.ts.net:18471",
		"https://mac.example.ts.net:18471/": "https://mac.example.ts.net:18471",
		"https://mac.example.ts.net":        "https://mac.example.ts.net",
	} {
		if got, err := PublicBase(in); err != nil || got != want {
			t.Errorf("%s: %q %v, want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"", "http://mac.example.ts.net:18471", "mac.example.ts.net:18471", "https://",
		"https://mac.example.ts.net:18471/builds", "https://mac.example.ts.net:18471?x=1",
		"https://user@mac.example.ts.net:18471", "https://mac.example.ts.net:",
	} {
		if got, err := PublicBase(in); err == nil {
			t.Errorf("%q accepted as %q", in, got)
		}
	}
}

func TestGuardRefusesForeignHosts(t *testing.T) {
	e := newEnv(t, 0)
	for _, host := range []string{"evil.example:18470", "127.0.0.1:9999", "localhost", "127.0.0.1", "mac.example.ts.net:18470", ""} {
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodOptions} {
			req := httptest.NewRequest(method, "/api/builds", nil)
			req.Host = host
			req.Header.Set(RequestHeader, "1")
			w := e.raw(req)
			if w.Code != http.StatusMisdirectedRequest {
				t.Errorf("%s with Host %q: %d, want 421", method, host, w.Code)
				continue
			}
			errorOf(t, w)
			noCORS(t, w)
		}
	}
	for _, host := range []string{"127.0.0.1:18470", "localhost:18470", "LOCALHOST:18470", "[::1]:18470"} {
		req := httptest.NewRequest(http.MethodGet, "/api/builds", nil)
		req.Host = host
		if w := e.raw(req); w.Code != 200 || strings.TrimSpace(w.Body.String()) != "[]" {
			t.Errorf("Host %q: %d %s", host, w.Code, w.Body)
		}
	}
}

func TestGuardNeedsRequestHeader(t *testing.T) {
	e := newEnv(t, 0)
	bi := e.uploadIOS(t)
	writes := []struct{ method, path string }{
		{http.MethodPost, "/api/builds?project=example&platform=ios"},
		{http.MethodDelete, "/api/builds/" + bi.ID},
		{http.MethodPost, "/api/builds/" + bi.ID + "/pin"},
		{http.MethodPost, "/api/builds/" + bi.ID + "/rekey"},
		{http.MethodPost, "/api/builds/projects/example/rekey"},
		{http.MethodPut, "/api/status/ci"},
		{http.MethodDelete, "/api/status/ci"},
		{http.MethodPost, "/nowhere"},
	}
	for _, c := range writes {
		for _, v := range []string{"", "0", "true"} {
			req := httptest.NewRequest(c.method, c.path, strings.NewReader("{}"))
			req.Host = testAPIHost
			if v != "" {
				req.Header.Set(RequestHeader, v)
			}
			w := e.raw(req)
			if w.Code != http.StatusForbidden || !strings.Contains(errorOf(t, w), RequestHeader) {
				t.Errorf("%s %s with %s=%q: %d %s, want 403 naming the header", c.method, c.path, RequestHeader, v, w.Code, w.Body)
			}
			noCORS(t, w)
		}
	}
	if got, ok := e.store.Get(bi.ID); !ok || got.Pinned || got.Key != bi.Key {
		t.Fatalf("a refused write changed the build: %+v", got)
	}

	// With the header, the same write goes through.
	req := httptest.NewRequest(http.MethodPost, "/api/builds/"+bi.ID+"/pin", nil)
	req.Host = testAPIHost
	req.Header.Set(RequestHeader, "1")
	if w := e.raw(req); w.Code != 200 {
		t.Fatalf("pin with the header: %d %s", w.Code, w.Body)
	}

	// A preflight is refused before the header is looked for, and grants
	// nothing.
	req = httptest.NewRequest(http.MethodOptions, "/api/builds", nil)
	req.Host = testAPIHost
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Access-Control-Request-Method", "POST")
	req.Header.Set("Access-Control-Request-Headers", RequestHeader)
	w := e.raw(req)
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("OPTIONS: %d, want 405", w.Code)
	}
	errorOf(t, w)
	noCORS(t, w)
}

// A request loupe's proxy forwards from /api/ext/slipway/: addressed to the
// registered target, with loupe's Origin, the page's header, and no cookie
// or auth header (loupe strips its own).
func TestGuardPassesLoupeProxiedRequest(t *testing.T) {
	e := newEnv(t, 0)
	proxied := func(req *http.Request) *httptest.ResponseRecorder {
		req.Host = testAPIHost
		req.RemoteAddr = "127.0.0.1:50001"
		req.Header.Set("Origin", loupeOrigin)
		req.Header.Set("X-Forwarded-For", "192.0.2.7")
		req.Header.Set(RequestHeader, "1")
		w := e.raw(req)
		noCORS(t, w)
		return w
	}
	w := proxied(uploadReq(t, "?project=example&platform=android", zipNamed(t, "AndroidManifest.xml"), builds.Meta{}, ""))
	if w.Code != http.StatusCreated {
		t.Fatalf("proxied upload: %d %s", w.Code, w.Body)
	}
	var bi BuildInfo
	_ = json.Unmarshal(w.Body.Bytes(), &bi)
	if w := proxied(httptest.NewRequest(http.MethodPost, "/api/builds/"+bi.ID+"/pin", nil)); w.Code != 200 {
		t.Fatalf("proxied pin: %d %s", w.Code, w.Body)
	}
	if w := proxied(httptest.NewRequest(http.MethodGet, "/api/builds/projects", nil)); w.Code != 200 {
		t.Fatalf("proxied projects: %d %s", w.Code, w.Body)
	}
	if w := proxied(httptest.NewRequest(http.MethodGet, "/", nil)); w.Code != 200 {
		t.Fatalf("proxied page: %d", w.Code)
	}
}

func TestPageAndAssets(t *testing.T) {
	e := newEnv(t, 0)
	for p, c := range map[string]struct{ file, ct string }{
		"/":           {"index.html", "text/html; charset=utf-8"},
		"/index.html": {"index.html", "text/html; charset=utf-8"},
		"/app.js":     {"app.js", "text/javascript; charset=utf-8"},
		"/style.css":  {"style.css", "text/css; charset=utf-8"},
	} {
		want, err := web.FS.ReadFile(c.file)
		if err != nil {
			t.Fatal(err)
		}
		w := e.do(t, httptest.NewRequest(http.MethodGet, p, nil))
		if w.Code != 200 || w.Header().Get("Content-Type") != c.ct || !bytes.Equal(w.Body.Bytes(), want) {
			t.Errorf("%s: %d %s, %d bytes; want %s", p, w.Code, w.Header().Get("Content-Type"), w.Body.Len(), c.file)
		}
	}
	for _, p := range []string{"/web.go", "/api", "/api/", "/api/builds/", "/i/", "/app.js/"} {
		w := e.do(t, httptest.NewRequest(http.MethodGet, p, nil))
		if w.Code != 404 || w.Header().Get("Location") != "" {
			t.Errorf("%s: %d loc=%q, want 404", p, w.Code, w.Header().Get("Location"))
			continue
		}
		errorOf(t, w)
	}
	w := e.do(t, httptest.NewRequest(http.MethodPost, "/", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /: %d", w.Code)
	}
	errorOf(t, w)
}

// An upload through the API handler, then every install link served by
// the open handler with no credential.
func TestUploadEndToEnd(t *testing.T) {
	e := newEnv(t, 0)
	w := e.do(t, uploadReq(t, "", ipa(t), iosMeta, "line one\nline two\n",
		part{"project", "example"}, part{"platform", "ios"}))
	if w.Code != http.StatusCreated {
		t.Fatalf("upload with project and platform as parts: %d %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), `"pruned":[]`) {
		t.Errorf("pruned is not an empty array: %s", w.Body)
	}
	var up UploadResponse
	if err := json.Unmarshal(w.Body.Bytes(), &up); err != nil {
		t.Fatal(err)
	}
	bi := up.BuildInfo
	page := testBase + "/i/" + bi.Key + "/"
	wantLinks := BuildLinks{
		Page:     page,
		File:     page + "app.ipa",
		Manifest: page + "manifest.plist",
		Install:  "itms-services://?action=download-manifest&url=" + strings.NewReplacer(":", "%3A", "/", "%2F").Replace(page+"manifest.plist"),
	}
	if bi.Links != wantLinks {
		t.Fatalf("links:\n got %+v\nwant %+v", bi.Links, wantLinks)
	}
	if bi.Project != "example" || bi.Platform != "ios" || !bi.HasLog || bi.Name != iosMeta.Name || !builds.ValidKey(bi.Key) {
		t.Fatalf("build: %+v", bi.Build)
	}

	// The API lists and reads it back.
	w = e.do(t, httptest.NewRequest(http.MethodGet, "/api/builds?project=example&platform=ios", nil))
	var list BuildListResponse
	_ = json.Unmarshal(w.Body.Bytes(), &list)
	if w.Code != 200 || len(list) != 1 || list[0].ID != bi.ID || list[0].Links != wantLinks {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	for q, n := range map[string]int{"?project=other": 0, "?platform=android": 0, "?project=example": 1} {
		w = e.do(t, httptest.NewRequest(http.MethodGet, "/api/builds"+q, nil))
		_ = json.Unmarshal(w.Body.Bytes(), &list)
		if w.Code != 200 || len(list) != n {
			t.Errorf("list%s: %d %s, want %d", q, w.Code, w.Body, n)
		}
	}
	w = e.do(t, httptest.NewRequest(http.MethodGet, "/api/builds?platform=windows", nil))
	if w.Code != 400 {
		t.Errorf("list for a bad platform: %d", w.Code)
	}
	w = e.do(t, httptest.NewRequest(http.MethodGet, "/api/builds/"+bi.ID, nil))
	var one BuildInfo
	_ = json.Unmarshal(w.Body.Bytes(), &one)
	if w.Code != 200 || one.ID != bi.ID || one.Links != wantLinks {
		t.Fatalf("get: %d %s", w.Code, w.Body)
	}
	w = e.do(t, httptest.NewRequest(http.MethodGet, "/api/builds/"+bi.ID+"/log", nil))
	if w.Code != 200 || w.Body.String() != "line one\nline two\n" || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("log: %d %q %s", w.Code, w.Body, w.Header().Get("Content-Type"))
	}
	w = e.do(t, httptest.NewRequest(http.MethodGet, "/api/builds/"+bi.ID+"/qr.png", nil))
	if w.Code != 200 || w.Header().Get("Content-Type") != "image/png" || !bytes.HasPrefix(w.Body.Bytes(), []byte("\x89PNG")) {
		t.Fatalf("qr: %d %s", w.Code, w.Header().Get("Content-Type"))
	}
	for _, p := range []string{"/api/builds/20990101-000000-ios-local", "/api/builds/" + bi.ID + "/nope", "/api/builds/" + bi.ID + "/install"} {
		if w = e.do(t, httptest.NewRequest(http.MethodGet, p, nil)); w.Code != 404 {
			t.Errorf("%s: %d, want 404", p, w.Code)
		}
	}
	if w = e.do(t, httptest.NewRequest(http.MethodPost, "/api/builds/"+bi.ID+"/install", nil)); w.Code != 404 {
		t.Errorf("install route: %d, want 404 (not ported)", w.Code)
	}

	// The open handler serves it: page, manifest, then the IPA as iOS's
	// installer fetches it (HEAD, GET, a ranged resume).
	const phone = "192.0.2.10"
	w = e.get(t, http.MethodGet, bi.Links.Page, phone)
	if w.Code != 200 {
		t.Fatalf("page: %d %s", w.Code, w.Body)
	}
	body := w.Body.String()
	for _, want := range []string{
		"Example &amp; &lt;Co&gt; 1.4 (272.1122.2158)",
		"main @ 0123abc · Debug",
		"Development-signed for team ABCDE12345.",
		"Installs only on the 3 iPhones in that team&#39;s profile.",
		`href="itms-services://?action=download-manifest&amp;url=https%3a%2f%2fmac.example.ts.net%3a18471%2fi%2f` + strings.ToLower(bi.Key),
		"Developer Mode must be on",
	} {
		if !strings.Contains(strings.ToLower(body), strings.ToLower(want)) {
			t.Errorf("page lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "<script") || strings.Contains(body, "ZgotmplZ") {
		t.Errorf("page has a script or a sanitized link:\n%s", body)
	}

	w = e.get(t, http.MethodGet, bi.Links.Manifest, phone)
	mf := w.Body.String()
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/xml" ||
		!strings.Contains(mf, "<string>"+bi.Links.File+"</string>") ||
		!strings.Contains(mf, "<string>com.example.app</string>") || !strings.Contains(mf, "Example &amp; &lt;Co&gt;") {
		t.Fatalf("manifest: %d\n%s", w.Code, mf)
	}
	w = e.get(t, http.MethodHead, bi.Links.File, phone)
	if w.Code != 200 || w.Header().Get("Content-Length") != strconv.FormatInt(bi.Size, 10) || w.Body.Len() != 0 {
		t.Fatalf("HEAD: %d len=%s body=%d", w.Code, w.Header().Get("Content-Length"), w.Body.Len())
	}
	w = e.get(t, http.MethodGet, bi.Links.File, phone)
	want, _ := os.ReadFile(e.store.AppPath(bi.Build))
	if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), want) || int64(len(want)) != bi.Size || w.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("GET: %d %d %s", w.Code, w.Body.Len(), w.Header().Get("Content-Type"))
	}
	req := httptest.NewRequest(http.MethodGet, strings.TrimPrefix(bi.Links.File, testBase), nil)
	req.Header.Set("Range", "bytes=10-19")
	req.RemoteAddr = phone + ":5555"
	w = httptest.NewRecorder()
	e.open.ServeHTTP(w, req)
	if w.Code != http.StatusPartialContent || !bytes.Equal(w.Body.Bytes(), want[10:20]) {
		t.Fatalf("Range: %d %d", w.Code, w.Body.Len())
	}
	if w = e.get(t, http.MethodGet, testBase+"/i/"+bi.Key+"/app.apk", phone); w.Code != 404 {
		t.Fatalf("apk of an iOS build: %d", w.Code)
	}
}

func TestUploadStreams(t *testing.T) {
	e := newEnv(t, 0)
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		mp, _ := mw.CreateFormField("meta")
		_ = json.NewEncoder(mp).Encode(builds.Meta{BundleID: "com.example.app"})
		fp, _ := mw.CreateFormFile("file", "app.apk")
		zw := zip.NewWriter(fp)
		f, _ := zw.CreateHeader(&zip.FileHeader{Name: "AndroidManifest.xml", Method: zip.Store})
		_, _ = f.Write([]byte("x"))
		big, _ := zw.CreateHeader(&zip.FileHeader{Name: "res/blob", Method: zip.Store})
		chunk := bytes.Repeat([]byte{7}, 1<<20)
		for i := 0; i < 40; i++ {
			_, _ = big.Write(chunk)
		}
		_ = zw.Close()
		_ = mw.Close()
		_ = pw.Close()
	}()
	req := httptest.NewRequest(http.MethodPost, "/api/builds?project=big&platform=android", pr)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	w := e.do(t, req)
	if w.Code != 201 {
		t.Fatalf("40 MB upload: %d %s", w.Code, w.Body)
	}
	var bi BuildInfo
	_ = json.Unmarshal(w.Body.Bytes(), &bi)
	if bi.Size < 40<<20 {
		t.Fatalf("stored %d bytes", bi.Size)
	}
}

func TestUploadRefusals(t *testing.T) {
	e := newEnv(t, 0)
	good := ipa(t)
	cases := []struct {
		name   string
		req    *http.Request
		status int
	}{
		{"bad project", uploadReq(t, "?project=Example!&platform=ios", good, iosMeta, ""), 400},
		{"bad platform", uploadReq(t, "?project=example&platform=windows", good, iosMeta, ""), 400},
		{"no project", uploadReq(t, "?platform=ios", good, iosMeta, ""), 400},
		{"bad project part", uploadReq(t, "?platform=ios", good, iosMeta, "", part{"project", "Example!"}), 400},
		{"query and part disagree", uploadReq(t, "?project=example&platform=ios", good, iosMeta, "", part{"project", "other"}), 400},
		{"unknown part", uploadReq(t, "?project=example&platform=ios", good, iosMeta, "", part{"token", "x"}), 400},
		{"meta not JSON", uploadReq(t, "?project=example&platform=ios", good, json.RawMessage(`"x"`), ""), 400},
		{"unknown meta field", uploadReq(t, "?project=example&platform=ios", good, map[string]string{"bundleId": "com.example.app", "team": "x"}, ""), 400},
		{"no file", uploadReq(t, "?project=example&platform=ios", nil, iosMeta, ""), 422},
		{"no Payload", uploadReq(t, "?project=example&platform=ios", zipNamed(t, "Example.app/Info.plist"), iosMeta, ""), 422},
		{"AppleDouble", uploadReq(t, "?project=example&platform=ios", zipNamed(t, "Payload/E.app/Info.plist", "Payload/E.app/._Info.plist"), iosMeta, ""), 422},
		{"no bundle id", uploadReq(t, "?project=example&platform=ios", good, builds.Meta{}, ""), 422},
		{"bad team", uploadReq(t, "?project=example&platform=ios", good, builds.Meta{BundleID: "com.example.app", Signing: &builds.Signing{Team: "x"}}, ""), 422},
		{"not a zip", uploadReq(t, "?project=example&platform=android", []byte("plain text, no zip here"), builds.Meta{}, ""), 422},
		{"no manifest", uploadReq(t, "?project=example&platform=android", zipNamed(t, "classes.dex"), builds.Meta{}, ""), 422},
		{"log over the cap", uploadReq(t, "?project=example&platform=ios", good, iosMeta, strings.Repeat("x", int(builds.MaxLogBytes)+1)), 422},
	}
	notMultipart := httptest.NewRequest(http.MethodPost, "/api/builds?project=example&platform=ios", strings.NewReader("{}"))
	notMultipart.Header.Set("Content-Type", "application/json")
	cases = append(cases, struct {
		name   string
		req    *http.Request
		status int
	}{"not multipart", notMultipart, 400})
	for _, c := range cases {
		w := e.do(t, c.req)
		if w.Code != c.status {
			t.Errorf("%s: %d %s, want %d", c.name, w.Code, w.Body, c.status)
			continue
		}
		errorOf(t, w)
	}
	if got := e.store.List("", ""); len(got) != 0 {
		t.Fatalf("a refused upload was stored: %+v", got)
	}
	if ents, _ := os.ReadDir(e.store.Dir()); len(ents) != 0 {
		t.Fatalf("a refused upload left files: %v", ents)
	}
}

func TestUploadOverTheCap(t *testing.T) {
	e := newEnv(t, 64)
	big := zipNamed(t, "AndroidManifest.xml", strings.Repeat("a", 300))
	padded := append(big, bytes.Repeat([]byte{0}, int(uploadSlack))...)

	// A body that says how long it is, refused before it is read.
	w := e.do(t, uploadReq(t, "?project=example&platform=android", padded, nil, ""))
	if w.Code != http.StatusRequestEntityTooLarge || !strings.Contains(errorOf(t, w), "--max-upload") {
		t.Fatalf("over the limit: %d %s", w.Code, w.Body)
	}
	// A streamed body with no length, refused once it passes the limit.
	body, ct := uploadBody(t, padded, nil, "")
	req := httptest.NewRequest(http.MethodPost, "/api/builds?project=example&platform=android", io.MultiReader(body))
	req.ContentLength = -1
	req.Header.Set("Content-Type", ct)
	if w = e.do(t, req); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("streamed over the limit: %d %s", w.Code, w.Body)
	}
	// An app over the limit inside a body under it.
	w = e.do(t, uploadReq(t, "?project=example&platform=android", big, nil, ""))
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("app over the limit: %d %s", w.Code, w.Body)
	}
	if got := e.store.List("", ""); len(got) != 0 {
		t.Fatalf("an oversized upload was stored")
	}
}

func TestOpenHeadersAndMethods(t *testing.T) {
	e := newEnv(t, 0)
	bi := e.uploadIOS(t)
	for _, link := range []string{bi.Links.Page, bi.Links.Manifest, bi.Links.File, testBase + "/", testBase + "/i/nope/"} {
		w := e.get(t, http.MethodGet, link, "192.0.2.20")
		for k, v := range map[string]string{
			"Cache-Control":           "no-store",
			"Referrer-Policy":         "no-referrer",
			"X-Robots-Tag":            "noindex",
			"X-Content-Type-Options":  "nosniff",
			"Content-Security-Policy": "default-src 'none'; style-src 'unsafe-inline'; img-src 'self'",
		} {
			if got := w.Header().Get(k); got != v {
				t.Errorf("%s: %s = %q, want %q", link, k, got, v)
			}
		}
	}
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodOptions} {
		for _, link := range []string{bi.Links.Page, bi.Links.File, testBase + "/api/builds"} {
			req := httptest.NewRequest(m, strings.TrimPrefix(link, testBase), strings.NewReader("x"))
			req.RemoteAddr = "192.0.2.21:5555"
			req.Header.Set(RequestHeader, "1")
			w := httptest.NewRecorder()
			e.open.ServeHTTP(w, req)
			if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "GET, HEAD" {
				t.Errorf("%s %s: %d Allow=%q, want 405", m, link, w.Code, w.Header().Get("Allow"))
			}
		}
	}
	if _, ok := e.store.Get(bi.ID); !ok {
		t.Fatal("a refused method removed the build")
	}
}

func TestOpenServesNothingElse(t *testing.T) {
	e := newEnv(t, 0)
	bi := e.uploadIOS(t)
	for i, p := range []string{
		"/", "/index.html", "/app.js", "/style.css", "/api/builds", "/api/builds/" + bi.ID,
		"/api/builds/projects", "/api/status", "/i", "/favicon.ico", "/api/ext/slipway/",
	} {
		w := e.get(t, http.MethodGet, testBase+p, fmt.Sprintf("192.0.2.%d", 30+i))
		if w.Code != 404 || w.Header().Get("Location") != "" || strings.Contains(w.Body.String(), `"id"`) || strings.Contains(w.Body.String(), "app.js") {
			t.Errorf("%s: %d loc=%q\n%s", p, w.Code, w.Header().Get("Location"), w.Body)
		}
		if ct := w.Header().Get("Content-Type"); ct != "text/html; charset=utf-8" {
			t.Errorf("%s: Content-Type %q", p, ct)
		}
	}
}

// Paths that try to climb out of /i/, or hide a path in an escape. None
// reaches a lookup or another route, and none redirects. Each case comes
// from its own address: these are not misses, and a shared address would
// not show that.
func TestOpenTraversal(t *testing.T) {
	e := newEnv(t, 0)
	bi := e.uploadIOS(t)
	i := 0
	for _, p := range []string{
		"/i/" + bi.Key + "/../../api/builds",
		"/i/" + bi.Key + "/..%2f..%2fapi%2fbuilds",
		"/i/%2e%2e/api/builds",
		"/i//api/builds",
		"/i/" + bi.Key + "//app.ipa",
		"/i/" + bi.Key + "/./app.ipa",
		"/i/" + bi.Key + "/api/builds",
		"/i/" + bi.Key + "/app.ipa/x",
		"/i/" + bi.Key + "/%61pp.ipa",
		"/i/" + bi.Key + "/../" + bi.Key + "/app.ipa",
	} {
		i++
		req := httptest.NewRequest(http.MethodGet, p, nil)
		req.RemoteAddr = fmt.Sprintf("192.0.2.%d:5555", 100+i)
		w := httptest.NewRecorder()
		e.open.ServeHTTP(w, req)
		if w.Code != 404 || w.Header().Get("Location") != "" {
			t.Errorf("%s: %d loc=%q, want 404", p, w.Code, w.Header().Get("Location"))
		}
		if strings.Contains(w.Body.String(), `"id"`) || w.Body.Len() > 0 && bytes.HasPrefix(w.Body.Bytes(), []byte("PK")) {
			t.Errorf("%s leaked a build:\n%s", p, w.Body)
		}
	}
}

func TestOpenUnknownKeys(t *testing.T) {
	e := newEnv(t, 0)
	bi := e.uploadIOS(t)
	const scanner = "192.0.2.9"

	// An unknown key, a malformed key and a key with no slash after it are
	// all 404s with no page and no redirect, and all count as misses.
	for _, p := range []string{"/i/aaaaaaaaaaaaaaaaaaaaaaaaaa/", "/i/nope/", "/i/" + bi.Key} {
		w := e.get(t, http.MethodGet, testBase+p, scanner)
		if w.Code != 404 || w.Header().Get("Location") != "" || strings.Contains(w.Body.String(), "app.js") {
			t.Fatalf("%s: %d loc=%q\n%s", p, w.Code, w.Header().Get("Location"), w.Body)
		}
	}
	// Fifth miss in the minute (three above, two here), then 429 even for
	// a good key.
	for i := 0; i < 2; i++ {
		e.get(t, http.MethodGet, testBase+"/i/bbbbbbbbbbbbbbbbbbbbbbbbbb/", scanner)
	}
	if w := e.get(t, http.MethodGet, bi.Links.Page, scanner); w.Code != http.StatusTooManyRequests {
		t.Fatalf("after 5 misses: %d, want 429", w.Code)
	}
	// Another address is not held back.
	if w := e.get(t, http.MethodGet, bi.Links.Page, "192.0.2.8"); w.Code != 200 {
		t.Fatalf("another address: %d", w.Code)
	}
	// The window passes.
	e.s.openMisses.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	if w := e.get(t, http.MethodGet, bi.Links.Page, scanner); w.Code != 200 {
		t.Fatalf("after the window: %d", w.Code)
	}
}

func TestRekeyAndDelete(t *testing.T) {
	e := newEnv(t, 0)
	bi := e.uploadIOS(t)
	const phone = "192.0.2.40"
	w := e.do(t, httptest.NewRequest(http.MethodPost, "/api/builds/"+bi.ID+"/rekey", nil))
	var nb BuildInfo
	_ = json.Unmarshal(w.Body.Bytes(), &nb)
	if w.Code != 200 || nb.Key == bi.Key || !strings.HasPrefix(nb.Links.Page, testBase+"/i/"+nb.Key) {
		t.Fatalf("rekey: %d %s", w.Code, w.Body)
	}
	if w = e.get(t, http.MethodGet, bi.Links.Page, phone); w.Code != 404 {
		t.Fatalf("old link after rekey: %d", w.Code)
	}
	if w = e.get(t, http.MethodGet, nb.Links.Page, phone); w.Code != 200 {
		t.Fatalf("new link: %d", w.Code)
	}
	if w = e.do(t, httptest.NewRequest(http.MethodGet, "/api/builds/"+bi.ID+"/rekey", nil)); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET rekey: %d", w.Code)
	}
	if w = e.do(t, httptest.NewRequest(http.MethodDelete, "/api/builds/"+bi.ID, nil)); w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"ok":true}` {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	if w = e.get(t, http.MethodGet, nb.Links.Page, phone); w.Code != 404 {
		t.Fatalf("deleted build's link: %d", w.Code)
	}
	if w = e.do(t, httptest.NewRequest(http.MethodDelete, "/api/builds/"+bi.ID, nil)); w.Code != 404 {
		t.Fatalf("delete again: %d", w.Code)
	}
}

func TestPin(t *testing.T) {
	e := newEnv(t, 0)
	bi := e.uploadIOS(t)
	for method, want := range map[string]bool{http.MethodPost: true, http.MethodDelete: false} {
		w := e.do(t, httptest.NewRequest(method, "/api/builds/"+bi.ID+"/pin", nil))
		var got BuildInfo
		_ = json.Unmarshal(w.Body.Bytes(), &got)
		if w.Code != 200 || got.Pinned != want || got.Links.Page == "" {
			t.Fatalf("%s pin: %d %s", method, w.Code, w.Body)
		}
	}
}

func TestProjects(t *testing.T) {
	e := newEnv(t, 0)
	w := e.do(t, httptest.NewRequest(http.MethodGet, "/api/builds/projects", nil))
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"projects":[],"publicBase":"`+testBase+`","publicStatus":{"ready":true,"reason":""}}` {
		t.Fatalf("no projects: %d %s", w.Code, w.Body)
	}

	first := e.uploadIOS(t)
	second := e.uploadIOS(t)
	w, apk := e.upload(t, "example", "android", zipNamed(t, "AndroidManifest.xml"), builds.Meta{
		BundleID: "com.example.app", Version: "1.4", Signing: &builds.Signing{Kind: "debug"},
	})
	if w.Code != 201 {
		t.Fatalf("apk upload: %d %s", w.Code, w.Body)
	}
	if w, _ = e.upload(t, "tools", "android", zipNamed(t, "AndroidManifest.xml"), builds.Meta{}); w.Code != 201 {
		t.Fatalf("second project: %d %s", w.Code, w.Body)
	}

	w = e.do(t, httptest.NewRequest(http.MethodGet, "/api/builds/projects", nil))
	var pr BuildProjectsResponse
	_ = json.Unmarshal(w.Body.Bytes(), &pr)
	if w.Code != 200 || len(pr.Projects) != 2 || pr.PublicBase != testBase {
		t.Fatalf("projects: %d %s", w.Code, w.Body)
	}
	byName := map[string]BuildProject{}
	for _, p := range pr.Projects {
		byName[p.Name] = p
	}
	p := byName["example"]
	// The newest build is the APK, which names no app, so the label comes
	// from the newest build that does.
	if p.Label != iosMeta.Name || strings.Join(p.Platforms, ",") != "ios,android" ||
		p.Latest.IOS == nil || p.Latest.IOS.ID != second.ID || p.Latest.Android == nil || p.Latest.Android.ID != apk.ID ||
		!strings.HasPrefix(p.Link, testBase+"/i/") || p.Latest.IOS.Links.Page != second.Links.Page {
		t.Fatalf("project: %+v", p)
	}
	if tools := byName["tools"]; tools.Label != "" || strings.Join(tools.Platforms, ",") != "android" || tools.Latest.IOS != nil || tools.Link == "" {
		t.Fatalf("tools: %+v", tools)
	}

	const phone = "192.0.2.50"
	w = e.get(t, http.MethodGet, p.Link, phone)
	body := w.Body.String()
	if w.Code != 200 || !strings.Contains(body, second.Key) || !strings.Contains(body, first.Key) || !strings.Contains(body, apk.Key+"/app.apk") ||
		!strings.Contains(body, "<title>Example &amp; &lt;Co&gt;</title>") {
		t.Fatalf("project page: %d\n%s", w.Code, body)
	}
	// A project key is not a build key: no manifest or file under it.
	for _, f := range []string{"manifest.plist", "app.ipa", "app.apk"} {
		if w = e.get(t, http.MethodGet, p.Link+f, phone); w.Code != 404 {
			t.Fatalf("%s under a project key: %d", f, w.Code)
		}
	}
	// The APK serves as one, under a name a phone saves as .apk.
	w = e.get(t, http.MethodGet, apk.Links.File, phone)
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/vnd.android.package-archive" ||
		!strings.Contains(w.Header().Get("Content-Disposition"), `filename="example-1.4.apk"`) {
		t.Fatalf("apk: %d %v", w.Code, w.Header())
	}
	if apk.Links.Install != apk.Links.File || apk.Links.Manifest != "" {
		t.Fatalf("apk links: %+v", apk.Links)
	}

	w = e.do(t, httptest.NewRequest(http.MethodGet, "/api/builds/projects/example/qr.png", nil))
	if w.Code != 200 || w.Header().Get("Content-Type") != "image/png" || !bytes.HasPrefix(w.Body.Bytes(), []byte("\x89PNG")) {
		t.Fatalf("project qr: %d %s", w.Code, w.Body)
	}
	for _, path := range []string{"/api/builds/projects/nobody/qr.png", "/api/builds/projects/Bad!/qr.png", "/api/builds/projects/example", "/api/builds/projects/example/nope"} {
		if w = e.do(t, httptest.NewRequest(http.MethodGet, path, nil)); w.Code != 404 {
			t.Errorf("%s: %d, want 404", path, w.Code)
		}
	}

	// A rekey mints no link for a name with no builds.
	if w = e.do(t, httptest.NewRequest(http.MethodPost, "/api/builds/projects/nobody/rekey", nil)); w.Code != 404 {
		t.Errorf("rekey a project with no builds: %d %s, want 404", w.Code, w.Body)
	}

	w = e.do(t, httptest.NewRequest(http.MethodPost, "/api/builds/projects/example/rekey", nil))
	var rk ProjectRekeyResponse
	_ = json.Unmarshal(w.Body.Bytes(), &rk)
	if w.Code != 200 || rk.Project != "example" || rk.Link == p.Link || !strings.HasPrefix(rk.Link, testBase+"/i/") {
		t.Fatalf("project rekey: %d %s", w.Code, w.Body)
	}
	if w = e.get(t, http.MethodGet, p.Link, phone); w.Code != 404 {
		t.Fatalf("old project link: %d", w.Code)
	}
	if w = e.get(t, http.MethodGet, rk.Link, phone); w.Code != 200 {
		t.Fatalf("new project link: %d", w.Code)
	}
}

func TestStatusRoutes(t *testing.T) {
	e := newEnv(t, 0)
	put := func(source, body string) *httptest.ResponseRecorder {
		return e.do(t, httptest.NewRequest(http.MethodPut, "/api/status/"+source, strings.NewReader(body)))
	}
	w := e.do(t, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"sources":[]}` {
		t.Fatalf("empty status: %d %s", w.Code, w.Body)
	}
	if w := put("ci", `{"version":1,"source":"ci","items":[{"id":"pr-97","kind":"pr","state":"running","title":"fix","url":"https://example.com/97"}]}`); w.Code != 200 {
		t.Fatalf("put: %d %s", w.Code, w.Body)
	}
	for source, body := range map[string]string{
		"default": `{"version":1,"items":[]}`,
		"Bad!":    `{"version":1,"items":[]}`,
		"other":   `{"version":1,"items":[{"id":"x","title":"x","url":"javascript:alert(1)"}]}`,
		"third":   `{"version":2,"items":[]}`,
	} {
		if w := put(source, body); w.Code != 400 {
			t.Errorf("put %s: %d %s, want 400", source, w.Code, w.Body)
		}
	}
	if err := os.WriteFile(filepath.Join(e.statusDir, "broken.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	w = e.do(t, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	var sr StatusResponse
	_ = json.Unmarshal(w.Body.Bytes(), &sr)
	if w.Code != 200 || len(sr.Sources) != 1 || sr.Sources[0].Source != "ci" || len(sr.Errors) != 1 || sr.Errors[0].Source != "broken" {
		t.Fatalf("status: %d %s", w.Code, w.Body)
	}
	// The broken source is logged once, not on every poll.
	e.do(t, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	if n := strings.Count(e.logs.String(), "source broken left out"); n != 1 {
		t.Fatalf("broken source logged %d times:\n%s", n, e.logs)
	}
	if w := e.do(t, httptest.NewRequest(http.MethodDelete, "/api/status/ci", nil)); w.Code != 200 {
		t.Fatalf("delete: %d", w.Code)
	}
	if w := e.do(t, httptest.NewRequest(http.MethodPost, "/api/status/ci", nil)); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status: %d", w.Code)
	}
}

// No log line holds a key: a log is read by more people than the links
// are sent to.
func TestLogNeverHoldsKeys(t *testing.T) {
	e := newEnv(t, 0)
	bi := e.uploadIOS(t)
	w := e.do(t, httptest.NewRequest(http.MethodGet, "/api/builds/projects", nil))
	var pr BuildProjectsResponse
	_ = json.Unmarshal(w.Body.Bytes(), &pr)
	projectKey := strings.TrimSuffix(strings.TrimPrefix(pr.Projects[0].Link, testBase+"/i/"), "/")
	for _, link := range []string{
		bi.Links.Page, bi.Links.Manifest, bi.Links.File, bi.Links.Page + "nope", pr.Projects[0].Link,
		// A mangled link with a second key after the first.
		bi.Links.Page + "i/" + projectKey + "/", pr.Projects[0].Link + bi.Key,
	} {
		e.get(t, http.MethodGet, link, "192.0.2.60")
	}
	e.get(t, http.MethodHead, bi.Links.File, "192.0.2.60")
	e.do(t, httptest.NewRequest(http.MethodPost, "/api/builds/"+bi.ID+"/rekey", nil))
	e.do(t, httptest.NewRequest(http.MethodPost, "/api/builds/projects/example/rekey", nil))
	logs := e.logs.String()
	if !strings.Contains(logs, "open: GET "+builds.Redact(bi.Key)) || !strings.Contains(logs, bi.ID) {
		t.Fatalf("the log does not name the opens:\n%s", logs)
	}
	for _, k := range []string{bi.Key, projectKey} {
		if strings.Contains(logs, k) {
			t.Fatalf("the log holds a key:\n%s", logs)
		}
	}
}

func TestNewChecksConfig(t *testing.T) {
	dir := t.TempDir()
	st, _ := builds.NewStore(filepath.Join(dir, "builds"))
	keys, _ := builds.NewProjectKeys(filepath.Join(dir, "keys.json"))
	if _, err := New(Config{Store: st, Keys: keys, PublicBase: "http://mac.example.ts.net:18471"}); err == nil {
		t.Fatal("plain-http public base accepted")
	}
	if _, err := New(Config{PublicBase: testBase}); err == nil {
		t.Fatal("no store accepted")
	}
	s, err := New(Config{Store: st, Keys: keys, PublicBase: testBase})
	if err != nil || s.keep != builds.DefaultKeep || s.maxUpload != builds.DefaultMaxUploadBytes {
		t.Fatalf("defaults: %v %+v", err, s)
	}
}

func TestChangingPublicBase(t *testing.T) {
	e := newEnv(t, 0)
	for range 2 {
		e.s.SetPublic("", "not ready")
	}
	b := e.uploadIOS(t)
	if b.Links.Page != "" || strings.Count(e.logs.String(), "not ready") != 1 {
		t.Fatal(b.Links, e.logs.String())
	}
	e.s.SetPublic(testBase, "")
	w := e.do(t, httptest.NewRequest("GET", "/api/builds/projects", nil))
	var res BuildProjectsResponse
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || len(res.Projects) != 1 || !res.PublicStatus.Ready || res.Projects[0].Latest.IOS.Links.Page != testBase+"/i/"+b.Key+"/" {
		t.Fatalf("%s %v", w.Body, err)
	}
}
