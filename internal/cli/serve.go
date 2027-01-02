package cli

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
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bmcreations/slipway/internal/builds"
	"github.com/bmcreations/slipway/internal/jobs"
	"github.com/bmcreations/slipway/internal/loupereg"
	"github.com/bmcreations/slipway/internal/notify"
	"github.com/bmcreations/slipway/internal/server"
)

// serveOptions is what `slipway serve` was asked for.
type serveOptions struct {
	addr, publicURL, publicAddr string
	configError, serverURL      string
	cert, key, data             string
	keep                        int
	maxUpload                   int64
	loupe, loupeTokenFile       string
	loupeTokenExplicit          bool
	// projects are the directories POST /api/jobs may build, each holding
	// a .slipway.json.
	projects  stringList
	worktrees string
	// remoteFetch lets the remote build page run git fetch.
	remoteFetch bool
	// pushSubject is the contact sent with each Web Push (RFC 8292).
	pushSubject string
	// ntfy is a topic URL to publish finished jobs to, and ntfyTokenFile
	// a file holding its access token.
	ntfy, ntfyTokenFile string
}

// stringList is a flag that may be given more than once.
type stringList []string

func (l *stringList) String() string { return strings.Join(*l, ", ") }

func (l *stringList) Set(v string) error {
	*l = append(*l, v)
	return nil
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

// defaultWorktreeDir is under the user's cache directory, whose path has no
// space: some build scripts break on one, and the default data directory,
// under Application Support, has one.
func defaultWorktreeDir() string {
	if dir, err := os.UserCacheDir(); err == nil {
		return filepath.Join(dir, "slipway", "worktrees")
	}
	return filepath.Join(os.TempDir(), "slipway-worktrees")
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
	fs.Var(&o.projects, "project", "directory holding a .slipway.json that POST /api/jobs may build; repeat for more (none: every job is refused)")
	fs.StringVar(&o.worktrees, "worktrees", defaultWorktreeDir(), "directory a job with a ref checks its commit out in, one per serve")
	fs.BoolVar(&o.remoteFetch, "remote-fetch", false, "let the remote build page run git fetch in a project")
	fs.StringVar(&o.pushSubject, "push-subject", "", "contact sent with each Web Push, a mailto: or https: URL (default: --public-url)")
	fs.StringVar(&o.ntfy, "ntfy", "", "ntfy topic URL to publish finished jobs to, such as https://ntfy.sh/<topic>")
	fs.StringVar(&o.ntfyTokenFile, "ntfy-token-file", "", "file holding the ntfy access token (default: SLIPWAY_NTFY_TOKEN, if set)")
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
	for _, p := range o.projects {
		if !filepath.IsAbs(p) {
			return o, usagef("--project %q: want an absolute path", p)
		}
	}
	if !filepath.IsAbs(o.worktrees) {
		return o, usagef("--worktrees %q: want an absolute path", o.worktrees)
	}
	if o.pushSubject == "" {
		o.pushSubject = o.publicURL
	}
	if !strings.HasPrefix(o.pushSubject, "mailto:") && !strings.HasPrefix(o.pushSubject, "https://") {
		return o, usagef("--push-subject %q: want a mailto: or https: URL", o.pushSubject)
	}
	if o.ntfyTokenFile != "" && o.ntfy == "" {
		return o, usagef("--ntfy-token-file needs --ntfy")
	}
	if o.ntfy != "" {
		if _, err := notify.NewNtfy(o.ntfy, ""); err != nil {
			return o, usagef("--ntfy: %v", err)
		}
	}
	return o, nil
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
	lock, err := lockData(o.data)
	if err != nil {
		return err
	}
	defer lock.Close()
	app, err := openApp(o, logf)
	if err != nil {
		return err
	}

	srv, builder, runner := app.srv, app.builder, app.runner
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
	builder.Server = apiURL
	fmt.Fprintf(stdout, "slipway: API and Builds page on %s\n", apiURL)
	fmt.Fprintf(stdout, "slipway: install links on %s (listening on %s)\n", srv.Base(), pubLn.Addr())
	if projects := runner.Projects(); len(projects) > 0 {
		fmt.Fprintf(stdout, "slipway: build jobs for %s\n", strings.Join(projects, ", "))
		fmt.Fprintln(stdout, "slipway: remote build page on the install-link listener; `slipway remote link` prints it")
	} else {
		fmt.Fprintln(stdout, "slipway: build jobs off: no --project given")
	}

	errc := make(chan error, 2)
	go func() { errc <- fmt.Errorf("API listener: %w", apiSrv.Serve(apiLn)) }()
	go func() { errc <- fmt.Errorf("install-link listener: %w", pubSrv.ServeTLS(pubLn, "", "")) }()

	unregister := register(ctx, o, apiURL, loupereg.TokenSource(o.loupeTokenFile, o.loupeTokenExplicit), logf)
	var runErr error
	select {
	case <-ctx.Done():
		logf("slipway: shutting down")
	case runErr = <-errc:
	}
	unregister()
	// Jobs end first: each build is stopped, and every event stream sends
	// its last event and closes, so none holds the HTTP shutdown open and
	// no build outlives serve.
	runner.Shutdown()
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

// ntfyToken is the ntfy access token: --ntfy-token-file's first line, else
// SLIPWAY_NTFY_TOKEN, else none. A token is never a flag, so it stays out
// of ps and shell history.
func ntfyToken(file string) (string, error) {
	if file == "" {
		return strings.TrimSpace(os.Getenv("SLIPWAY_NTFY_TOKEN")), nil
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return "", fmt.Errorf("--ntfy-token-file: %w", err)
	}
	line, _, _ := strings.Cut(string(raw), "\n")
	return strings.TrimSpace(line), nil
}

type application struct {
	srv     *server.Server
	builder *jobs.ExecBuilder
	runner  *jobs.Runner
}

func openApp(o serveOptions, logf func(string, ...any)) (*application, error) {
	store, err := builds.NewStore(filepath.Join(o.data, "builds"))
	if err != nil {
		return nil, err
	}
	keys, err := builds.NewProjectKeys(filepath.Join(o.data, "keys.json"))
	if err != nil {
		return nil, err
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("find slipway's own binary for build jobs: %w", err)
	}
	remoteKey, err := builds.NewKeyFile(filepath.Join(o.data, "remote.key"))
	if err != nil {
		return nil, err
	}
	subject := o.pushSubject
	if subject == "" {
		subject = o.publicURL
	}
	push, err := notify.NewPush(filepath.Join(o.data, "push"), subject, logf)
	if err != nil {
		return nil, err
	}
	var ntfy *notify.Ntfy
	if o.ntfy != "" {
		token, err := ntfyToken(o.ntfyTokenFile)
		if err != nil {
			return nil, err
		}
		if ntfy, err = notify.NewNtfy(o.ntfy, token); err != nil {
			return nil, fmt.Errorf("--ntfy: %w", err)
		}
	}
	var srv *server.Server
	onFinish := func(info jobs.Info) {
		base := srv.Base()
		if base == "" {
			return
		}
		notify.New(notify.Config{Base: base, PageKey: remoteKey.Key, Push: push, Ntfy: ntfy, Logf: logf}).JobFinished(info)
	}
	// Server is set once the API listens: every job's upload goes to this
	// serve, whatever the repository's .slipway.json names.
	builder := &jobs.ExecBuilder{Exe: exe}
	runner, err := jobs.New(jobs.Config{
		Projects: o.projects, LogDir: filepath.Join(o.data, "jobs"), WorktreeDir: o.worktrees,
		Builder: builder, Logf: logf, OnFinish: onFinish,
	})
	if err != nil {
		return nil, fmt.Errorf("--project: %w", err)
	}
	srv, err = server.New(server.Config{
		Store: store, Keys: keys, StatusDir: filepath.Join(o.data, "status"),
		PublicBase: o.publicURL, ConfigError: o.configError, ServerURL: o.serverURL, Keep: o.keep, MaxUpload: o.maxUpload, Jobs: runner, Logf: logf,
		Remote: remoteKey, RemoteFetch: o.remoteFetch, Push: push,
	})
	if err != nil {
		return nil, err
	}
	return &application{srv, builder, runner}, nil
}

func register(ctx context.Context, o serveOptions, apiURL string, token func() (string, error), logf func(string, ...any)) func() {
	var reg *loupereg.Registrar
	regDone := make(chan struct{})
	regCtx, regCancel := context.WithCancel(ctx)

	if o.loupe != "" {
		reg = &loupereg.Registrar{
			Loupe: o.loupe,
			Ext:   loupereg.Extension{Name: "slipway", URL: apiURL, Label: "Builds", Page: "/"},
			Token: token,
			Logf:  logf,
		}
		go func() { defer close(regDone); reg.Run(regCtx) }()
	} else {
		close(regDone)
		logf("slipway: loupe registration off")
	}

	return func() {
		regCancel()
		<-regDone
		if reg != nil {
			uctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if err := reg.Unregister(uctx); err != nil {
				logf("loupe: unregister: %v", err)
			}
			cancel()
		}
	}
}
