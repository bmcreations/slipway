package cli

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bmcreations/slipway/internal/loupereg"
	"github.com/bmcreations/slipway/internal/server"
)

func TestManagedDispatch(t *testing.T) {
	for _, flag := range []string{"-loupe", "-addr", "-src", "-data-dir"} {
		t.Setenv("LOUPE_TOKEN", "test")
		t.Setenv("LOUPE_EXTRA", "test")
		var out bytes.Buffer
		code := run(t.Context(), []string{flag, "unused", "-addr", "0.0.0.0:9999"}, io.Discard, &out)
		if code != 2 || !strings.Contains(out.String(), "loopback only") || os.Getenv("LOUPE_EXTRA")+os.Getenv("LOUPE_TOKEN") != "" {
			t.Errorf("%s: %d %s", flag, code, out.String())
		}
	}
}

func TestDataLock(t *testing.T) {
	dir := t.TempDir()
	f, err := lockData(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("Another slipway is using this data directory (pid %d)", os.Getpid())
	if err := serve(t.Context(), serveOptions{data: dir}, io.Discard, t.Logf); err == nil || err.Error() != want {
		t.Fatalf("standalone: %v", err)
	}
	f.Close()
	f, err = lockData(dir)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
}

func TestManagedProjects(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SLIPWAY_DATA", dir)
	link := filepath.Join(dir, "current")
	repo := writeRepo(t, "{}")
	if err := os.Symlink(repo, link); err != nil {
		t.Fatal(err)
	}
	repo, _ = filepath.EvalSymlinks(repo)
	for _, args := range [][]string{{"add", link}, {"add", repo}, {"list"}, {"remove", link}} {
		var out bytes.Buffer
		if err := runProjects(t.Context(), args, &out, io.Discard); err != nil {
			t.Fatal(err)
		}
		if args[0] == "list" {
			if out.String() != repo+"\n" {
				t.Fatal(out.String())
			}
		} else if !strings.Contains(out.String(), "loupe ext add slipway") {
			t.Fatal(out.String())
		}
	}
	path := filepath.Join(dir, "config.json")
	c, err := readConfig(path)
	if err != nil || len(c.Projects) != 0 || c.PublicPort != 18471 || c.Keep != 10 || c.RemoteFetch {
		t.Fatalf("%+v %v", c, err)
	}
	if f, err := os.Stat(path); err != nil || f.Mode().Perm() != 0600 {
		t.Fatalf("%v %v", f, err)
	}
	if runProjects(t.Context(), []string{"add", dir}, io.Discard, io.Discard) == nil {
		t.Fatal("accepted missing recipe")
	}
}

func TestPublicFailures(t *testing.T) {
	cert, key := writeCert(t, t.TempDir())
	if name, _, err := publicCert(cert, key); err != nil || name != testTailnetName {
		t.Fatalf("%s: %v", name, err)
	}
	_, other := writeCert(t, t.TempDir())
	for _, tc := range []struct{ cert, key, want string }{
		{"", "", "Install links are off: loupe is running without TLS. Start it with a Tailscale certificate."},
		{"local.crt", key, "Install links are off: loupe was started with a relative certificate path. Use an absolute one."},
		{cert + "-gone", key, cert + "-gone"},
		{cert, other, "does not match"},
	} {
		if _, _, err := publicCert(tc.cert, tc.key); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("want %s, got %v", tc.want, err)
		}
	}
	leaf := &x509.Certificate{DNSNames: []string{"localhost", "fake-ts.net", "*.ts.net"}, NotAfter: time.Now().Add(time.Hour)}
	if _, err := tailnetName(leaf, cert); err == nil || err.Error() != "Install links are off: loupe's certificate isn't for a ts.net name. iOS won't install from it." {
		t.Fatal(err)
	}
	leaf.NotAfter = time.Now().Add(-time.Hour)
	if _, err := tailnetName(leaf, cert); err == nil || err.Error() != off+cert+": certificate expired" {
		t.Fatal(err)
	}
	if err := bindError(18471, syscall.EADDRINUSE); err.Error() != "Install links are off: port 18471 is in use. Set `publicPort` in config.json." {
		t.Fatal(err)
	}
}

