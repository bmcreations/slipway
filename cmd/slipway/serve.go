package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bmcreations/slipway/internal/board"
	"github.com/bmcreations/slipway/internal/builds"
	"github.com/bmcreations/slipway/internal/loupereg"
	"github.com/bmcreations/slipway/internal/server"
)

// serveOptions is what `slipway serve` was asked for.
type serveOptions struct {
	addr, publicURL, publicAddr string
	cert, key, data             string
	keep                        int
	maxUpload                   int64
	loupe, loupeTokenFile       string
	loupeTokenExplicit          bool
	boardURL, vercel            string
	boardRefresh                time.Duration
}

// lookupHost resolves --public-url's host when --public-addr is not given.
// Tests replace it so they do no DNS.
var lookupHost = func(ctx context.Context, host string) ([]string, error) {
	return net.DefaultResolver.LookupHost(ctx, host)
}

func defaultDataDir() string {
	if dir, err := os.UserConfigDir(); err == nil {
		return filepath.Join(dir, "slipway")
	}
	return "slipway"
}

func defaultLoupeTokenFile() string {
	if dir, err := os.UserCacheDir(); err == nil {
		return filepath.Join(dir, "loupe", "token")
	}
	return ""
}

func parseServeFlags(args []string, stderr io.Writer) (serveOptions, error) {
	var o serveOptions
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&o.addr, "addr", strings.TrimPrefix(builds.DefaultServer, "http://"), "loopback address for the build API and the Builds page")
	fs.StringVar(&o.publicURL, "public-url", "", "https origin every install link is built on, such as https://mac.example.ts.net:18471 (required)")
	fs.StringVar(&o.publicAddr, "public-addr", "", "address the install links listen on (default: --public-url's host resolved to an IP, with its port)")
	fs.StringVar(&o.cert, "cert", "", "TLS certificate for --public-url's host, read in place (required)")
	fs.StringVar(&o.key, "key", "", "TLS key for --cert, read in place (required)")
	fs.StringVar(&o.data, "data", defaultDataDir(), "directory holding builds/, keys.json and status/")
	fs.IntVar(&o.keep, "keep", builds.DefaultKeep, "unpinned builds kept per project and platform")
	fs.Int64Var(&o.maxUpload, "max-upload", builds.DefaultMaxUploadBytes, "largest IPA or APK accepted, in bytes")
	fs.StringVar(&o.loupe, "loupe", "https://localhost:18456", `loupe to register with as an extension; "" turns registration off`)
	fs.StringVar(&o.loupeTokenFile, "loupe-token-file", defaultLoupeTokenFile(), "loupe's token (LOUPE_TOKEN wins unless this is set)")
	fs.StringVar(&o.boardURL, "board-url", "", "Vercel Board to show at /board/, as `vercel board whoami --json` prints it (default: board view off)")
	fs.StringVar(&o.vercel, "vercel", "vercel", "vercel CLI the board view reads the board through")
	fs.DurationVar(&o.boardRefresh, "board-refresh", board.DefaultRefresh, "how often the board view reads the board again")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: slipway serve --public-url https://HOST:PORT --cert FILE --key FILE [flags]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return o, err
		}
		return o, usageError{err}
	}
	if fs.NArg() > 0 {
		return o, usagef("unexpected argument %q", fs.Arg(0))
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "loupe-token-file" {
			o.loupeTokenExplicit = true
		}
	})
	if err := checkLoopback(o.addr); err != nil {
		return o, usageError{err}
	}
	if o.publicURL == "" {
		return o, usagef("--public-url is required: the https origin phones open, such as https://mac.example.ts.net:18471")
	}
	base, err := server.PublicBase(o.publicURL)
	if err != nil {
		return o, usagef("--public-url: %v", err)
	}
	o.publicURL = base
	if o.cert == "" || o.key == "" {
		return o, usagef("--cert and --key are required: iOS installs only over https")
	}
	if o.keep < 1 {
		return o, usagef("--keep: at least 1")
	}
	if o.maxUpload < 1 {
		return o, usagef("--max-upload: at least 1 byte")
	}
	if o.loupe != "" {
		if err := loupereg.CheckOrigin(o.loupe); err != nil {
			return o, usagef("--loupe %q: %v", o.loupe, err)
		}
	}
	if o.boardURL != "" {
		if err := board.CheckURL(o.boardURL); err != nil {
			return o, usagef("--board-url %q: %v", o.boardURL, err)
		}
		if o.boardRefresh < 10*time.Second {
			return o, usagef("--board-refresh: at least 10s; each refresh runs several vercel calls")
		}
	}
	return o, nil
}

// lookPath finds the vercel CLI. Tests replace it.
var lookPath = exec.LookPath

// openBoard is the board view's cache and key, or nil, nil when
// --board-url is not given. A vercel CLI that cannot be found fails serve;
// one that cannot read the board yet is only logged by the cache's first
// refresh, which runs after the listeners are up.
func openBoard(o serveOptions, logf func(string, ...any)) (*board.Cache, *builds.KeyFile, error) {
	if o.boardURL == "" {
		return nil, nil, nil
	}
	bin, err := lookPath(o.vercel)
	if err != nil {
		return nil, nil, fmt.Errorf("--vercel %q: %w; the board view reads the board through the vercel CLI", o.vercel, err)
	}
	key, err := builds.NewKeyFile(filepath.Join(o.data, "board.key"))
	if err != nil {
		return nil, nil, err
	}
	return board.NewCache(&board.Client{Bin: bin, URL: o.boardURL}, o.boardRefresh, logf), key, nil
}

