package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bmcreations/slipway/internal/builds"
	"github.com/bmcreations/slipway/internal/jobs"
	"github.com/bmcreations/slipway/internal/server"
	"github.com/bmcreations/slipway/internal/tailnet"
)

func TestStampBuildNumber(t *testing.T) {
	pbx := []byte(`
		CURRENT_PROJECT_VERSION = 99;
		CURRENT_PROJECT_VERSION = 272;
		CURRENT_PROJECT_VERSION = "271";
		MARKETING_VERSION = 2026.11.3;
	`)
	for _, tc := range []struct {
		now    time.Time
		format string
		want   string
	}{
		// No leading zeros on the month or the hour.
		{time.Date(2026, 11, 22, 19, 11, 0, 0, time.Local), "", "272.1122.1911"},
		{time.Date(2026, 1, 5, 9, 3, 0, 0, time.Local), "", "272.105.903"},
		{time.Date(2026, 1, 5, 0, 0, 0, 0, time.Local), "{base}.{MMDD}", "272.105"},
	} {
		got, err := stampBuildNumber(pbx, tc.format, tc.now)
		if err != nil || got != tc.want {
			t.Errorf("stampBuildNumber(%q, %v) = %q, %v; want %q", tc.format, tc.now, got, err, tc.want)
		}
	}
	if _, err := stampBuildNumber([]byte("MARKETING_VERSION = 1;"), "", time.Now()); err == nil {
		t.Error("a project with no CURRENT_PROJECT_VERSION got a build number")
	}
}

