package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmcreations/slipway/internal/board"
	"github.com/bmcreations/slipway/internal/server"
)

func TestParseServeBoardFlags(t *testing.T) {
	o, err := parseServeFlags(required(), io.Discard)
	if err != nil || o.boardURL != "" || o.vercel != "vercel" || o.boardRefresh != board.DefaultRefresh {
		t.Fatalf("defaults: %+v %v", o, err)
	}
	o, err = parseServeFlags(required("--board-url", "https://board.example.com/b/x", "--vercel", "/opt/bin/vercel", "--board-refresh", "2m"), io.Discard)
	if err != nil || o.boardURL != "https://board.example.com/b/x" || o.vercel != "/opt/bin/vercel" || o.boardRefresh != 2*time.Minute {
		t.Fatalf("overrides: %+v %v", o, err)
	}
	for name, args := range map[string][]string{
		"http board":        required("--board-url", "http://board.example.com/b/x"),
		"no host":           required("--board-url", "https:///b/x"),
		"flag-like":         required("--board-url", "-x"),
		"refresh too short": required("--board-url", "https://board.example.com/b/x", "--board-refresh", "1s"),
	} {
		if _, err := parseServeFlags(args, io.Discard); !errors.As(err, new(usageError)) {
			t.Errorf("%s: %v, want a usage error", name, err)
		}
	}
}

func TestOpenBoard(t *testing.T) {
	dir := t.TempDir()
	cache, key, err := openBoard(serveOptions{data: dir}, func(string, ...any) {})
	if cache != nil || key != nil || err != nil {
		t.Fatalf("no --board-url: %v %v %v, want the view off", cache, key, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "board.key")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("board view off made a key: %v", err)
	}

	o := serveOptions{data: dir, boardURL: "https://board.example.com/b/x", vercel: filepath.Join(dir, "no-such-vercel"), boardRefresh: time.Minute}
	if _, _, err := openBoard(o, func(string, ...any) {}); err == nil || !strings.Contains(err.Error(), "--vercel") {
		t.Fatalf("missing CLI: %v, want an error naming --vercel", err)
	}

	bin := filepath.Join(dir, "vercel")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	o.vercel = bin
	cache, key, err = openBoard(o, func(string, ...any) {})
	if err != nil || cache == nil || key == nil || cache.Interval() != time.Minute {
		t.Fatalf("with a CLI that fails: %v %v %v; serve should still start", cache, key, err)
	}
	if _, err := key.Key(); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(dir, "board.key"))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("board.key: %v %v, want 0600", st, err)
	}
}

// fakeBoardAPI answers /api/board/link and /api/board/rekey as slipway
// serve does, and records what it was asked.
type fakeBoardAPI struct {
	mu    sync.Mutex
	calls []string
	off   bool
	key   string
}

func (f *fakeBoardAPI) start(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.calls = append(f.calls, r.Method+" "+r.URL.Path+" "+r.Header.Get(server.RequestHeader))
		w.Header().Set("Content-Type", "application/json")
		if f.off {
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"error":"the board view is off: start slipway serve with -board-url <url>"}`)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/board/link":
		case r.Method == http.MethodPost && r.URL.Path == "/api/board/rekey" && r.Header.Get(server.RequestHeader) == "1":
			f.key = "rekeyed"
		default:
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":"unexpected"}`)
			return
		}
		io.WriteString(w, `{"link":"https://mac.example.ts.net:18471/b/`+f.key+`/"}`)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestBoardCommand(t *testing.T) {
	api := &fakeBoardAPI{key: "first"}
	t.Setenv("SLIPWAY_SERVER", api.start(t))
	ctx := context.Background()

	var out, errb bytes.Buffer
	if code := run(ctx, []string{"board", "link"}, &out, &errb); code != 0 || out.String() != "https://mac.example.ts.net:18471/b/first/\n" {
		t.Fatalf("link: %d %q %q", code, out.String(), errb.String())
	}
	out.Reset()
	if code := run(ctx, []string{"board", "link", "-qr"}, &out, &errb); code != 0 || !strings.HasPrefix(out.String(), "https://mac.example.ts.net:18471/b/first/\n") || strings.Count(out.String(), "\n") < 10 {
		t.Fatalf("link -qr: %d %q", code, out.String())
	}
	out.Reset()
	errb.Reset()
	if code := run(ctx, []string{"board", "rekey"}, &out, &errb); code != 0 || out.String() != "https://mac.example.ts.net:18471/b/rekeyed/\n" || !strings.Contains(errb.String(), "old board link") {
		t.Fatalf("rekey: %d %q %q", code, out.String(), errb.String())
	}
	want := []string{"GET /api/board/link ", "GET /api/board/link ", "POST /api/board/rekey 1"}
	if strings.Join(api.calls, "|") != strings.Join(want, "|") {
		t.Fatalf("calls %q, want %q", api.calls, want)
	}

	for name, args := range map[string][]string{
		"no subcommand":  {"board"},
		"unknown":        {"board", "post"},
		"extra argument": {"board", "link", "now"},
		"qr on rekey":    {"board", "rekey", "-qr"},
		"remote http":    {"board", "link", "-server", "http://192.0.2.1:18470"},
	} {
		errb.Reset()
		if code := run(ctx, args, &out, &errb); code != 2 {
			t.Errorf("%s: exit %d %q, want 2", name, code, errb.String())
		}
	}

	api.off = true
	errb.Reset()
	if code := run(ctx, []string{"board", "link"}, &out, &errb); code != 1 || !strings.Contains(errb.String(), "-board-url") {
		t.Fatalf("view off: %d %q, want the reason", code, errb.String())
	}
}

func TestMCPBoardLink(t *testing.T) {
	api := &fakeBoardAPI{key: "first"}
	cs := connectMCP(t, api.start(t), nil)
	var l server.BoardLinkResponse
	text := callOK(t, cs, "board_link", nil, &l)
	if text != "https://mac.example.ts.net:18471/b/first/" || l.Link != text {
		t.Fatalf("board_link: %q %+v, want the link as the text", text, l)
	}
	api.off = true
	if msg := callErr(t, cs, "board_link", nil); !strings.Contains(msg, "-board-url") {
		t.Fatalf("view off: %q, want the reason", msg)
	}
	for _, c := range api.calls {
		if !strings.HasPrefix(c, "GET ") {
			t.Fatalf("board_link sent %q; it only reads", c)
		}
	}
}