// checkLoopback refuses an API address another machine could reach: the
// API asks for no credential.
func checkLoopback(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("--addr %q: %v", addr, err)
	}
	if _, err := strconv.Atoi(port); err != nil {
		return fmt.Errorf("--addr %q: want a numeric port", addr)
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("--addr %q: the API has no auth, so it listens on loopback only (127.0.0.1, ::1 or localhost)", addr)
}

// publicListenAddr is --public-addr, or --public-url's host resolved to one
// address with --public-url's port, so the install links listen on that
// address and not on every interface.
func publicListenAddr(ctx context.Context, o serveOptions) (string, error) {
	if o.publicAddr != "" {
		return o.publicAddr, nil
	}
	u, err := url.Parse(o.publicURL)
	if err != nil {
		return "", err
	}
	port := u.Port()
	if port == "" {
		port = "443"
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); ip != nil {
		return net.JoinHostPort(ip.String(), port), nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := lookupHost(ctx, host)
	if err == nil && len(addrs) == 0 {
		err = errors.New("no addresses")
	}
	if err != nil {
		return "", fmt.Errorf("resolve %s for the install links: %v; pass --public-addr with the address to listen on, such as the Mac's tailnet IP and port %s", host, err, port)
	}
	pick := addrs[0]
	for _, a := range addrs {
		if ip := net.ParseIP(a); ip != nil && ip.To4() != nil {
			pick = a
			break
		}
	}
	return net.JoinHostPort(pick, port), nil
}

func runServe(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	o, err := parseServeFlags(args, stderr)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	return serve(ctx, o, stdout, log.New(stderr, "", log.LstdFlags).Printf)
}

// serve runs both listeners and the loupe registration until ctx ends,
// then unregisters and shuts down.
func serve(ctx context.Context, o serveOptions, stdout io.Writer, logf func(string, ...any)) error {
	if err := os.MkdirAll(o.data, 0o700); err != nil {
		return err
	}
	store, err := builds.NewStore(filepath.Join(o.data, "builds"))
	if err != nil {
		return err
	}
	keys, err := builds.NewProjectKeys(filepath.Join(o.data, "keys.json"))
	if err != nil {
		return err
	}
	cache, boardKey, err := openBoard(o, logf)
	if err != nil {
		return err
	}
	cfg := server.Config{
		Store: store, Keys: keys, StatusDir: filepath.Join(o.data, "status"),
		PublicBase: o.publicURL, Keep: o.keep, MaxUpload: o.maxUpload, Logf: logf,
	}
	if cache != nil {
		cfg.Board, cfg.BoardKey = cache, boardKey
	}
	srv, err := server.New(cfg)
	if err != nil {
		return err
	}
	certs, err := server.LoadCertFiles(o.cert, o.key, logf)
	if err != nil {
		return err
	}
	publicAddr, err := publicListenAddr(ctx, o)
	if err != nil {
		return err
	}

	apiLn, err := net.Listen("tcp", o.addr)
	if err != nil {
		return fmt.Errorf("--addr: %w", err)
	}
	defer apiLn.Close()
	apiTCP := apiLn.Addr().(*net.TCPAddr)
	pubLn, err := net.Listen("tcp", publicAddr)
	if err != nil {
		return fmt.Errorf("listen for the install links on %s: %w (set --public-addr)", publicAddr, err)
	}
	defer pubLn.Close()

	apiSrv := server.HTTPServer(srv.APIHandler(apiTCP.Port))
	pubSrv := server.HTTPServer(srv.OpenHandler())
	pubSrv.TLSConfig = certs.TLSConfig()

	apiURL := "http://" + apiTCP.String()
	fmt.Fprintf(stdout, "slipway: API and Builds page on %s\n", apiURL)
	fmt.Fprintf(stdout, "slipway: install links on %s (listening on %s)\n", srv.Base(), pubLn.Addr())

	errc := make(chan error, 2)
	go func() { errc <- fmt.Errorf("API listener: %w", apiSrv.Serve(apiLn)) }()
	go func() { errc <- fmt.Errorf("install-link listener: %w", pubSrv.ServeTLS(pubLn, "", "")) }()

	boardDone := make(chan struct{})
	boardCtx, boardCancel := context.WithCancel(ctx)
	defer boardCancel()
	if cache != nil {
		fmt.Fprintf(stdout, "slipway: board view on %s/board/, read every %s\n", apiURL, cache.Interval())
		go func() { defer close(boardDone); cache.Run(boardCtx) }()
	} else {
		close(boardDone)
		fmt.Fprintln(stdout, "slipway: board view off (set --board-url)")
	}

	var reg *loupereg.Registrar
	regDone := make(chan struct{})
	regCtx, regCancel := context.WithCancel(ctx)
	defer regCancel()
	if o.loupe != "" {
		reg = &loupereg.Registrar{
			Loupe: o.loupe,
			Ext:   loupereg.Extension{Name: "slipway", URL: apiURL, Label: "Builds", Page: "/"},
			Token: loupereg.TokenSource(o.loupeTokenFile, o.loupeTokenExplicit),
			Logf:  logf,
		}
		go func() { defer close(regDone); reg.Run(regCtx) }()
	} else {
		close(regDone)
		fmt.Fprintln(stdout, "slipway: loupe registration off")
	}

	var runErr error
	select {
	case <-ctx.Done():
		logf("slipway: shutting down")
	case runErr = <-errc:
	}
	regCancel()
	boardCancel()
	<-regDone
	<-boardDone
	if reg != nil {
		uctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := reg.Unregister(uctx); err != nil {
			logf("loupe: unregister: %v", err)
		}
		cancel()
	}
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, s := range []*http.Server{apiSrv, pubSrv} {
		if err := s.Shutdown(sctx); err != nil {
			_ = s.Close()
		}
	}
	if runErr != nil && !errors.Is(runErr, http.ErrServerClosed) {
		return runErr
	}
	return nil
}