func TestPbxprojTeam(t *testing.T) {
	for _, tc := range []struct {
		name, pbx, want string
	}{
		{"one team, many targets", "DEVELOPMENT_TEAM = QRSTU67890;\nDEVELOPMENT_TEAM = QRSTU67890;", "QRSTU67890"},
		{"quoted, empty and inherited values", "DEVELOPMENT_TEAM = \"\";\nDEVELOPMENT_TEAM = \"$(inherited)\";\nDEVELOPMENT_TEAM = \"ABCDE12345\";", "ABCDE12345"},
		{"sdk condition", "\"DEVELOPMENT_TEAM[sdk=iphoneos*]\" = ABCDE12345;", "ABCDE12345"},
		{"two teams", "DEVELOPMENT_TEAM = ABCDE12345;\nDEVELOPMENT_TEAM = ZYXWV98765;", ""},
		{"none", "CURRENT_PROJECT_VERSION = 272;\nDEVELOPMENT_TEAM = \"\";", ""},
		{"not a team ID", "DEVELOPMENT_TEAM = abc;", ""},
	} {
		got, err := pbxprojTeam([]byte(tc.pbx))
		if tc.want == "" {
			if err == nil {
				t.Errorf("%s: got %q, want an error", tc.name, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("%s: got %q, %v; want %q", tc.name, got, err, tc.want)
		}
	}
	_, err := pbxprojTeam([]byte("DEVELOPMENT_TEAM = ABCDE12345;\nDEVELOPMENT_TEAM = ZYXWV98765;"))
	if err == nil || !strings.Contains(err.Error(), "ABCDE12345, ZYXWV98765") {
		t.Errorf("two teams: %v, want both named", err)
	}
}

// A team read from the project file is what {team} expands to, before any
// step runs.
func TestIOSTeamFromPbxproj(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "App.xcodeproj"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "App.xcodeproj", "project.pbxproj"), []byte("DEVELOPMENT_TEAM = ABCDE12345;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	logf, err := os.Create(filepath.Join(t.TempDir(), "build.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer logf.Close()
	var stderr bytes.Buffer
	r := &buildRun{
		cfg: builds.RepoConfig{Version: 1, Name: "example", IOS: &builds.IOSRecipe{
			Team:     builds.Team{From: "pbxproj", Path: "App.xcodeproj/project.pbxproj"},
			PreSteps: [][]string{{"sh", "-c", `printf %s "$1" > team.txt`, "sh", "{team}"}},
			Steps:    [][]string{{"false"}},
			App:      "App.app",
		}},
		configDir: dir, log: logf, stderr: &stderr, work: t.TempDir(), now: time.Now(),
	}
	if _, _, err := r.ios(context.Background()); err == nil {
		t.Fatal("a failing step passed")
	}
	got, err := os.ReadFile(filepath.Join(dir, "team.txt"))
	if err != nil || string(got) != "ABCDE12345" {
		t.Fatalf("{team} expanded to %q, %v; want ABCDE12345", got, err)
	}
	if !strings.Contains(stderr.String(), "team ABCDE12345, from App.xcodeproj/project.pbxproj") {
		t.Errorf("stderr doesn't say where the team came from:\n%s", stderr.String())
	}
	// An unreadable project file stops the build before any step runs.
	r.cfg.IOS.Team.Path = "Missing.xcodeproj/project.pbxproj"
	os.Remove(filepath.Join(dir, "team.txt"))
	if _, _, err := r.ios(context.Background()); err == nil || !strings.Contains(err.Error(), "team:") {
		t.Fatalf("missing project file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "team.txt")); err == nil {
		t.Error("a step ran after the team couldn't be read")
	}
}

func TestExpand(t *testing.T) {
	vars := map[string]string{"{configuration}": "Release", "{team}": ""}
	got, err := expand("CONFIG={configuration}", vars)
	if err != nil || got != "CONFIG=Release" {
		t.Errorf("expand = %q, %v", got, err)
	}
	// A recipe with no team must not pass an empty DEVELOPMENT_TEAM.
	if _, err := expand("DEVELOPMENT_TEAM={team}", vars); err == nil {
		t.Error("an unset placeholder expanded to nothing")
	}
}

func TestParseInterspersed(t *testing.T) {
	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	conf := fs.String("configuration", "", "")
	verbose := fs.Bool("v", false, "")
	pos, err := parseInterspersed(fs, []string{"-v", "ios", "-configuration", "Release"})
	if err != nil || !reflect.DeepEqual(pos, []string{"ios"}) || *conf != "Release" || !*verbose {
		t.Fatalf("pos %v, configuration %q, v %v, err %v", pos, *conf, *verbose, err)
	}
}

func TestParseBuildFlags(t *testing.T) {
	o, err := parseBuildFlags([]string{"android", "-json", "-o", "out.apk", "-server", "http://127.0.0.1:1", "-no-verify", "-C", "app"}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	want := buildOptions{platform: "android", json: true, out: "out.apk", server: "http://127.0.0.1:1", noVerify: true, dir: "app"}
	if o != want {
		t.Errorf("parsed %+v, want %+v", o, want)
	}
	if o, err := parseBuildFlags(nil, io.Discard); err != nil || o.platform != "" {
		t.Errorf("no platform: %+v, %v", o, err)
	}
	for _, args := range [][]string{
		{"ios", "android"},
		{"windows"},
		{"-C", "a", "-config", "a/.slipway.json"},
		{"-bogus"},
	} {
		if _, err := parseBuildFlags(args, io.Discard); !errors.As(err, new(usageError)) {
			t.Errorf("%v: err %v, want a usage error", args, err)
		}
	}
}

func TestResolveServer(t *testing.T) {
	const flagV, fileV, envV = "http://127.0.0.1:1", "http://127.0.0.1:2", "http://127.0.0.1:3"
	for _, tc := range []struct{ flag, file, env, want string }{
		{flagV, fileV, envV, flagV},
		{"", fileV, envV, fileV},
		{"", "", envV, envV},
		{"", "", "", builds.DefaultServer},
	} {
		if got := resolveServer(tc.flag, tc.file, tc.env); got != tc.want {
			t.Errorf("resolveServer(%q, %q, %q) = %q, want %q", tc.flag, tc.file, tc.env, got, tc.want)
		}
	}
}

func TestCheckServer(t *testing.T) {
	for _, ok := range []string{
		"http://127.0.0.1:18470", "http://127.0.0.1:18470/", "http://localhost:18470", "http://[::1]:18470",
		"https://mac.example.ts.net:18470",
	} {
		if _, err := checkServer(ok); err != nil {
			t.Errorf("checkServer(%q): %v", ok, err)
		}
	}
	for _, bad := range []string{
		"http://mac.example.ts.net:18470", "http://192.0.2.1:18470", "ftp://127.0.0.1:1", "127.0.0.1:18470",
		"http://127.0.0.1:18470/api", "http://user@127.0.0.1:18470", "https://",
	} {
		if _, err := checkServer(bad); err == nil {
			t.Errorf("checkServer(%q): no error", bad)
		}
	}
}

func TestPickPlatform(t *testing.T) {
	both := builds.RepoConfig{Name: "app", IOS: &builds.IOSRecipe{}, Android: &builds.AndroidRecipe{}}
	ios := builds.RepoConfig{Name: "app", IOS: &builds.IOSRecipe{}}
	if p, err := pickPlatform(ios, ".slipway.json", ""); err != nil || p != builds.IOS {
		t.Errorf("one recipe: %q, %v", p, err)
	}
	if _, err := pickPlatform(both, ".slipway.json", ""); err == nil {
		t.Error("two recipes and no platform named: no error")
	}
	if p, err := pickPlatform(both, ".slipway.json", "android"); err != nil || p != builds.Android {
		t.Errorf("named android: %q, %v", p, err)
	}
	if _, err := pickPlatform(ios, ".slipway.json", "android"); err == nil {
		t.Error("named a platform with no recipe: no error")
	}
}

// writeRepo makes an app repository: a .git directory, so the config
// search stops there, and a .slipway.json at its root.
func writeRepo(t *testing.T, cfg string) string {
	t.Helper()
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, builds.ConfigFile), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	return repo
}

func TestFindConfigFromASubdirectory(t *testing.T) {
	repo := writeRepo(t, `{"version": 1, "name": "example", "android": {"steps": [["true"]], "apk": "app.apk"}}`)
	sub := filepath.Join(repo, "app", "src")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(repo, builds.ConfigFile)
	same := func(got string) bool {
		a, _ := filepath.EvalSymlinks(got)
		b, _ := filepath.EvalSymlinks(want)
		return a == b
	}
	if p, cfg, err := findConfig(buildOptions{dir: sub}); err != nil || !same(p) || cfg.Name != "example" {
		t.Errorf("-C %s: %q, %v", sub, p, err)
	}
	t.Chdir(sub)
	if p, _, err := findConfig(buildOptions{}); err != nil || !same(p) {
		t.Errorf("from the current directory: %q, %v", p, err)
	}
	// -config is taken relative to the current directory, and comes back
	// absolute: the recipe's paths resolve against its directory.
	if p, _, err := findConfig(buildOptions{configPath: "../../" + builds.ConfigFile}); err != nil || !filepath.IsAbs(p) || !same(p) {
		t.Errorf("-config relative: %q, %v", p, err)
	}
	t.Chdir(t.TempDir())
	if _, _, err := findConfig(buildOptions{}); err == nil {
		t.Error("no .slipway.json anywhere: no error")
	}
}

func TestParseProductPath(t *testing.T) {
	out := []byte(`[
		{"target": "Core", "buildSettings": {"WRAPPER_EXTENSION": "framework", "TARGET_BUILD_DIR": "/d/fw", "WRAPPER_NAME": "Core.framework"}},
		{"target": "App", "buildSettings": {"WRAPPER_EXTENSION": "app", "TARGET_BUILD_DIR": "/d/Debug-iphoneos", "WRAPPER_NAME": "Example.app"}}
	]`)
	got, err := parseProductPath(out)
	if err != nil || got != "/d/Debug-iphoneos/Example.app" {
		t.Fatalf("parseProductPath = %q, %v", got, err)
	}
	if _, err := parseProductPath([]byte(`[{"buildSettings": {"WRAPPER_EXTENSION": "framework"}}]`)); err == nil {
		t.Error("no .app target: no error")
	}
}

func profileXML(devices []string, allDevices, taskAllow bool, expires string) []byte {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict>`)
	b.WriteString(`<key>Name</key><string>Team Profile</string>`)
	b.WriteString(`<key>TeamIdentifier</key><array><string>ABCDE12345</string></array>`)
	if devices != nil {
		b.WriteString(`<key>ProvisionedDevices</key><array>`)
		for _, d := range devices {
			b.WriteString("<string>" + d + "</string>")
		}
		b.WriteString(`</array>`)
	}
	if allDevices {
		b.WriteString(`<key>ProvisionsAllDevices</key><true/>`)
	}
	b.WriteString(`<key>ExpirationDate</key><date>` + expires + `</date>`)
	b.WriteString(`<key>Entitlements</key><dict><key>get-task-allow</key>`)
	if taskAllow {
		b.WriteString(`<true/>`)
	} else {
		b.WriteString(`<false/>`)
	}
	b.WriteString(`</dict></dict></plist>`)
	return []byte(b.String())
}

func TestParseProfile(t *testing.T) {
	now := time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC)
	later := "2027-06-01T00:00:00Z"
	for _, tc := range []struct {
		name     string
		profile  []byte
		wantKind string
	}{
		{"development", profileXML([]string{"a", "b"}, false, true, later), "development"},
		{"ad-hoc", profileXML([]string{"a"}, false, false, later), "ad-hoc"},
		{"enterprise", profileXML(nil, true, false, later), "enterprise"},
	} {
		sg, err := parseProfile(tc.profile, now)
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		if sg.Kind != tc.wantKind || sg.Team != "ABCDE12345" || sg.ProfileExpires != "2027-06-01" || sg.ProfileName != "Team Profile" {
			t.Errorf("%s: %+v", tc.name, sg)
		}
	}
	if sg, _ := parseProfile(profileXML([]string{"a", "b"}, false, true, later), now); sg == nil || sg.ProvisionedDevices != 2 {
		t.Errorf("provisioned devices: %+v", sg)
	}
	if _, err := parseProfile(profileXML(nil, false, false, later), now); err == nil || !strings.Contains(err.Error(), "TestFlight") {
		t.Errorf("App Store profile: %v", err)
	}
	if _, err := parseProfile(profileXML([]string{"a"}, false, true, "2026-01-01T00:00:00Z"), now); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Errorf("expired profile: %v", err)
	}
}

func TestParseBadging(t *testing.T) {
	out := []byte(`package: name='com.example.app' versionCode='42' versionName='1.2.3' platformBuildVersionName='15' compileSdkVersion='35'
sdkVersion:'26'
targetSdkVersion:'35'
application-label:'Example'
application-label-en:'Example EN'
application: label='Example' icon='res/mipmap/ic_launcher.png'
application-debuggable
`)
	m, err := parseBadging(out)
	if err != nil {
		t.Fatal(err)
	}
	if m.BundleID != "com.example.app" || m.BuildNumber != "42" || m.Version != "1.2.3" || m.Name != "Example" || m.Signing.Kind != "debug" || m.Configuration != "debug" {
		t.Fatalf("parseBadging = %+v %+v", m, m.Signing)
	}
	m, err = parseBadging([]byte("package: name='x.y' versionCode='1' versionName='1'\n"))
	if err != nil || m.Signing.Kind != "release" {
		t.Fatalf("release apk: %+v, %v", m, err)
	}
	if _, err := parseBadging([]byte("sdkVersion:'26'\n")); err == nil {
		t.Error("no package line: no error")
	}
}

func TestCheckBundleID(t *testing.T) {
	for _, want := range []string{"", "built", "com.example.app"} {
		if err := checkBundleID(want, "com.example.app"); err != nil {
			t.Errorf("checkBundleID(%q): %v", want, err)
		}
	}
	if err := checkBundleID("com.example.other", "com.example.app"); err == nil {
		t.Error("a different bundle ID: no error")
	}
}

func TestBuildSummary(t *testing.T) {
	b := builds.Build{Project: "example", Platform: builds.IOS, Meta: builds.Meta{
		Version: "1.4.0", BuildNumber: "272.1122.1958",
		Configuration: "Debug", Commit: "3f9c2a1b", Branch: "main", Dirty: true,
		Signing: &builds.Signing{Kind: "development", ProvisionedDevices: 12},
	}}
	want := "example, ios, 1.4.0 (272.1122.1958), Debug, development, 12 provisioned devices, main @ 3f9c2a1b (uncommitted changes)"
	if got := buildSummary(b); got != want {
		t.Errorf("buildSummary =\n  %s\nwant\n  %s", got, want)
	}
	if got := buildSummary(builds.Build{Project: "example", Platform: builds.Android}); got != "example, android" {
		t.Errorf("bare build: %q", got)
	}
}

func TestCheckManifest(t *testing.T) {
	const ipa = "https://mac.example.ts.net:18471/i/k/app.ipa"
	manifest := func(kind, u string) []byte {
		return []byte(`<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>items</key><array><dict>` +
			`<key>assets</key><array><dict><key>kind</key><string>` + kind + `</string><key>url</key><string>` + u + `</string></dict></array>` +
			`</dict></array></dict></plist>`)
	}
	if err := checkManifest(manifest("software-package", ipa), ipa); err != nil {
		t.Errorf("good manifest: %v", err)
	}
	if err := checkManifest(manifest("software-package", "https://other.example/app.ipa"), ipa); err == nil {
		t.Error("manifest pointing elsewhere: no error")
	}
	if err := checkManifest(manifest("display-image", ipa), ipa); err == nil {
		t.Error("manifest with no software-package: no error")
	}
	if err := checkManifest([]byte("<html>"), ipa); err == nil {
		t.Error("not a plist: no error")
	}
}

// TestPackageIPA packages a .app the way `slipway build` does and reads the
// archive back. A ditto call without --keepParent puts the .app at the
// archive's root, which the installer refuses.
func TestPackageIPA(t *testing.T) {
	if _, err := exec.LookPath("ditto"); err != nil {
		t.Skip("ditto is macOS only")
	}
	app := filepath.Join(t.TempDir(), "Foo.app")
	if err := os.MkdirAll(filepath.Join(app, "Frameworks"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"Info.plist": "<plist/>", "Foo": "binary", "Frameworks/x": "fw"} {
		if err := os.WriteFile(filepath.Join(app, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// An extended attribute is what ditto would write as a ._ file.
	_ = exec.Command("xattr", "-w", "com.example.test", "1", filepath.Join(app, "Foo")).Run()

	ipa, err := packageIPA(context.Background(), app, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.OpenReader(ipa)
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
		if !strings.HasPrefix(f.Name, "Payload/Foo.app/") && f.Name != "Payload/" {
			t.Errorf("entry %s is outside Payload/Foo.app/", f.Name)
		}
		if strings.Contains(f.Name, "._") {
			t.Errorf("AppleDouble entry %s", f.Name)
		}
	}
	if !strings.Contains(strings.Join(names, " "), "Payload/Foo.app/Info.plist") {
		t.Errorf("no Payload/Foo.app/Info.plist in %v", names)
	}
}

func TestWriteBuildPartsSendsTheLogsTail(t *testing.T) {
	dir := t.TempDir()
	app := filepath.Join(dir, "app.ipa")
	if err := os.WriteFile(app, []byte("the app"), 0o644); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(dir, "build.log")
	long := bytes.Repeat([]byte("x"), int(builds.MaxLogBytes))
	if err := os.WriteFile(logPath, append(append([]byte("HEAD\n"), long...), "\nTAIL"...), 0o644); err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	meta := builds.Meta{BundleID: "com.example.app", Version: "1.0"}
	if err := writeBuildParts(mw, app, logPath, meta); err != nil {
		t.Fatal(err)
	}
	mr := multipart.NewReader(&body, mw.Boundary())
	parts := map[string][]byte{}
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(p)
		parts[p.FormName()] = b
	}
	var got builds.Meta
	if err := json.Unmarshal(parts["meta"], &got); err != nil || got.BundleID != "com.example.app" {
		t.Errorf("meta part %s: %v", parts["meta"], err)
	}
	if string(parts["file"]) != "the app" {
		t.Errorf("file part %q", parts["file"])
	}
	lg := parts["log"]
	if int64(len(lg)) != builds.MaxLogBytes || !bytes.HasSuffix(lg, []byte("TAIL")) || bytes.HasPrefix(lg, []byte("HEAD")) {
		t.Errorf("log part: %d bytes, want the last %d", len(lg), builds.MaxLogBytes)
	}
}

func writeTestIPA(t *testing.T, path string) {
	t.Helper()
	writeZip(t, path, "Payload/Foo.app/Info.plist", "Payload/Foo.app/Foo")
}

func writeTestAPK(t *testing.T, path string) {
	t.Helper()
	writeZip(t, path, "AndroidManifest.xml", "classes.dex")
}

func writeZip(t *testing.T, path string, names ...string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	for _, name := range names {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(w, name)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()
}

// testTailnetName is where the test stack's install links point. The
// stack's resolver says it does not exist, so every link check goes
// through the tailnet fallback, as it would on a Mac that cannot resolve
// its own ts.net name.
const testTailnetName = "mac.example.ts.net"

// stack is slipway serve's real handlers: the API on loopback plain http,
// the install links over TLS on testTailnetName.
type stack struct {
	api, pub *httptest.Server
	mu       sync.Mutex
	writes   []string // "METHOD path header" for each API request but GET and HEAD
	sawCred  bool     // an install link was fetched with a credential
	lookups  int      // tailnet lookups the link check made
}

func (s *stack) apiURL() string { return s.api.URL }

// startStack is a slipway serve on httptest servers. Its job API builds
// projects, each with the built slipway binary.
func startStack(t *testing.T, projects ...string) *stack {
	t.Helper()
	dir := t.TempDir()
	builder := &jobs.ExecBuilder{KillGrace: 2 * time.Second}
	if len(projects) > 0 {
		builder.Exe = slipwayBinary(t)
	}
	runner, err := jobs.New(jobs.Config{
		Projects: projects, LogDir: filepath.Join(dir, "jobs"), WorktreeDir: filepath.Join(dir, "worktrees"),
		Builder: builder, Logf: func(string, ...any) {},
	})
	if err != nil {
		t.Fatal(err)
	}
	certPath, keyPath := writeCert(t, dir)
	pair, err := tls.LoadX509KeyPair(certPath, keyPath)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes, err := os.ReadFile(certPath)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pemBytes) {
		t.Fatal("cert did not parse")
	}
	st := &stack{}

	var open http.Handler
	st.pub = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			st.mu.Lock()
			st.sawCred = true
			st.mu.Unlock()
		}
		open.ServeHTTP(w, r)
	}))
	st.pub.TLS = &tls.Config{Certificates: []tls.Certificate{pair}}
	st.pub.StartTLS()
	t.Cleanup(st.pub.Close)
	pubPort := st.pub.Listener.Addr().(*net.TCPAddr).Port

	store, err := builds.NewStore(filepath.Join(dir, "builds"))
	if err != nil {
		t.Fatal(err)
	}
	keys, err := builds.NewProjectKeys(filepath.Join(dir, "keys.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv, err := server.New(server.Config{
		Store: store, Keys: keys, StatusDir: filepath.Join(dir, "status"),
		PublicBase: "https://" + net.JoinHostPort(testTailnetName, strconv.Itoa(pubPort)),
		Keep:       builds.DefaultKeep, MaxUpload: builds.DefaultMaxUploadBytes,
		Jobs: runner, Logf: func(string, ...any) {},
	})
	if err != nil {
		t.Fatal(err)
	}
	open = srv.OpenHandler()

	// APIHandler answers only its own loopback host and port, so the port
	// has to be known before the handler is made.
	st.api = httptest.NewUnstartedServer(nil)
	apiHandler := srv.APIHandler(st.api.Listener.Addr().(*net.TCPAddr).Port)
	st.api.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			st.mu.Lock()
			st.writes = append(st.writes, r.Method+" "+r.URL.Path+" "+r.Header.Get(server.RequestHeader))
			st.mu.Unlock()
		}
		apiHandler.ServeHTTP(w, r)
	})
	builder.Server = "http://" + st.api.Listener.Addr().String()
	st.api.Start()
	t.Cleanup(st.api.Close)
	// Before the API closes: Close waits for requests in flight, and a
	// job's wait or event stream ends when its runner does.
	t.Cleanup(runner.Shutdown)

	oldDial, oldLookup, oldRoots := dialLink, lookupTailnet, linkRoots
	t.Cleanup(func() { dialLink, lookupTailnet, linkRoots = oldDial, oldLookup, oldRoots })
	linkRoots = roots
	dialLink = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if host, _, _ := net.SplitHostPort(addr); host == testTailnetName {
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	lookupTailnet = func(_ context.Context, host string) (netip.Addr, error) {
		st.mu.Lock()
		st.lookups++
		st.mu.Unlock()
		if host == testTailnetName {
			return netip.MustParseAddr("127.0.0.1"), nil
		}
		return netip.Addr{}, tailnet.ErrNoName
	}
	return st
}

// TestUploadBuildAndVerifyLinks runs the upload and the link check against
// the real server: the CLI's multipart body must be one the handler takes,
// and the links it answers must open with no credential.
func TestUploadBuildAndVerifyLinks(t *testing.T) {
	st := startStack(t)
	dir := t.TempDir()
	base, _ := url.Parse(st.apiURL())
	c := newAPIClient(base)
	ipa := filepath.Join(dir, "app.ipa")
	writeTestIPA(t, ipa)
	logPath := filepath.Join(dir, "build.log")
	os.WriteFile(logPath, []byte("** BUILD SUCCEEDED **\n"), 0o644)
	meta := builds.Meta{
		BundleID: "com.example.app", Name: "Foo", Version: "1.0", BuildNumber: "7",
		Signing: &builds.Signing{Kind: "development"},
	}
	ctx := context.Background()
	up, err := c.uploadBuild(ctx, "foo", builds.IOS, ipa, logPath, meta)
	if err != nil {
		t.Fatal(err)
	}
	if up.Project != "foo" || up.BundleID != "com.example.app" || !up.HasLog || up.Links.Manifest == "" {
		t.Fatalf("upload answered %+v", up)
	}
	if !strings.HasPrefix(up.Links.Page, "https://"+testTailnetName+":") {
		t.Fatalf("page link %q is not on the public origin", up.Links.Page)
	}
	if err := verifyLinks(ctx, publicClient(), up.BuildInfo, ipa); err != nil {
		t.Fatalf("verifyLinks: %v", err)
	}
	if st.sawCred {
		t.Error("verifyLinks sent a credential to an install link; a phone sends none")
	}
	if st.lookups == 0 {
		t.Error("the link's name did not resolve, but the check never asked tailscale")
	}
	if want := []string{"POST /api/builds 1"}; !reflect.DeepEqual(st.writes, want) {
		t.Errorf("API writes %q, want %q", st.writes, want)
	}

	// A different file under the same name must fail the size check.
	other := filepath.Join(dir, "other.ipa")
	writeTestIPA(t, other)
	f, _ := os.OpenFile(other, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("trailing")
	f.Close()
	if err := verifyLinks(ctx, publicClient(), up.BuildInfo, other); err == nil || !strings.Contains(err.Error(), "were uploaded") {
		t.Errorf("verifyLinks against a different file: %v", err)
	}

	// A link whose certificate the client does not trust fails: there is
	// no skipping verification.
	linkRoots = x509.NewCertPool()
	if err := verifyLinks(ctx, publicClient(), up.BuildInfo, ipa); err == nil {
		t.Error("verifyLinks trusted a certificate outside its roots")
	}
}

// The tailnet lookup is only for a name the resolver cannot find: any
// other dial failure is reported as it is.
func TestPublicClientAsksTailscaleOnlyForAnUnresolvedName(t *testing.T) {
	oldDial, oldLookup := dialLink, lookupTailnet
	t.Cleanup(func() { dialLink, lookupTailnet = oldDial, oldLookup })
	var asked []string
	lookupTailnet = func(_ context.Context, host string) (netip.Addr, error) {
		asked = append(asked, host)
		return netip.Addr{}, tailnet.ErrNoName
	}
	refused := errors.New("connection refused")
	dialLink = func(context.Context, string, string) (net.Conn, error) { return nil, refused }
	_, err := publicClient().Get("https://" + testTailnetName + ":1/")
	if !errors.Is(err, refused) || len(asked) != 0 {
		t.Errorf("refused dial: err %v, tailscale asked about %v", err, asked)
	}
	dialLink = func(_ context.Context, _, addr string) (net.Conn, error) {
		host, _, _ := net.SplitHostPort(addr)
		return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
	}
	_, err = publicClient().Get("https://" + testTailnetName + ":1/")
	if err == nil || !reflect.DeepEqual(asked, []string{testTailnetName}) || !strings.Contains(err.Error(), "tailscale has no address") {
		t.Errorf("unresolved name: err %v, tailscale asked about %v", err, asked)
	}
	asked = nil
	_, _ = publicClient().Get("https://192.0.2.1:1/")
	if len(asked) != 0 {
		t.Errorf("an IP address went to tailscale: %v", asked)
	}
}

func TestUploadBuildRefusalCarriesTheServersReason(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ct, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if ct != "multipart/form-data" || params["boundary"] == "" {
			t.Errorf("content type %q", r.Header.Get("Content-Type"))
		}
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		io.WriteString(w, `{"error":"no Payload/<name>.app/Info.plist in the IPA"}`)
	}))
	defer ts.Close()
	base, _ := url.Parse(ts.URL)
	ipa := filepath.Join(t.TempDir(), "app.ipa")
	os.WriteFile(ipa, []byte("zip"), 0o644)
	_, err := newAPIClient(base).uploadBuild(context.Background(), "foo", builds.IOS, ipa, "", builds.Meta{})
	if err == nil || !strings.Contains(err.Error(), "422") || !strings.Contains(err.Error(), "Payload/<name>.app") {
		t.Fatalf("err = %v", err)
	}
}

// fakeSDK is an Android SDK whose aapt2 prints badging for a debug build
// of com.example.app.
func fakeSDK(t *testing.T) string {
	t.Helper()
	sdk := t.TempDir()
	dir := filepath.Join(sdk, "build-tools", "36.0.0")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" +
		"echo \"package: name='com.example.app' versionCode='7' versionName='1.0'\"\n" +
		"echo \"application-label:'Example'\"\n" +
		"echo application-debuggable\n"
	if err := os.WriteFile(filepath.Join(dir, "aapt2"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return sdk
}

// androidRepo is an app repository whose recipe copies a prebuilt APK
// into place: a build with no toolchain behind it.
func androidRepo(t *testing.T, steps string) string {
	t.Helper()
	repo := writeRepo(t, `{"version": 1, "name": "example", "android": {"dir": "app", "steps": `+steps+`, "apk": "build/*.apk", "bundleId": "com.example.app"}}`)
	if err := os.MkdirAll(filepath.Join(repo, "app", "build"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestAPK(t, filepath.Join(repo, "app", "prebuilt.apk"))
	return repo
}

const copyAPK = `[["cp", "prebuilt.apk", "build/app-debug.apk"]]`

// TestBuildAndroidEndToEnd runs `slipway build` as the CLI does, from a
// subdirectory of the repository, against the real server.
func TestBuildAndroidEndToEnd(t *testing.T) {
	st := startStack(t)
	t.Setenv("ANDROID_HOME", fakeSDK(t))
	t.Setenv("SLIPWAY_SERVER", "")
	repo := androidRepo(t, copyAPK)
	sub := filepath.Join(repo, "app", "build")
	out := filepath.Join(t.TempDir(), "handed-off.apk")

	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"build", "-C", sub, "-server", st.apiURL(), "-json", "-o", out}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, stderr.String())
	}

	// stdout is exactly one JSON object.
	dec := json.NewDecoder(bytes.NewReader(stdout.Bytes()))
	var res map[string]any
	if err := dec.Decode(&res); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, stdout.String())
	}
	if rest, _ := io.ReadAll(dec.Buffered()); strings.TrimSpace(string(rest)) != "" || dec.More() {
		t.Fatalf("stdout has more than one object:\n%s", stdout.String())
	}
	links, _ := res["links"].(map[string]any)
	if res["project"] != "example" || res["platform"] != "android" || res["bundleId"] != "com.example.app" ||
		links == nil || links["page"] == "" || links["file"] == "" {
		t.Fatalf("result %s", stdout.String())
	}
	if _, ok := res["pruned"]; !ok {
		t.Errorf("result has no pruned: %s", stdout.String())
	}
	var projects server.BuildProjectsResponse
	if err := newAPIClient(mustParse(t, st.apiURL())).get(context.Background(), "/api/builds/projects", &projects); err != nil {
		t.Fatal(err)
	}
	if len(projects.Projects) != 1 || res["projectLink"] != projects.Projects[0].Link || projects.Projects[0].Link == "" {
		t.Errorf("projectLink %v, want the project's link %+v", res["projectLink"], projects.Projects)
	}
	if !strings.Contains(stderr.String(), "==> upload") || !strings.Contains(stderr.String(), "==> fetch") {
		t.Errorf("no progress on stderr:\n%s", stderr.String())
	}

	// -o handed off the file that was uploaded.
	want, _ := os.ReadFile(filepath.Join(repo, "app", "prebuilt.apk"))
	if got, err := os.ReadFile(out); err != nil || !bytes.Equal(got, want) {
		t.Errorf("-o: %d bytes, %v; want the %d-byte APK", len(got), err, len(want))
	}
	if st.sawCred {
		t.Error("the link check sent a credential")
	}

	// Without -json: the lines a person reads, no install line for an APK.
	stdout.Reset()
	stderr.Reset()
	if code := run(context.Background(), []string{"build", "android", "-C", sub, "-server", st.apiURL()}, &stdout, &stderr); code != 0 {
		t.Fatalf("second build: exit %d\n%s", code, stderr.String())
	}
	lines := strings.Split(strings.TrimRight(stdout.String(), "\n"), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "OK https://"+testTailnetName+":") ||
		// The summary ends with the commit when git finds a repository,
		// as it does under a hook that sets GIT_DIR.
		!strings.HasPrefix(lines[1], "  example, android, 1.0 (7), debug, debug") ||
		lines[2] != "  latest example build, always: "+projects.Projects[0].Link {
		t.Errorf("stdout:\n%s", stdout.String())
	}
	for _, w := range st.writes {
		if !strings.HasSuffix(w, " 1") {
			t.Errorf("API write without %s: %s", server.RequestHeader, w)
		}
	}
	if len(st.writes) != 2 {
		t.Errorf("API writes %q, want two uploads", st.writes)
	}
}

func mustParse(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// A server that is not running fails before the build starts.
func TestBuildAsksTheServerFirst(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := "http://" + ln.Addr().String()
	ln.Close()
	repo := androidRepo(t, `[["cp", "prebuilt.apk", "build/marker.apk"]]`)
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"build", "-C", repo, "-server", dead}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "slipway serve isn't reachable at "+dead) {
		t.Errorf("exit %d: %s", code, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(repo, "app", "build", "marker.apk")); err == nil {
		t.Error("the build ran before the server answered")
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout: %q", stdout.String())
	}
}

// A failed step keeps its log where it outlives the run, and shows its end.
func TestBuildFailureKeepsTheLog(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"projects": [], "publicBase": "https://`+testTailnetName+`:1"}`)
	}))
	defer ts.Close()
	repo := androidRepo(t, `[["sh", "-c", "echo the step broke; exit 3"]]`)
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"build", "-C", repo, "-server", ts.URL}, &stdout, &stderr)
	if code != 1 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	kept, _ := filepath.Glob(filepath.Join(tmp, "slipway-build-example-android-*.log"))
	if len(kept) != 1 || !strings.Contains(stderr.String(), "(log: "+kept[0]+")") {
		t.Fatalf("kept logs %v; stderr:\n%s", kept, stderr.String())
	}
	if b, _ := os.ReadFile(kept[0]); !strings.Contains(string(b), "the step broke") {
		t.Errorf("kept log: %q", b)
	}
	if !strings.Contains(stderr.String(), "the step broke") {
		t.Errorf("stderr does not show the log's end:\n%s", stderr.String())
	}
	if work, _ := filepath.Glob(filepath.Join(tmp, "slipway-build-*")); len(work) != 1 {
		t.Errorf("left behind %v", work)
	}
}

func TestBuildRefusesIOSFlagsForAndroid(t *testing.T) {
	repo := androidRepo(t, copyAPK)
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"build", "-C", repo, "-configuration", "Release", "-server", "http://127.0.0.1:1"}, &stdout, &stderr)
	if code != 2 || !strings.Contains(stderr.String(), "-configuration is for iOS") {
		t.Errorf("exit %d: %s", code, stderr.String())
	}
	stderr.Reset()
	code = run(context.Background(), []string{"build", "ios", "-C", repo, "-server", "http://127.0.0.1:1"}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "no ios recipe") {
		t.Errorf("ios on an android-only repo: exit %d: %s", code, stderr.String())
	}
	stderr.Reset()
	code = run(context.Background(), []string{"build", "-C", repo, "-server", "http://" + testTailnetName + ":18470"}, &stdout, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "plain http is only for a loopback") {
		t.Errorf("plain http to another machine: exit %d: %s", code, stderr.String())
	}
}