func TestLocalTailnet(t *testing.T) {
	for _, ip := range []string{"0.0.0.0", "127.0.0.1", "::1", "192.168.1.1", "100.63.0.1", "100.128.0.1", "fd7a:115c:a1e1::1", "100.64.0.10", "fd7a:115c:a1e0::1"} {
		addr := &net.IPNet{IP: net.ParseIP(ip), Mask: net.CIDRMask(128, 128)}
		got, err := localTailnet([]net.Addr{addr})
		if ip == "100.64.0.10" || ip == "fd7a:115c:a1e0::1" {
			if got != ip || err != nil {
				t.Errorf("%s: %v %s", ip, err, got)
			}
		} else if err == nil || err.Error() != "Install links are off: this Mac has no Tailscale address." {
			t.Errorf("%s: %v", ip, err)
		}
	}
}

func TestManagedAPI(t *testing.T) {
	for _, mode := range []string{"invalid", "locked", "no-tls"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			if mode == "invalid" {
				if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"projects":[`), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "locked" {
				f, err := lockData(dir)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
			}
			registered := make(chan string, 1)
			loupe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer test" {
					t.Error("missing token")
				}
				if r.URL.Path == "/api/config" {
					io.WriteString(w, "{}")
					return
				}
				if r.Method == "POST" {
					var ext loupereg.Extension
					if err := json.NewDecoder(r.Body).Decode(&ext); err != nil || ext.Name != "slipway" || ext.Label != "Builds" || ext.Page != "/" {
						t.Errorf("bad registration: %+v", ext)
					}
					registered <- ext.URL
				}
			}))
			defer loupe.Close()
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() {
				done <- managedServe(ctx, serveOptions{addr: "127.0.0.1:0", loupe: loupe.URL, data: dir, worktrees: filepath.Join(dir, "worktrees")}, "test", io.Discard, t.Logf)
			}()
			defer func() {
				cancel()
				if err := <-done; err != nil {
					t.Error(err)
				}
			}()
			var base string
			select {
			case base = <-registered:
			case <-time.After(3 * time.Second):
				t.Fatal("no registration")
			}
			api := newAPIClient(mustParse(t, base))
			deadline := time.Now().Add(3 * time.Second)
			for {
				var res server.BuildProjectsResponse
				err := api.get(ctx, "/api/builds/projects", &res)
				if mode == "locked" && err != nil && strings.Contains(err.Error(), "Another slipway") {
					break
				}
				if res.PublicStatus.Reason != "" && res.ServerURL == base {
					if mode == "invalid" && !strings.Contains(res.ConfigError, "unexpected EOF") {
						t.Fatal(res.ConfigError)
					}
					if mode == "no-tls" && res.PublicStatus.Reason != noTLS {
						t.Fatal(res.PublicStatus)
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("%+v %v", res, err)
				}
				time.Sleep(10 * time.Millisecond)
			}
			if err := api.send(ctx, "POST", "/api/jobs", nil); err == nil {
				t.Fatal("job accepted")
			}
		})
	}
}

func TestLoupeConfigFields(t *testing.T) {
	loupe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/config" || r.Header.Get("Authorization") != "Bearer test" {
			t.Error("expected authenticated config read")
		}
		io.WriteString(w, `{"fields":[{"name":"bonjour","value":false},{"name":"tlsCert","value":"/tmp/test.crt","fileValue":""},{"name":"tlsKey","value":"/tmp/test.key","source":"flag"}]}`)
	}))
	defer loupe.Close()
	cert, key, err := loupePaths(t.Context(), loupe.Client(), loupe.URL, "test")
	if err != nil || cert != "/tmp/test.crt" || key != "/tmp/test.key" {
		t.Fatalf("cert %q key %q: %v", cert, key, err)
	}
}
