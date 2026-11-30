package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmcreations/slipway/internal/builds"
	"github.com/bmcreations/slipway/internal/server"
)

func required(extra ...string) []string {
	return append([]string{"--public-url", "https://mac.example.ts.net:18471/", "--cert", "c.pem", "--key", "k.pem"}, extra...)
}

func TestParseServeFlags(t *testing.T) {
	o, err := parseServeFlags(required(), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if o.addr != "127.0.0.1:18470" || o.publicURL != "https://mac.example.ts.net:18471" || o.keep != builds.DefaultKeep ||
		o.maxUpload != builds.DefaultMaxUploadBytes || o.loupe != "https://localhost:18456" || o.loupeTokenExplicit ||
		!strings.HasSuffix(o.loupeTokenFile, filepath.Join("loupe", "token")) || !strings.HasSuffix(o.data, "slipway") {
		t.Fatalf("defaults: %+v", o)
	}
	o, err = parseServeFlags(required("--loupe", "", "--loupe-token-file", "/x/token", "--addr", "localhost:9000"), io.Discard)
	if err != nil || o.loupe != "" || !o.loupeTokenExplicit || o.addr != "localhost:9000" {
		t.Fatalf("overrides: %+v %v", o, err)
	}
	for _, addr := range []string{"[::1]:18470", "127.0.0.2:18470"} {
		if _, err := parseServeFlags(required("--addr", addr), io.Discard); err != nil {
			t.Errorf("--addr %s: %v", addr, err)
		}
	}

	for name, args := range map[string][]string{
		"no public url":        {"--cert", "c", "--key", "k"},
		"http public url":      {"--public-url", "http://mac.example.ts.net:18471", "--cert", "c", "--key", "k"},
		"public url with path": {"--public-url", "https://mac.example.ts.net:18471/x", "--cert", "c", "--key", "k"},
		"no cert":              {"--public-url", "https://mac.example.ts.net:18471", "--key", "k"},
		"no key":               {"--public-url", "https://mac.example.ts.net:18471", "--cert", "c"},
		"every interface":      required("--addr", ":18470"),
		"all zeros":            required("--addr", "0.0.0.0:18470"),
		"tailnet address":      required("--addr", "192.0.2.1:18470"),
		"hostname":             required("--addr", "mac.example.ts.net:18470"),
		"no port":              required("--addr", "127.0.0.1"),
		"keep 0":               required("--keep", "0"),
		"max upload 0":         required("--max-upload", "0"),
		"bad loupe":            required("--loupe", "localhost:18456"),
		"extra argument":       required("now"),
		"unknown flag":         required("--team", "x"),
	} {
		_, err := parseServeFlags(args, io.Discard)
		if !errors.As(err, new(usageError)) {
			t.Errorf("%s: %v, want a usage error", name, err)
		}
	}
}

func TestPublicListenAddr(t *testing.T) {
	var looked []string
	lookupHost = func(_ context.Context, host string) ([]string, error) {
		looked = append(looked, host)
		switch host {
		case "mac.example.ts.net":
			return []string{"fd7a::1", "192.0.2.5"}, nil
		case "v6.example.ts.net":
			return []string{"fd7a::2"}, nil
		}
		return nil, errors.New("no such host")
	}
	t.Cleanup(func() {
		lookupHost = func(ctx context.Context, host string) ([]string, error) {
			return net.DefaultResolver.LookupHost(ctx, host)
		}
	})
	for _, c := range []struct{ publicURL, publicAddr, want string }{
		{"https://mac.example.ts.net:18471", "", "192.0.2.5:18471"},
		{"https://v6.example.ts.net:18471", "", "[fd7a::2]:18471"},
		{"https://mac.example.ts.net", "", "192.0.2.5:443"},
		{"https://192.0.2.6:18471", "", "192.0.2.6:18471"},
		{"https://mac.example.ts.net:18471", "127.0.0.1:0", "127.0.0.1:0"},
	} {
		got, err := publicListenAddr(context.Background(), serveOptions{publicURL: c.publicURL, publicAddr: c.publicAddr})
		if err != nil || got != c.want {
			t.Errorf("%s %q: %q %v, want %q", c.publicURL, c.publicAddr, got, err, c.want)
		}
	}
	if strings.Join(looked, ",") != "mac.example.ts.net,v6.example.ts.net,mac.example.ts.net" {
		t.Errorf("looked up %v: an IP or --public-addr should not be", looked)
	}
	_, err := publicListenAddr(context.Background(), serveOptions{publicURL: "https://gone.example.ts.net:18471"})
	if err == nil || !strings.Contains(err.Error(), "--public-addr") {
		t.Fatalf("failed lookup: %v, want an error naming --public-addr", err)
	}
}

func TestCommands(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"version"}, &out, &errb); code != 0 || !strings.HasPrefix(out.String(), "slipway dev") {
		t.Fatalf("version: %d %q", code, out.String())
	}
	out.Reset()
	if code := run(context.Background(), []string{"help"}, &out, &errb); code != 0 {
		t.Fatalf("help: %d", code)
	}
	for _, name := range []string{"serve", "build", "mcp", "version", "help"} {
		if !strings.Contains(out.String(), "  "+name+" ") {
			t.Errorf("help does not list %s:\n%s", name, out.String())
		}
	}
	errb.Reset()
	if code := run(context.Background(), []string{"build", "windows"}, &out, &errb); code != 2 || !strings.Contains(errb.String(), `platform "windows"`) {
		t.Fatalf("build with a bad platform: %d %q", code, errb.String())
	}
	errb.Reset()
	if code := run(context.Background(), []string{"deploy"}, &out, &errb); code != 2 || !strings.Contains(errb.String(), `unknown command "deploy"`) {
		t.Fatalf("unknown: %d %q", code, errb.String())
	}
	if code := run(context.Background(), nil, &out, &errb); code != 2 {
		t.Fatalf("no command: %d", code)
	}
	errb.Reset()
	if code := run(context.Background(), []string{"serve", "--addr", "0.0.0.0:18470"}, &out, &errb); code != 2 {
		t.Fatalf("serve with a bad flag: %d %q", code, errb.String())
	}
}

