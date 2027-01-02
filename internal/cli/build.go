package cli

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	qrcode "github.com/skip2/go-qrcode"
	"howett.net/plist"

	"github.com/bmcreations/slipway/internal/androidsdk"
	"github.com/bmcreations/slipway/internal/builds"
	"github.com/bmcreations/slipway/internal/server"
	"github.com/bmcreations/slipway/internal/tailnet"
)

const buildUsage = `usage: slipway build [ios|android] [flags]

Builds this repository's app from .slipway.json in this shell, packages it,
uploads it to slipway serve and fetches its install link the way a phone
does. The platform may be left out when the file has only one recipe.

flags:
  -configuration name  iOS: build this configuration instead of the recipe's (e.g. Release)
  -C dir               look for .slipway.json from dir instead of the current directory
  -config path         use this file instead of looking for .slipway.json
  -server url          the slipway API (default: the file's server, then SLIPWAY_SERVER,
                       then ` + builds.DefaultServer + `)
  -v                   stream the build's output; by default it goes to the log only
  -no-verify           skip fetching the install link after the upload
  -json                print the upload's answer as one JSON object; progress stays on stderr
  -o path              also copy the uploaded IPA or APK to path
`

type buildOptions struct {
	platform, configuration string
	dir, configPath         string
	server, out             string
	verbose, noVerify, json bool
}

// runBuild is `slipway build`: it runs the recipe in this process's
// environment and uploads the result. slipway serve's build jobs run this
// same command, with serve's environment, for the projects it lists.
func runBuild(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	o, err := parseBuildFlags(args, stderr)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	return buildAndUpload(ctx, o, stdout, stderr)
}

func parseBuildFlags(args []string, stderr io.Writer) (buildOptions, error) {
	var o buildOptions
	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, buildUsage) }
	fs.StringVar(&o.configuration, "configuration", "", "")
	fs.StringVar(&o.dir, "C", "", "")
	fs.StringVar(&o.configPath, "config", "", "")
	fs.StringVar(&o.server, "server", "", "")
	fs.BoolVar(&o.verbose, "v", false, "")
	fs.BoolVar(&o.noVerify, "no-verify", false, "")
	fs.BoolVar(&o.json, "json", false, "")
	fs.StringVar(&o.out, "o", "", "")
	pos, err := parseInterspersed(fs, args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return o, err
		}
		return o, usageError{err}
	}
	switch {
	case len(pos) > 1:
		return o, usagef("one platform at most, got %s", strings.Join(pos, " "))
	case len(pos) == 1 && !builds.ValidPlatform(pos[0]):
		return o, usagef("platform %q: want ios or android", pos[0])
	case len(pos) == 1:
		o.platform = pos[0]
	}
	if o.dir != "" && o.configPath != "" {
		return o, usagef("-C and -config: give one; -config names the file, -C where to look for it")
	}
	return o, nil
}

// parseInterspersed lets flags follow the platform: flag.Parse stops at
// the first word that is not a flag.
func parseInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		args = fs.Args()
		if len(args) == 0 {
			return pos, nil
		}
		if args[0] == "--" {
			return append(pos, args[1:]...), nil
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

// findConfig is the .slipway.json a build reads: -config as given, or the
// first one found walking up from -C (the current directory without it).
// The path comes back absolute, since the recipe's paths resolve against
// its directory.
func findConfig(o buildOptions) (string, builds.RepoConfig, error) {
	path := o.configPath
	if path == "" {
		start := o.dir
		if start == "" {
			start = "."
		}
		p, err := builds.FindRepoConfig(start)
		if err != nil {
			return "", builds.RepoConfig{}, err
		}
		path = p
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", builds.RepoConfig{}, err
	}
	cfg, err := builds.LoadRepoConfig(abs)
	if err != nil {
		return "", builds.RepoConfig{}, err
	}
	return abs, cfg, nil
}

// resolveServer picks the API: -server, then the file's server, then
// SLIPWAY_SERVER, then the default.
func resolveServer(flagValue, fileValue, env string) string {
	for _, s := range []string{flagValue, fileValue, env} {
		if s != "" {
			return s
		}
	}
	return builds.DefaultServer
}

// checkServer parses the API's URL. The API asks for no credential and an
// upload carries the whole app, so plain http is only for loopback: a
// remote server must be https.
func checkServer(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil {
		return nil, fmt.Errorf("server %q: %w", raw, err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, fmt.Errorf("server %q: want an http or https URL such as %s", raw, builds.DefaultServer)
	}
	if u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("server %q: want a scheme, a host and a port, nothing after", raw)
	}
	if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
		return nil, fmt.Errorf("server %q: plain http is only for a loopback address; use https to reach another machine", raw)
	}
	return u, nil
}

