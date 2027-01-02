package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bmcreations/slipway/internal/builds"
	"github.com/bmcreations/slipway/internal/loupereg"
	"github.com/bmcreations/slipway/internal/server"
)

func takeToken() string {
	token := strings.TrimSpace(os.Getenv("LOUPE_TOKEN"))
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "LOUPE_") {
			os.Unsetenv(name)
		}
	}
	return token
}

func runManaged(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	token := takeToken()
	var o serveOptions
	fs := flag.NewFlagSet("slipway", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&o.addr, "addr", "", "loopback address")
	fs.StringVar(&o.loupe, "loupe", "", "Loupe origin")
	fs.String("src", "", "extension checkout (unused)")
	fs.String("data-dir", "", "extension cache (unused)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return usageError{err}
	}
	if fs.NArg() != 0 {
		return usagef("unexpected argument %q", fs.Arg(0))
	}
	if err := checkLoopback(o.addr); err != nil {
		return usageError{err}
	}
	if err := loupereg.CheckOrigin(o.loupe); err != nil {
		return usageError{err}
	}
	if token == "" {
		return errors.New("missing LOUPE_TOKEN")
	}
	o.data, o.worktrees = managedDirs()
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	return managedServe(ctx, o, token, stdout, log.New(stderr, "", log.LstdFlags).Printf)
}

const retryInterval = 30 * time.Second

func managedServe(ctx context.Context, o serveOptions, token string, stdout io.Writer, logf func(string, ...any)) error {
	ln, err := net.Listen("tcp", o.addr)
	if err != nil {
		return err
	}
	defer ln.Close()
	addr := ln.Addr().(*net.TCPAddr)
	if !addr.IP.IsLoopback() {
		return errors.New("managed API requires loopback")
	}
	apiURL := "http://" + addr.String()
	if apiURL != builds.DefaultServer {
		o.serverURL = apiURL
	}
	// Registration must work even while a standalone copy holds the data.
	var current atomic.Pointer[http.Handler]
	api := server.HTTPServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h := current.Load(); h != nil {
			(*h).ServeHTTP(w, r)
			return
		}
		http.Error(w, "Slipway is starting", http.StatusServiceUnavailable)
	}))
	stopped := make(chan error, 1)
	go func() { stopped <- api.Serve(ln) }()
	defer api.Close()
	fmt.Fprintf(stdout, "slipway: API and Builds page on %s\n", apiURL)
	defer register(ctx, o, apiURL, func() (string, error) { return token, nil }, logf)()

	var lock *os.File
	var last string
	for {
		lock, err = lockData(o.data)
		if err == nil {
			break
		}
		msg := err.Error()
		if msg != last {
			logf("%s", msg)
			last = msg
		}
		var blocked http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "30")
			http.Error(w, msg, http.StatusServiceUnavailable)
		})
		current.Store(&blocked)
		select {
		case <-ctx.Done():
			return nil
		case err := <-stopped:
			return err
		case <-time.After(retryInterval):
		}
	}
	defer lock.Close()

	c, err := readConfig(filepath.Join(o.data, "config.json"))
	if err != nil {
		o.configError = "config.json: " + err.Error()
		// An unreadable keep setting must never prune a migrated collection.
		c = managedConfig{Keep: math.MaxInt, PublicPort: c.PublicPort}
	}
	o.keep, o.projects, o.remoteFetch = c.Keep, c.Projects, c.RemoteFetch
	o.ntfy, o.ntfyTokenFile = c.Ntfy, c.NtfyTokenFile
	app, err := openApp(o, logf)
	if err != nil {
		return err
	}
	app.builder.Server = apiURL
	handler := app.srv.APIHandler(addr.Port)
	current.Store(&handler)
	pubCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if o.configError != "" && c.PublicPort == nil {
			app.srv.SetPublic("", off+o.configError)
			return
		}
		publicPort := defaultPublicPort
		if c.PublicPort != nil {
			publicPort = *c.PublicPort
		}
		u, _ := url.Parse(o.loupe)
		port := u.Port()
		if port == "" {
			port = "443"
			if u.Scheme == "http" {
				port = "80"
			}
		}
		if port == fmt.Sprint(publicPort) {
			app.srv.SetPublic("", "Install links are off: publicPort must differ from Loupe's port.")
			return
		}
		runPublic(pubCtx, app.srv, o.loupe, token, publicPort)
	}()
	select {
	case <-ctx.Done():
	case err = <-stopped:
	}
	cancel()
	<-done
	app.runner.Shutdown()
	end, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	if api.Shutdown(end) != nil {
		api.Close()
	}
	return err
}