// writeCert writes a self-signed pair for 127.0.0.1 and the example
// tailnet name.
func writeCert(t *testing.T, dir string) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "mac.example.ts.net"},
		DNSNames:     []string{"mac.example.ts.net"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kder, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPath, keyPath := filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kder}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

type loupeCall struct{ method, query, auth, url string }

// Runs serve as the CLI would, against a fake loupe, on ports the OS picks:
// it registers, the API takes an upload, the TLS listener serves its
// install link, and a stop unregisters.
func TestServeEndToEnd(t *testing.T) {
	t.Setenv("LOUPE_TOKEN", "")
	dir := t.TempDir()
	certPath, keyPath := writeCert(t, dir)
	tokenPath := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenPath, []byte("test-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var calls []loupeCall
	loupe := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c := loupeCall{method: r.Method, query: r.URL.RawQuery, auth: r.Header.Get("Authorization")}
		if r.Method == http.MethodPost {
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			c.url = body["url"]
		}
		mu.Lock()
		calls = append(calls, c)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer loupe.Close()

	o := serveOptions{
		addr: "127.0.0.1:0", publicURL: "https://mac.example.ts.net:18471", publicAddr: "127.0.0.1:0",
		cert: certPath, key: keyPath, data: filepath.Join(dir, "data"), worktrees: filepath.Join(dir, "wt"), keep: 3, maxUpload: 1 << 20,
		loupe: loupe.URL, loupeTokenFile: tokenPath, loupeTokenExplicit: true,
	}
	pr, pw := io.Pipe()
	lines := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(pr)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	served := make(chan error, 1)
	go func() {
		served <- serve(ctx, o, pw, func(string, ...any) {})
		_ = pw.Close()
	}()

	apiRe := regexp.MustCompile(`API and Builds page on (http://127\.0\.0\.1:\d+)$`)
	pubRe := regexp.MustCompile(`install links on https://mac\.example\.ts\.net:18471 \(listening on (127\.0\.0\.1:\d+)\)$`)
	var apiURL, pubAddr string
	for apiURL == "" || pubAddr == "" {
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatalf("serve stopped: %v", <-served)
			}
			if m := apiRe.FindStringSubmatch(l); m != nil {
				apiURL = m[1]
			}
			if m := pubRe.FindStringSubmatch(l); m != nil {
				pubAddr = m[1]
			}
		case <-time.After(10 * time.Second):
			t.Fatal("serve printed no addresses")
		}
	}

	// Upload through the API listener, as the page would.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	mp, _ := mw.CreateFormField("meta")
	_ = json.NewEncoder(mp).Encode(builds.Meta{BundleID: "com.example.app", Version: "1.0"})
	fp, _ := mw.CreateFormFile("file", "app.apk")
	zw := zip.NewWriter(fp)
	f, _ := zw.Create("AndroidManifest.xml")
	_, _ = f.Write([]byte("x"))
	_ = zw.Close()
	_ = mw.Close()
	req, _ := http.NewRequest(http.MethodPost, apiURL+"/api/builds?project=example&platform=android", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set(server.RequestHeader, "1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var up server.UploadResponse
	_ = json.NewDecoder(resp.Body).Decode(&up)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || !strings.HasPrefix(up.Links.File, "https://mac.example.ts.net:18471/i/") {
		t.Fatalf("upload: %d %+v", resp.StatusCode, up)
	}

	// Fetch the install link over TLS from the public listener.
	tlsClient := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	fileURL := "https://" + pubAddr + strings.TrimPrefix(up.Links.File, "https://mac.example.ts.net:18471")
	resp, err = tlsClient.Get(fileURL)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || int64(len(got)) != up.Size || resp.Header.Get("Content-Type") != "application/vnd.android.package-archive" {
		t.Fatalf("install link: %d %d bytes %s", resp.StatusCode, len(got), resp.Header.Get("Content-Type"))
	}
	// The public listener has no API and no page.
	for _, p := range []string{"/", "/api/builds"} {
		resp, err = tlsClient.Get("https://" + pubAddr + p)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 404 {
			t.Fatalf("public %s: %d", p, resp.StatusCode)
		}
	}
	// The API listener is plain HTTP on loopback; TLS is not spoken there.
	if _, err := tlsClient.Get("https://" + strings.TrimPrefix(apiURL, "http://") + "/api/builds"); err == nil {
		t.Fatal("the API listener answered TLS")
	}

	cancel()
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("serve: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("serve did not stop")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(calls) < 2 {
		t.Fatalf("loupe saw %+v", calls)
	}
	first, last := calls[0], calls[len(calls)-1]
	if first.method != http.MethodPost || first.url != apiURL || first.auth != "Bearer test-token" {
		t.Fatalf("registration: %+v, want url %s", first, apiURL)
	}
	if last.method != http.MethodDelete || last.query != "name=slipway" || last.auth != "Bearer test-token" {
		t.Fatalf("last call %+v, want the unregister", last)
	}
	if ents, err := os.ReadDir(filepath.Join(o.data, "builds")); err != nil || len(ents) != 1 {
		t.Fatalf("builds under --data: %v %v", ents, err)
	}
}