func isLoopbackHost(h string) bool {
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// buildResult is what -json prints: the upload's answer and the project's
// link, which always opens its newest builds.
type buildResult struct {
	server.UploadResponse
	ProjectLink string `json:"projectLink,omitempty"`
}

func buildAndUpload(ctx context.Context, o buildOptions, stdout, stderr io.Writer) error {
	cfgPath, cfg, err := findConfig(o)
	if err != nil {
		return err
	}
	platform, err := pickPlatform(cfg, cfgPath, o.platform)
	if err != nil {
		return err
	}
	if o.configuration != "" && platform != builds.IOS {
		return usagef("-configuration is for iOS builds; an Android recipe names its variant in its steps")
	}
	base, err := checkServer(resolveServer(o.server, cfg.Server, os.Getenv("SLIPWAY_SERVER")))
	if err != nil {
		return err
	}
	c := newAPIClient(base)

	// Ask the server first, so a server that is not running fails now
	// rather than after a ten-minute build.
	if err := c.get(ctx, "/api/builds/projects", nil); err != nil {
		return err
	}

	work, err := os.MkdirTemp("", "slipway-build-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	logPath := filepath.Join(work, "build.log")
	logf, err := os.Create(logPath)
	if err != nil {
		return err
	}
	defer logf.Close()

	r := &buildRun{
		cfg: cfg, configDir: filepath.Dir(cfgPath), configuration: o.configuration,
		log: logf, verbose: o.verbose, stderr: stderr, work: work, now: time.Now(),
	}
	var artifact string
	var meta builds.Meta
	if platform == builds.IOS {
		artifact, meta, err = r.ios(ctx)
	} else {
		artifact, meta, err = r.android(ctx)
	}
	if err != nil {
		// Keep the log: the work dir goes, and the log is why it failed.
		kept := filepath.Join(os.TempDir(), fmt.Sprintf("slipway-build-%s-%s-%s.log", cfg.Name, platform, r.now.Format("20060102-150405")))
		if cerr := copyFile(logPath, kept, 0o600); cerr == nil {
			r.printTail(kept)
			return fmt.Errorf("%w (log: %s)", err, kept)
		}
		return err
	}
	_ = logf.Sync()

	fmt.Fprintf(stderr, "==> upload %s to %s\n", filepath.Base(artifact), base.Redacted())
	up, err := c.uploadBuild(ctx, cfg.Name, platform, artifact, logPath, meta)
	if err != nil {
		return err
	}
	if !o.noVerify && up.Links.Page != "" {
		fmt.Fprintf(stderr, "==> fetch %s as a phone would, with no credential\n", up.Links.Page)
		if err := verifyLinks(ctx, publicClient(), up.BuildInfo, artifact); err != nil {
			return fmt.Errorf("uploaded as %s, but its link fails: %w", up.ID, err)
		}
	}
	if o.out != "" {
		if err := copyFile(artifact, o.out, 0o644); err != nil {
			return fmt.Errorf("uploaded as %s, but -o: %w", up.ID, err)
		}
		fmt.Fprintf(stderr, "==> copied %s to %s\n", filepath.Base(artifact), o.out)
	}

	// The project's link is read after the upload: the list names only
	// projects that have a build, so before a project's first upload it
	// has none.
	res := buildResult{UploadResponse: up}
	var projects server.BuildProjectsResponse
	if err := c.get(ctx, "/api/builds/projects", &projects); err != nil {
		fmt.Fprintf(stderr, "warning: no project link: %v\n", err)
	}
	for _, p := range projects.Projects {
		if p.Name == cfg.Name {
			res.ProjectLink = p.Link
		}
	}

	if up.Links.Page == "" {
		fmt.Fprintf(stderr, "stored, no install link: %s\n", projects.PublicStatus.Reason)
		if !o.json {
			return nil
		}
	}
	if o.json {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	}
	fmt.Fprintf(stdout, "OK %s\n", up.Links.Page)
	fmt.Fprintf(stdout, "  %s\n", buildSummary(up.Build))
	if up.Platform == builds.IOS {
		fmt.Fprintf(stdout, "  install: %s\n", up.Links.Install)
	}
	if res.ProjectLink != "" {
		fmt.Fprintf(stdout, "  latest %s build, always: %s\n", cfg.Name, res.ProjectLink)
	}
	if f, ok := stdout.(*os.File); ok && isTerminal(f) {
		if q, err := qrcode.New(up.Links.Page, qrcode.Low); err == nil {
			fmt.Fprint(stdout, q.ToSmallString(false))
		}
	}
	return nil
}

// isTerminal reports whether f is a terminal rather than a file or a pipe.
func isTerminal(f *os.File) bool {
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

func pickPlatform(cfg builds.RepoConfig, cfgPath, want string) (string, error) {
	have := cfg.Platforms()
	if want == "" {
		if len(have) == 1 {
			return have[0], nil
		}
		return "", usagef("%s builds for %s: name one", cfg.Name, strings.Join(have, " and "))
	}
	for _, h := range have {
		if h == want {
			return want, nil
		}
	}
	if !builds.ValidPlatform(want) {
		return "", usagef("platform %q: want ios or android", want)
	}
	return "", fmt.Errorf("%s has no %s recipe", cfgPath, want)
}

// buildSummary is the line under OK: what was built, how it is signed and
// where it came from.
func buildSummary(b builds.Build) string {
	parts := []string{b.Project, b.Platform}
	if b.Version != "" || b.BuildNumber != "" {
		parts = append(parts, fmt.Sprintf("%s (%s)", b.Version, b.BuildNumber))
	}
	if b.Configuration != "" {
		parts = append(parts, b.Configuration)
	}
	if sg := b.Signing; sg != nil && sg.Kind != "" {
		s := sg.Kind
		if sg.ProvisionedDevices > 0 {
			s += fmt.Sprintf(", %d provisioned devices", sg.ProvisionedDevices)
		}
		parts = append(parts, s)
	}
	if b.Commit != "" {
		src := b.Commit
		if b.Branch != "" {
			src = b.Branch + " @ " + src
		}
		if b.Dirty {
			src += " (uncommitted changes)"
		}
		parts = append(parts, src)
	}
	return strings.Join(parts, ", ")
}

// buildRun is one build: its steps' output goes to log, and to stderr
// as well with -v.
type buildRun struct {
	cfg           builds.RepoConfig
	configDir     string
	configuration string
	log           *os.File
	verbose       bool
	stderr        io.Writer
	work          string
	now           time.Time
}

// runDir is where a recipe's commands run: its dir, relative to the
// config file's directory.
func (r *buildRun) runDir(dir string) (string, error) {
	d := filepath.Join(r.configDir, dir)
	if fi, err := os.Stat(d); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("dir %s: not a directory", d)
	}
	return d, nil
}

// run runs argv in dir with no shell between: .slipway.json names argv
// arrays, so nothing in it is word-split or globbed.
func (r *buildRun) run(ctx context.Context, dir string, argv []string) error {
	fmt.Fprintf(r.stderr, "==> %s\n", strings.Join(argv, " "))
	fmt.Fprintf(r.log, "==> (in %s) %s\n", dir, strings.Join(argv, " "))
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	var w io.Writer = r.log
	if r.verbose {
		w = io.MultiWriter(r.log, r.stderr)
	}
	cmd.Stdout, cmd.Stderr = w, w
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", argv[0], err)
	}
	return nil
}

func (r *buildRun) steps(ctx context.Context, dir string, steps [][]string, vars map[string]string) error {
	for _, step := range steps {
		argv := make([]string, len(step))
		for i, a := range step {
			v, err := expand(a, vars)
			if err != nil {
				return err
			}
			argv[i] = v
		}
		if err := r.run(ctx, dir, argv); err != nil {
			return err
		}
	}
	return nil
}

// printTail shows the end of a failed build's log, unless -v already
// streamed all of it.
func (r *buildRun) printTail(path string) {
	if r.verbose {
		return
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) > 40 {
		lines = lines[len(lines)-40:]
	}
	fmt.Fprintln(r.stderr, strings.Join(lines, "\n"))
}

var placeholderRE = regexp.MustCompile(`\{[A-Za-z]+\}`)

// expand fills a step's placeholders. RepoConfig.Validate has already
// refused unknown ones; one with no value here, such as {team} on a recipe
// with no team, is an error rather than an empty argument.
func expand(s string, vars map[string]string) (string, error) {
	var err error
	out := placeholderRE.ReplaceAllStringFunc(s, func(ph string) string {
		v := vars[ph]
		if v == "" && err == nil {
			err = fmt.Errorf("%q uses %s, which this recipe does not set", s, ph)
		}
		return v
	})
	return out, err
}

var pbxVersion = regexp.MustCompile(`CURRENT_PROJECT_VERSION = "?([0-9]+(?:\.[0-9]+)*)"?;`)

// stampBuildNumber is a fresh build number: by default the project's
// highest CURRENT_PROJECT_VERSION, then the month and day, then the hour
// and minute, each without leading zeros (272 -> 272.1122.1958), so each
// build installs over the last and a log exported from the phone names
// the build it came from.
func stampBuildNumber(pbx []byte, format string, now time.Time) (string, error) {
	var best string
	for _, m := range pbxVersion.FindAllSubmatch(pbx, -1) {
		if v := string(m[1]); best == "" || versionNewer(v, best) {
			best = v
		}
	}
	if best == "" {
		return "", errors.New("no CURRENT_PROJECT_VERSION in the project file")
	}
	if format == "" {
		format = builds.DefaultBuildNumberFormat
	}
	return strings.NewReplacer(
		"{base}", best,
		"{MMDD}", strconv.Itoa(int(now.Month())*100+now.Day()),
		"{HHMM}", strconv.Itoa(now.Hour()*100+now.Minute()),
	).Replace(format), nil
}

// pbxTeam matches a DEVELOPMENT_TEAM setting, plain or with an SDK
// condition ("DEVELOPMENT_TEAM[sdk=iphoneos*]"), quoted or not.
var pbxTeam = regexp.MustCompile(`"?DEVELOPMENT_TEAM(?:\[[^\]]*\])?"? = "?([^";]*)"?;`)

// pbxprojTeam is the one team a project file signs with. Empty values and
// build-setting references like $(TEAM) are skipped. No team, or more than
// one, is an error: the config then has to name the team itself.
func pbxprojTeam(pbx []byte) (string, error) {
	var ids []string
	for _, m := range pbxTeam.FindAllSubmatch(pbx, -1) {
		v := strings.TrimSpace(string(m[1]))
		if v == "" || strings.HasPrefix(v, "$") || slices.Contains(ids, v) {
			continue
		}
		ids = append(ids, v)
	}
	switch len(ids) {
	case 0:
		return "", errors.New("no DEVELOPMENT_TEAM in the project file; set team to the team ID")
	case 1:
		if !builds.ValidTeamID(ids[0]) {
			return "", fmt.Errorf("DEVELOPMENT_TEAM %q is not a 10-character team ID", ids[0])
		}
		return ids[0], nil
	}
	return "", fmt.Errorf("the project file names %d teams (%s); set team to the one to sign with", len(ids), strings.Join(ids, ", "))
}

// versionNewer compares dotted numbers numerically: 272 beats 99.
func versionNewer(a, b string) bool {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(as) && i < len(bs); i++ {
		x, _ := strconv.Atoi(as[i])
		y, _ := strconv.Atoi(bs[i])
		if x != y {
			return x > y
		}
	}
	return len(as) > len(bs)
}

// repoPath resolves a recipe's path against the directory its commands
// run in.
func repoPath(dir, p string) string {
	p = builds.ExpandHome(p)
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(dir, p)
}

// derivedDataDir is where xcodebuild keeps a project's intermediates. It
// persists between builds, so a second build is incremental.
func derivedDataDir(name string) (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(cache, "slipway", "derived", name, builds.IOS), nil
}

// ios builds, inspects and packages an iOS recipe.
func (r *buildRun) ios(ctx context.Context) (string, builds.Meta, error) {
	rec := r.cfg.IOS
	dir, err := r.runDir(rec.Dir)
	if err != nil {
		return "", builds.Meta{}, err
	}
	conf := r.configuration
	if conf == "" {
		conf = rec.Configuration
	}
	if conf == "" {
		conf = "Debug"
	}
	derived, err := derivedDataDir(r.cfg.Name)
	if err != nil {
		return "", builds.Meta{}, err
	}
	var number string
	if bn := rec.BuildNumber; bn != nil {
		pbx, err := os.ReadFile(repoPath(dir, bn.Path))
		if err != nil {
			return "", builds.Meta{}, fmt.Errorf("buildNumber: %w", err)
		}
		if number, err = stampBuildNumber(pbx, bn.Format, r.now); err != nil {
			return "", builds.Meta{}, fmt.Errorf("buildNumber: %s: %w", bn.Path, err)
		}
	}
	team, teamSource := rec.Team.ID, builds.ConfigFile
	if rec.Team.From != "" {
		pbx, err := os.ReadFile(repoPath(dir, rec.Team.Path))
		if err != nil {
			return "", builds.Meta{}, fmt.Errorf("team: %w", err)
		}
		if team, err = pbxprojTeam(pbx); err != nil {
			return "", builds.Meta{}, fmt.Errorf("team: %s: %w", rec.Team.Path, err)
		}
		teamSource = rec.Team.Path
		fmt.Fprintf(r.stderr, "==> team %s, from %s\n", team, teamSource)
	}
	vars := map[string]string{
		"{configuration}": conf, "{derivedData}": derived, "{buildNumber}": number,
		"{scheme}": rec.Scheme, "{team}": team,
	}
	if err := r.steps(ctx, dir, rec.PreSteps, vars); err != nil {
		return "", builds.Meta{}, err
	}
	var app string
	if len(rec.Steps) > 0 {
		if err := r.steps(ctx, dir, rec.Steps, vars); err != nil {
			return "", builds.Meta{}, err
		}
		p, err := expand(rec.App, vars)
		if err != nil {
			return "", builds.Meta{}, err
		}
		app = repoPath(dir, p)
	} else {
		args := xcodeArgs(rec, dir, conf, derived)
		argv := append([]string{"xcodebuild", "build"}, args...)
		if team != "" {
			argv = append(argv, "DEVELOPMENT_TEAM="+team)
		}
		if number != "" {
			argv = append(argv, "CURRENT_PROJECT_VERSION="+number)
		}
		if rec.AllowProvisioningUpdates {
			argv = append(argv, "-allowProvisioningUpdates")
		}
		if err := r.run(ctx, dir, argv); err != nil {
			return "", builds.Meta{}, err
		}
		p, err := productPath(ctx, dir, args)
		if err != nil {
			return "", builds.Meta{}, err
		}
		app = p
	}
	meta, err := inspectApp(ctx, app, r.now)
	if err != nil {
		return "", builds.Meta{}, err
	}
	meta.Configuration = conf
	if team != "" && meta.Signing.Team != team {
		return "", builds.Meta{}, fmt.Errorf("%s is signed by team %s, not %s as %s says", filepath.Base(app), meta.Signing.Team, team, teamSource)
	}
	if err := checkBundleID(rec.BundleID, meta.BundleID); err != nil {
		return "", builds.Meta{}, err
	}
	fillGit(ctx, dir, &meta)
	fmt.Fprintf(r.stderr, "==> package %s\n", filepath.Base(app))
	ipa, err := packageIPA(ctx, app, r.work)
	if err != nil {
		return "", builds.Meta{}, err
	}
	return ipa, meta, nil
}

func xcodeArgs(rec *builds.IOSRecipe, dir, conf, derived string) []string {
	args := []string{"-scheme", rec.Scheme}
	if rec.Project != "" {
		args = append(args, "-project", repoPath(dir, rec.Project))
	} else {
		args = append(args, "-workspace", repoPath(dir, rec.Workspace))
	}
	return append(args, "-destination", "generic/platform=iOS", "-configuration", conf, "-derivedDataPath", derived)
}

// productPath asks xcodebuild where the app went: the first target whose
// wrapper is an .app.
func productPath(ctx context.Context, dir string, args []string) (string, error) {
	cmd := exec.CommandContext(ctx, "xcodebuild", append([]string{"-showBuildSettings", "-json"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("xcodebuild -showBuildSettings: %w", err)
	}
	return parseProductPath(out)
}

func parseProductPath(out []byte) (string, error) {
	var targets []struct {
		BuildSettings map[string]string `json:"buildSettings"`
	}
	if err := json.Unmarshal(out, &targets); err != nil {
		return "", fmt.Errorf("xcodebuild -showBuildSettings: %w", err)
	}
	for _, t := range targets {
		s := t.BuildSettings
		if s["WRAPPER_EXTENSION"] == "app" && s["TARGET_BUILD_DIR"] != "" && s["WRAPPER_NAME"] != "" {
			return filepath.Join(s["TARGET_BUILD_DIR"], s["WRAPPER_NAME"]), nil
		}
	}
	return "", errors.New("xcodebuild -showBuildSettings lists no .app target for this scheme")
}

type infoPlist struct {
	CFBundleIdentifier         string
	CFBundleShortVersionString string
	CFBundleVersion            string
	CFBundleDisplayName        string
	CFBundleName               string
}

type provisioningProfile struct {
	Name                 string
	TeamIdentifier       []string
	ProvisionedDevices   []string
	ProvisionsAllDevices bool
	ExpirationDate       time.Time
	Entitlements         struct {
		GetTaskAllow bool `plist:"get-task-allow"`
	}
}

// inspectApp reads what the install page and manifest need from a built
// .app, and refuses one a phone could not install: no embedded profile
// means signing failed, an App Store profile installs only through
// TestFlight, and an expired one installs nowhere.
func inspectApp(ctx context.Context, app string, now time.Time) (builds.Meta, error) {
	raw, err := os.ReadFile(filepath.Join(app, "Info.plist"))
	if err != nil {
		return builds.Meta{}, fmt.Errorf("built app: %w", err)
	}
	var info infoPlist
	if _, err := plist.Unmarshal(raw, &info); err != nil {
		return builds.Meta{}, fmt.Errorf("%s/Info.plist: %w", filepath.Base(app), err)
	}
	prov := filepath.Join(app, "embedded.mobileprovision")
	if _, err := os.Stat(prov); err != nil {
		return builds.Meta{}, fmt.Errorf("%s has no embedded.mobileprovision: signing failed", filepath.Base(app))
	}
	decoded, err := exec.CommandContext(ctx, "security", "cms", "-D", "-i", prov).Output()
	if err != nil {
		return builds.Meta{}, fmt.Errorf("security cms -D %s: %w", prov, err)
	}
	sg, err := parseProfile(decoded, now)
	if err != nil {
		return builds.Meta{}, err
	}
	name := info.CFBundleDisplayName
	if name == "" {
		name = info.CFBundleName
	}
	return builds.Meta{
		BundleID: info.CFBundleIdentifier, Name: name,
		Version: info.CFBundleShortVersionString, BuildNumber: info.CFBundleVersion,
		Signing: sg,
	}, nil
}

func parseProfile(decoded []byte, now time.Time) (*builds.Signing, error) {
	var pp provisioningProfile
	if _, err := plist.Unmarshal(decoded, &pp); err != nil {
		return nil, fmt.Errorf("embedded.mobileprovision: %w", err)
	}
	sg := &builds.Signing{ProfileName: pp.Name, ProvisionedDevices: len(pp.ProvisionedDevices)}
	if len(pp.TeamIdentifier) > 0 {
		sg.Team = pp.TeamIdentifier[0]
	}
	switch {
	case pp.ProvisionsAllDevices:
		sg.Kind = "enterprise"
	case len(pp.ProvisionedDevices) > 0 && pp.Entitlements.GetTaskAllow:
		sg.Kind = "development"
	case len(pp.ProvisionedDevices) > 0:
		sg.Kind = "ad-hoc"
	default:
		return nil, fmt.Errorf("profile %q lists no devices: an App Store build installs only through TestFlight", pp.Name)
	}
	if !pp.ExpirationDate.IsZero() {
		if pp.ExpirationDate.Before(now) {
			return nil, fmt.Errorf("profile %q expired on %s", pp.Name, pp.ExpirationDate.Format("2006-01-02"))
		}
		sg.ProfileExpires = pp.ExpirationDate.UTC().Format("2006-01-02")
	}
	return sg, nil
}

func checkBundleID(want, got string) error {
	if want == "" || want == "built" || want == got {
		return nil
	}
	return fmt.Errorf("built %s, but %s says bundleId %s", got, builds.ConfigFile, want)
}

// packageIPA zips app as Payload/<name>.app. --keepParent keeps the
// Payload/ directory in the archive; without it the .app sits at the root,
// which the installer refuses. --norsrc and --noextattr keep AppleDouble
// ._ files out, which also break the install.
func packageIPA(ctx context.Context, app, work string) (string, error) {
	stage := filepath.Join(work, "Payload")
	if err := os.MkdirAll(stage, 0o755); err != nil {
		return "", err
	}
	flags := []string{"--norsrc", "--noextattr", "--noqtn"}
	if out, err := exec.CommandContext(ctx, "ditto", append(flags, app, filepath.Join(stage, filepath.Base(app)))...).CombinedOutput(); err != nil {
		return "", fmt.Errorf("ditto: %w: %s", err, bytes.TrimSpace(out))
	}
	ipa := filepath.Join(work, "app.ipa")
	args := append([]string{"-c", "-k"}, flags...)
	if out, err := exec.CommandContext(ctx, "ditto", append(args, "--keepParent", stage, ipa)...).CombinedOutput(); err != nil {
		return "", fmt.Errorf("ditto -c: %w: %s", err, bytes.TrimSpace(out))
	}
	// The server runs the same check; running it here fails before the
	// upload rather than after it.
	if err := builds.CheckArchive(ipa, builds.IOS); err != nil {
		return "", fmt.Errorf("packaged IPA: %w", err)
	}
	return ipa, nil
}

// android runs an Android recipe and reads the APK it made.
func (r *buildRun) android(ctx context.Context) (string, builds.Meta, error) {
	rec := r.cfg.Android
	dir, err := r.runDir(rec.Dir)
	if err != nil {
		return "", builds.Meta{}, err
	}
	if err := r.steps(ctx, dir, rec.PreSteps, nil); err != nil {
		return "", builds.Meta{}, err
	}
	if err := r.steps(ctx, dir, rec.Steps, nil); err != nil {
		return "", builds.Meta{}, err
	}
	matches, err := filepath.Glob(repoPath(dir, rec.APK))
	if err != nil {
		return "", builds.Meta{}, err
	}
	if len(matches) != 1 {
		return "", builds.Meta{}, fmt.Errorf("apk %q matched %d files after the build, want exactly 1: %s", rec.APK, len(matches), strings.Join(matches, ", "))
	}
	apk := matches[0]
	aapt2 := androidsdk.AAPT2(androidsdk.Root())
	if aapt2 == "" {
		return "", builds.Meta{}, errors.New("aapt2 not found: install Android SDK build-tools, or set ANDROID_HOME")
	}
	out, err := exec.CommandContext(ctx, aapt2, "dump", "badging", apk).Output()
	if err != nil {
		return "", builds.Meta{}, fmt.Errorf("aapt2 dump badging %s: %w", filepath.Base(apk), err)
	}
	meta, err := parseBadging(out)
	if err != nil {
		return "", builds.Meta{}, err
	}
	if err := checkBundleID(rec.BundleID, meta.BundleID); err != nil {
		return "", builds.Meta{}, err
	}
	// The server checks this too; checking here fails before the upload.
	if err := builds.CheckArchive(apk, builds.Android); err != nil {
		return "", builds.Meta{}, fmt.Errorf("%s: %w", filepath.Base(apk), err)
	}
	fillGit(ctx, dir, &meta)
	return apk, meta, nil
}

var (
	badgingPackage = regexp.MustCompile(`^package: name='([^']*)'(?: versionCode='([^']*)')?(?: versionName='([^']*)')?`)
	badgingLabel   = regexp.MustCompile(`^application-label:'([^']*)'`)
)

// parseBadging reads `aapt2 dump badging`: the package line, the label,
// and application-debuggable, which a debug build carries.
func parseBadging(out []byte) (builds.Meta, error) {
	var m builds.Meta
	kind := "release"
	for _, line := range strings.Split(string(out), "\n") {
		if sm := badgingPackage.FindStringSubmatch(line); sm != nil {
			m.BundleID, m.BuildNumber, m.Version = sm[1], sm[2], sm[3]
		} else if sm := badgingLabel.FindStringSubmatch(line); sm != nil && m.Name == "" {
			m.Name = sm[1]
		} else if strings.HasPrefix(line, "application-debuggable") {
			kind = "debug"
		}
	}
	if m.BundleID == "" {
		return builds.Meta{}, errors.New("aapt2 dump badging printed no package line")
	}
	m.Configuration = kind
	m.Signing = &builds.Signing{Kind: kind}
	return m, nil
}

// fillGit records where the build came from. A directory that is not in a
// git checkout just leaves the fields empty.
func fillGit(ctx context.Context, dir string, m *builds.Meta) {
	git := func(args ...string) string {
		out, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}
	m.Commit = git("rev-parse", "--short=8", "HEAD")
	m.Branch = git("branch", "--show-current")
	m.Dirty = m.Commit != "" && git("status", "--porcelain", "--untracked-files=no") != ""
}

// apiClient talks to slipway serve's API. It sends no credential: the API
// answers only loopback names and refuses a write without
// server.RequestHeader.
type apiClient struct {
	base *url.URL
	http *http.Client
}

func newAPIClient(base *url.URL) *apiClient {
	return &apiClient{base: base, http: &http.Client{Timeout: 30 * time.Second}}
}

// get sends a GET and decodes a 2xx answer into out, when out is not nil.
func (c *apiClient) get(ctx context.Context, path string, out any) error {
	return c.send(ctx, http.MethodGet, path, out)
}

// send sends a body-less request and decodes a 2xx answer into out, when
// out is not nil. Every method but GET and HEAD carries
// server.RequestHeader, which the API wants before it changes anything.
func (c *apiClient) send(ctx context.Context, method, path string, out any) error {
	return c.sendJSON(ctx, method, path, nil, out)
}

// sendJSON is send with in, when not nil, as the request's JSON body.
func (c *apiClient) sendJSON(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base.String()+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method != http.MethodGet && method != http.MethodHead {
		req.Header.Set(server.RequestHeader, "1")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &unreachableError{base: c.base.Redacted(), err: err}
	}
	defer resp.Body.Close()
	return decodeAnswer(resp, path, out)
}

// unreachablePrefix starts the error for a request that never reached
// slipway serve.
const unreachablePrefix = "slipway serve isn't reachable at "

// unreachableError is a request that never reached slipway serve: nothing
// listens at base, or something else answered below HTTP.
type unreachableError struct {
	base string
	err  error
}

func (e *unreachableError) Error() string { return unreachablePrefix + e.base + ": " + e.err.Error() }
func (e *unreachableError) Unwrap() error { return e.err }

func decodeAnswer(resp *http.Response, path string, out any) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 == 2 {
		if out == nil {
			return nil
		}
		return json.Unmarshal(raw, out)
	}
	var e server.ErrorResponse
	msg := strings.TrimSpace(string(raw))
	if json.Unmarshal(raw, &e) == nil && e.Error != "" {
		msg = e.Error
	} else if resp.StatusCode == http.StatusNotFound {
		msg = "this is not slipway serve's API"
	}
	return &statusError{path: path, status: resp.StatusCode, msg: msg}
}

// statusError is an answer from the API that is not a 2xx.
type statusError struct {
	path   string
	status int
	msg    string
}

func (e *statusError) Error() string { return fmt.Sprintf("%s: %d: %s", e.path, e.status, e.msg) }

// uploadBuild streams the app, its meta and the log's tail to the server
// as one multipart body, without holding the app in memory.
func (c *apiClient) uploadBuild(ctx context.Context, project, platform, artifact, logPath string, meta builds.Meta) (server.UploadResponse, error) {
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		pw.CloseWithError(writeBuildParts(mw, artifact, logPath, meta))
	}()
	q := url.Values{"project": {project}, "platform": {platform}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base.String()+"/api/builds?"+q.Encode(), pr)
	if err != nil {
		pr.Close()
		return server.UploadResponse{}, err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set(server.RequestHeader, "1")
	// No client timeout: a 2 GiB upload takes as long as it takes, and ^C
	// cancels ctx.
	resp, err := (&http.Client{Transport: c.http.Transport}).Do(req)
	if err != nil {
		pr.Close()
		return server.UploadResponse{}, fmt.Errorf("upload: %w", err)
	}
	defer resp.Body.Close()
	var up server.UploadResponse
	if err := decodeAnswer(resp, "upload", &up); err != nil {
		return server.UploadResponse{}, err
	}
	return up, nil
}

func writeBuildParts(mw *multipart.Writer, artifact, logPath string, meta builds.Meta) error {
	mj, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	if err := mw.WriteField("meta", string(mj)); err != nil {
		return err
	}
	f, err := os.Open(artifact)
	if err != nil {
		return err
	}
	defer f.Close()
	fw, err := mw.CreateFormFile("file", filepath.Base(artifact))
	if err != nil {
		return err
	}
	if _, err := io.Copy(fw, f); err != nil {
		return err
	}
	if logPath != "" {
		lf, err := os.Open(logPath)
		if err != nil {
			return err
		}
		defer lf.Close()
		if fi, err := lf.Stat(); err == nil && fi.Size() > builds.MaxLogBytes {
			if _, err := lf.Seek(fi.Size()-builds.MaxLogBytes, io.SeekStart); err != nil {
				return err
			}
		}
		lw, err := mw.CreateFormFile("log", "build.log")
		if err != nil {
			return err
		}
		if _, err := io.Copy(lw, lf); err != nil {
			return err
		}
	}
	return mw.Close()
}

// The link check's seams, swapped by tests: how a link's host is dialed,
// where its tailnet address comes from when that dial cannot resolve it,
// and the roots its certificate is checked against (nil: the system's).
var (
	dialLink      = (&net.Dialer{Timeout: 10 * time.Second}).DialContext
	lookupTailnet = tailnet.LookupName
	linkRoots     *x509.CertPool
)

// publicClient fetches install links the way a phone does: no credential,
// and the certificate checked against the link's own name. It dials the
// link's host normally; only when that name does not resolve, as a Mac's
// own ts.net name may not, does it dial the address tailscale gives the
// name, keeping the name for TLS and the Host header.
func publicClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{RootCAs: linkRoots}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dialLink(ctx, network, addr)
		var dnsErr *net.DNSError
		if err == nil || !errors.As(err, &dnsErr) {
			return conn, err
		}
		host, port, serr := net.SplitHostPort(addr)
		if serr != nil {
			return nil, err
		}
		if _, perr := netip.ParseAddr(host); perr == nil {
			return nil, err
		}
		ip, lerr := lookupTailnet(ctx, host)
		if lerr != nil {
			return nil, fmt.Errorf("%w (and tailscale has no address for it: %v)", err, lerr)
		}
		return dialLink(ctx, network, net.JoinHostPort(ip.String(), port))
	}
	return &http.Client{Transport: tr, Timeout: 2 * time.Minute}
}

// verifyLinks fetches the page, then for iOS the manifest, and a HEAD of
// the app, through the public links. The app's link must answer with the
// size that was uploaded.
func verifyLinks(ctx context.Context, hc *http.Client, info server.BuildInfo, artifact string) error {
	fetch := func(method, link string, w io.Writer) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, link, nil)
		if err != nil {
			return nil, err
		}
		resp, err := hc.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return resp, fmt.Errorf("%s %s: %s", method, link, resp.Status)
		}
		_, err = io.Copy(w, io.LimitReader(resp.Body, 8<<20))
		return resp, err
	}
	if _, err := fetch(http.MethodGet, info.Links.Page, io.Discard); err != nil {
		return err
	}
	if info.Platform == builds.IOS {
		var manifest bytes.Buffer
		if _, err := fetch(http.MethodGet, info.Links.Manifest, &manifest); err != nil {
			return err
		}
		if err := checkManifest(manifest.Bytes(), info.Links.File); err != nil {
			return err
		}
	}
	fi, err := os.Stat(artifact)
	if err != nil {
		return err
	}
	resp, err := fetch(http.MethodHead, info.Links.File, io.Discard)
	if err != nil {
		return err
	}
	if resp.ContentLength != fi.Size() {
		return fmt.Errorf("%s answers %d bytes; %d were uploaded", info.Links.File, resp.ContentLength, fi.Size())
	}
	return nil
}

// checkManifest reads the manifest as iOS's installer does: a plist whose
// software-package asset is the IPA's link.
func checkManifest(raw []byte, ipaURL string) error {
	var m struct {
		Items []struct {
			Assets []struct {
				Kind string `plist:"kind"`
				URL  string `plist:"url"`
			} `plist:"assets"`
		} `plist:"items"`
	}
	if _, err := plist.Unmarshal(raw, &m); err != nil {
		return fmt.Errorf("manifest is not a plist: %w", err)
	}
	for _, it := range m.Items {
		for _, a := range it.Assets {
			if a.Kind == "software-package" {
				if a.URL != ipaURL {
					return fmt.Errorf("manifest points at %s, not %s", a.URL, ipaURL)
				}
				return nil
			}
		}
	}
	return errors.New("manifest has no software-package asset")
}

func copyFile(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
