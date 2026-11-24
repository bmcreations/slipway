package builds

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"encoding/xml"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// zipOf builds a zip holding the named (empty) files.
func zipOf(t *testing.T, names ...string) []byte {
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

func commit(t *testing.T, s *Store, project, platform string, body []byte, meta Meta, keep int, now time.Time) (Build, []string, error) {
	t.Helper()
	u, err := s.NewUpload()
	if err != nil {
		t.Fatal(err)
	}
	defer u.Abort()
	if err := u.WriteApp(bytes.NewReader(body)); err != nil {
		return Build{}, nil, err
	}
	return s.Commit(u, project, platform, meta, keep, now)
}

var iosMeta = Meta{Commit: "6dc6277b", Branch: "main", BundleID: "com.example.app", Version: "1.4", BuildNumber: "272.1122.2158"}

func validRepoConfig() RepoConfig {
	return RepoConfig{
		Version: 1, Name: "example",
		IOS: &IOSRecipe{Team: Team{ID: "ABCDE12345"},
			Steps:       [][]string{{"./scripts/build.sh", "-configuration", "{configuration}", "CURRENT_PROJECT_VERSION={buildNumber}"}},
			App:         "{derivedData}/Build/Products/{configuration}-iphoneos/Example.app",
			BuildNumber: &BuildNumber{From: "pbxproj", Path: "Example.xcodeproj/project.pbxproj"}},
		Android: &AndroidRecipe{Dir: "android", Steps: [][]string{{"./gradlew", "assembleDebug"}}, APK: "app/build/outputs/apk/debug/*.apk"},
	}
}

func TestLoadRepoConfig(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, ConfigFile)
	if err := os.WriteFile(p, []byte(`{"version":1,"name":"example","android":{"steps":[["./gradlew","assembleDebug"]],"apk":"*.apk"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := LoadRepoConfig(p)
	if err != nil {
		t.Fatalf("a 0644 config in a checkout must load: %v", err)
	}
	if got := c.Platforms(); len(got) != 1 || got[0] != Android {
		t.Fatalf("platforms %v", got)
	}
	if err := os.WriteFile(p, []byte(`{"version":1,"name":"example","andriod":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRepoConfig(p); err == nil || !strings.Contains(err.Error(), "andriod") {
		t.Fatalf("misspelt field: err = %v, want it named", err)
	}
}

func TestTeamJSON(t *testing.T) {
	p := filepath.Join(t.TempDir(), ConfigFile)
	load := func(team string) (RepoConfig, error) {
		t.Helper()
		body := `{"version":1,"name":"example","ios":{"team":` + team + `,"scheme":"App","project":"App.xcodeproj"}}`
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return LoadRepoConfig(p)
	}
	for team, want := range map[string]Team{
		`"ABCDE12345"`: {ID: "ABCDE12345"},
		`{"from":"pbxproj","path":"App.xcodeproj/project.pbxproj"}`: {From: "pbxproj", Path: "App.xcodeproj/project.pbxproj"},
	} {
		c, err := load(team)
		if err != nil || c.IOS.Team != want {
			t.Errorf("team %s: got %+v, %v; want %+v", team, c.IOS.Team, err, want)
			continue
		}
		// It writes back the form it read.
		b, err := json.Marshal(c.IOS.Team)
		if err != nil || strings.ReplaceAll(team, " ", "") != string(b) {
			t.Errorf("team %s marshals to %s, %v", team, b, err)
		}
	}
	for _, team := range []string{
		`null`, `12`, `["ABCDE12345"]`, `{}`,
		`{"path":"App.xcodeproj/project.pbxproj"}`,
		`{"from":"pbxproj"}`,
		`{"from":"xcconfig","path":"a.xcconfig"}`,
		`{"from":"pbxproj","path":"App.xcodeproj/project.pbxproj","id":"ABCDE12345"}`,
	} {
		if c, err := load(team); err == nil {
			t.Errorf("team %s: accepted as %+v", team, c.IOS.Team)
		}
	}
	// No team at all is still fine: the project's own signing applies.
	if err := os.WriteFile(p, []byte(`{"version":1,"name":"example","ios":{"scheme":"App","project":"App.xcodeproj"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if c, err := LoadRepoConfig(p); err != nil || c.IOS.Team != (Team{}) {
		t.Errorf("no team: %+v, %v", c.IOS.Team, err)
	}
}

func TestFindRepoConfig(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	deep := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := FindRepoConfig(deep); err == nil {
		t.Fatal("found a config that isn't there")
	}
	want := filepath.Join(root, ConfigFile)
	if err := os.WriteFile(want, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := FindRepoConfig(deep)
	if err != nil || got != want {
		t.Fatalf("FindRepoConfig = %q, %v; want %q", got, err, want)
	}
	// It stops at the repository root and does not read a parent's config.
	inner := filepath.Join(root, "sub")
	if err := os.MkdirAll(filepath.Join(inner, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := FindRepoConfig(inner); err == nil {
		t.Fatal("walked past a repository root")
	}
}

func TestRepoConfigValidate(t *testing.T) {
	if err := validRepoConfig().Validate(); err != nil {
		t.Fatalf("valid config refused: %v", err)
	}
	cases := map[string]func(c *RepoConfig){
		"bad name":            func(c *RepoConfig) { c.Name = "Example App" },
		"no version":          func(c *RepoConfig) { c.Version = 0 },
		"unknown placeholder": func(c *RepoConfig) { c.IOS.Steps[0] = []string{"make", "{home}"} },
		"steps without app":   func(c *RepoConfig) { c.IOS.App = "" },
		"bad team":            func(c *RepoConfig) { c.IOS.Team = Team{ID: "abc"} },
		"team from xcconfig":  func(c *RepoConfig) { c.IOS.Team = Team{From: "xcconfig", Path: "a.xcconfig"} },
		"team with no path":   func(c *RepoConfig) { c.IOS.Team = Team{From: "pbxproj"} },
		"absolute dir":        func(c *RepoConfig) { c.Android.Dir = "/tmp/android" },
		"bad server":          func(c *RepoConfig) { c.Server = "127.0.0.1:18470" },
		"no platform":         func(c *RepoConfig) { c.IOS, c.Android = nil, nil },
		"android no apk":      func(c *RepoConfig) { c.Android.APK = "" },
		"scheme without project": func(c *RepoConfig) {
			c.IOS.Steps = nil
			c.IOS.App = ""
			c.IOS.Scheme = "X"
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			c := validRepoConfig()
			mutate(&c)
			if err := c.Validate(); err == nil {
				t.Fatalf("%s: accepted", name)
			}
		})
	}
}

func TestBoardOnlyConfig(t *testing.T) {
	p := filepath.Join(t.TempDir(), ConfigFile)
	write := func(raw string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(raw), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"version":1,"name":"example","board":{"channel":"app","mirror":{"to":"github","repo":"acme/app"}}}`)
	c, err := LoadRepoConfig(p)
	if err != nil {
		t.Fatalf("a board-only config must load: %v", err)
	}
	if len(c.Platforms()) != 0 || c.Board.Channel != "app" || c.Board.Mirror.Repo != "acme/app" {
		t.Fatalf("config %+v", c)
	}
	if k := c.Board.Mirror.KindLabels(); len(k) != 2 || k["bug"] != "bug" || k["feature"] != "enhancement" {
		t.Fatalf("default kinds %v", k)
	}
	write(`{"version":1,"name":"example","board":{"channel":"app","mirror":{"to":"github","repo":"acme/app","kinds":{"test":"testing"}}}}`)
	if c, err = LoadRepoConfig(p); err != nil || len(c.Board.Mirror.KindLabels()) != 1 {
		t.Fatalf("kinds: %v %v", c.Board.Mirror.KindLabels(), err)
	}
	write(`{"version":1,"name":"example","board":{"channel":"app","mirorr":{}}}`)
	if _, err := LoadRepoConfig(p); err == nil || !strings.Contains(err.Error(), "mirorr") {
		t.Fatalf("misspelt field: err = %v, want it named", err)
	}
	write(`{"version":1,"name":"example","board":{"channel":"app","mirror":{"to":"gitlab","repo":"acme/app"}}}`)
	if _, err := LoadRepoConfig(p); err == nil || !strings.Contains(err.Error(), "not supported yet") {
		t.Fatalf("to gitlab: err = %v, want not supported yet", err)
	}
}

func TestBoardConfigValidate(t *testing.T) {
	valid := func() RepoConfig {
		return RepoConfig{Version: 1, Name: "example", Board: &BoardConfig{Channel: "team/app",
			Mirror: &MirrorConfig{To: "github", Repo: "acme/app.js", Kinds: map[string]string{"bug": "type: bug"}}}}
	}
	if err := valid().Validate(); err != nil {
		t.Fatalf("valid config refused: %v", err)
	}
	if c := valid(); func() error { c.Board.Mirror = nil; return c.Validate() }() != nil {
		t.Fatal("a board block with no mirror refused")
	}
	cases := map[string]func(c *RepoConfig){
		"no channel":         func(c *RepoConfig) { c.Board.Channel = "" },
		"flag channel":       func(c *RepoConfig) { c.Board.Channel = "--ensure" },
		"message id channel": func(c *RepoConfig) { c.Board.Channel = "msg_00ab_1" },
		"number channel":     func(c *RepoConfig) { c.Board.Channel = "812" },
		"upper channel":      func(c *RepoConfig) { c.Board.Channel = "App" },
		"no to":              func(c *RepoConfig) { c.Board.Mirror.To = "" },
		"no repo":            func(c *RepoConfig) { c.Board.Mirror.Repo = "" },
		"repo no owner":      func(c *RepoConfig) { c.Board.Mirror.Repo = "app" },
		"repo dot":           func(c *RepoConfig) { c.Board.Mirror.Repo = "acme/.." },
		"repo flag":          func(c *RepoConfig) { c.Board.Mirror.Repo = "-x/app" },
		"empty kinds":        func(c *RepoConfig) { c.Board.Mirror.Kinds = map[string]string{} },
		"bad kind":           func(c *RepoConfig) { c.Board.Mirror.Kinds = map[string]string{"Bug": "bug"} },
		"label with comma":   func(c *RepoConfig) { c.Board.Mirror.Kinds = map[string]string{"bug": "bug,wontfix"} },
		"label flag":         func(c *RepoConfig) { c.Board.Mirror.Kinds = map[string]string{"bug": "-x"} },
		"no board no build":  func(c *RepoConfig) { c.Board = nil },
	}
	for name, mutate := range cases {
		c := valid()
		mutate(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestKeyShape(t *testing.T) {
	a, b := NewKey(), NewKey()
	if !ValidKey(a) || !ValidKey(b) || a == b {
		t.Fatalf("keys %q %q", a, b)
	}
	if ValidKey(strings.ToUpper(a)) || ValidKey(a[:25]) || ValidKey("../../etc/passwd") {
		t.Fatal("ValidKey accepted a malformed key")
	}
	if r := Redact(a); strings.Contains(r, a[4:]) {
		t.Fatalf("Redact(%q) = %q keeps the key", a, r)
	}
}

func TestKeyFilePersistAndRekey(t *testing.T) {
	p := filepath.Join(t.TempDir(), "board.key")
	kf, err := NewKeyFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("the key file exists before a key was asked for: %v", err)
	}
	if kf.Match("") || kf.Match(NewKey()) {
		t.Fatal("a key matched before one was made")
	}
	k1, err := kf.Key()
	if err != nil || !ValidKey(k1) {
		t.Fatalf("Key() = %q %v", k1, err)
	}
	if len(k1) != len(NewKey()) {
		t.Fatalf("key %d chars, an install key is %d", len(k1), len(NewKey()))
	}
	if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode: %v %v", fi.Mode(), err)
	}
	again, err := NewKeyFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !again.Match(k1) {
		t.Fatal("the key did not survive a restart")
	}
	if k, _ := again.Key(); k != k1 {
		t.Fatalf("reloaded key %q, want %q", k, k1)
	}
	k2, err := again.Rekey()
	if err != nil || k2 == k1 || !ValidKey(k2) {
		t.Fatalf("rekey: %q %v", k2, err)
	}
	if again.Match(k1) || !again.Match(k2) || again.Match(k2[:len(k2)-1]) {
		t.Fatal("after rekey, want only the new key to match")
	}
	if third, _ := NewKeyFile(p); !third.Match(k2) {
		t.Fatal("the new key was not written")
	}
	if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode after rekey: %v %v", fi.Mode(), err)
	}
	if err := os.WriteFile(p, []byte("not a key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewKeyFile(p); err == nil {
		t.Fatal("a file that holds no key loaded")
	}
}

func TestProjectKeysPersistAndRekey(t *testing.T) {
	p := filepath.Join(t.TempDir(), "build-keys.json")
	pk, err := NewProjectKeys(p)
	if err != nil {
		t.Fatal(err)
	}
	k1, err := pk.Key("example")
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("keys file mode: %v %v", fi.Mode(), err)
	}
	again, _ := NewProjectKeys(p)
	if k, _ := again.Key("example"); k != k1 {
		t.Fatalf("reloaded key %q, want %q", k, k1)
	}
	k2, err := again.Rekey("example")
	if err != nil || k2 == k1 {
		t.Fatalf("rekey: %q %v", k2, err)
	}
	if _, ok := again.Lookup(k1); ok {
		t.Fatal("old key still found after rekey")
	}
	if name, ok := again.Lookup(k2); !ok || name != "example" {
		t.Fatalf("Lookup(new) = %q %v", name, ok)
	}
}

func TestStoreCommitPruneReload(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	ipa := zipOf(t, "Payload/", "Payload/Example.app/Info.plist", "Payload/Example.app/Example")
	t0 := time.Date(2026, 11, 22, 21, 58, 12, 0, time.UTC)
	var ids []string
	for i := 0; i < 4; i++ {
		b, _, err := commit(t, s, "example", IOS, ipa, iosMeta, 3, t0.Add(time.Duration(i)*time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, b.ID)
		if i == 0 {
			if b.ID != "20261122-215812-ios-6dc6277" {
				t.Fatalf("id %q", b.ID)
			}
			if _, err := s.SetPinned(b.ID, true); err != nil {
				t.Fatal(err)
			}
		}
	}
	got := s.List("example", IOS)
	if len(got) != 4 {
		t.Fatalf("pinned build pruned, or too few kept: %d builds", len(got))
	}
	// One more: keep 3 unpinned, so the oldest unpinned goes.
	b5, pruned, err := commit(t, s, "example", IOS, ipa, iosMeta, 3, t0.Add(10*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(pruned) != 1 || pruned[0] != ids[1] {
		t.Fatalf("pruned %v, want [%s]", pruned, ids[1])
	}
	if _, err := os.Stat(filepath.Join(dir, ids[1])); !os.IsNotExist(err) {
		t.Fatalf("pruned build's directory still there: %v", err)
	}
	fi, err := os.Stat(filepath.Join(dir, b5.ID, "meta.json"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("meta.json holds the key and must be 0600: %v %v", fi.Mode(), err)
	}
	if b, ok := s.ByKey(b5.Key); !ok || b.ID != b5.ID {
		t.Fatal("ByKey did not find the new build")
	}
	re, err := s.Rekey(b5.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.ByKey(b5.Key); ok {
		t.Fatal("old key still opens the build after rekey")
	}

	// A fresh store sees the same builds, the new key and the pin.
	s2, err := NewStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(s2.List("", "")); n != 4 {
		t.Fatalf("reloaded %d builds, want 4", n)
	}
	if b, ok := s2.ByKey(re.Key); !ok || b.ID != b5.ID {
		t.Fatal("reloaded store lost the rekeyed key")
	}
	if b, _ := s2.Get(ids[0]); !b.Pinned {
		t.Fatal("reloaded store lost the pin")
	}
}

func TestStoreRefusesBadArchives(t *testing.T) {
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	cases := map[string]struct {
		platform string
		body     []byte
		want     string
	}{
		// What ota.sh's ditto made without --keepParent: no Payload/.
		"ipa without Payload":  {IOS, zipOf(t, "Example.app/Info.plist"), "Payload"},
		"appledouble":          {IOS, zipOf(t, "Payload/X.app/Info.plist", "Payload/X.app/._Info.plist"), "AppleDouble"},
		"apk without manifest": {Android, zipOf(t, "classes.dex"), "AndroidManifest"},
		"not a zip":            {IOS, []byte("<html>nope</html>"), "not a zip"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, err := commit(t, s, "p", c.platform, c.body, iosMeta, 10, now)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want it to mention %q", err, c.want)
			}
		})
	}
	if n := len(s.List("", "")); n != 0 {
		t.Fatalf("%d builds stored from bad uploads", n)
	}
	entries, _ := os.ReadDir(s.Dir())
	if len(entries) != 0 {
		t.Fatalf("aborted uploads left %d entries", len(entries))
	}
}

func TestMetaValidate(t *testing.T) {
	if err := (Meta{}).Validate(IOS); err == nil {
		t.Fatal("iOS build without a bundle id accepted")
	}
	if err := (Meta{}).Validate(Android); err != nil {
		t.Fatalf("Android build without a package refused: %v", err)
	}
	if err := (Meta{BundleID: "a.b", Commit: "NOTHEX"}).Validate(IOS); err == nil {
		t.Fatal("non-hex commit accepted")
	}
	if err := (Meta{BundleID: "a.b", Branch: "x\ny"}).Validate(IOS); err == nil {
		t.Fatal("branch with a newline accepted")
	}
}

func TestManifestEscapes(t *testing.T) {
	m := Manifest("https://h:18456/i/k/app.ipa?a=1&b=2", "com.x", "1.0", `<Evil & "Co">`)
	var v any
	if err := xml.Unmarshal(m, &v); err != nil && !strings.Contains(err.Error(), "EOF") {
		t.Fatalf("manifest is not XML: %v", err)
	}
	if !bytes.Contains(m, []byte("&amp;b=2")) || !bytes.Contains(m, []byte("&lt;Evil &amp;")) {
		t.Fatalf("manifest did not escape:\n%s", m)
	}
}

func TestStatusParseAndRead(t *testing.T) {
	good := `{"version":1,"items":[{"id":"pr-97","kind":"pr","state":"running","title":"fix(ota)","url":"https://github.com/x/y/pull/97"}]}`
	if _, err := ParseStatus([]byte(good), "ci"); err != nil {
		t.Fatalf("good status refused: %v", err)
	}
	for name, raw := range map[string]string{
		"js url":        `{"version":1,"items":[{"id":"a","title":"t","url":"javascript:alert(1)"}]}`,
		"no title":      `{"version":1,"items":[{"id":"a"}]}`,
		"dup id":        `{"version":1,"items":[{"id":"a","title":"t"},{"id":"a","title":"u"}]}`,
		"wrong source":  `{"version":1,"source":"other","items":[]}`,
		"unknown field": `{"version":1,"items":[],"extra":1}`,
		"version 2":     `{"version":2,"items":[]}`,
	} {
		if _, err := ParseStatus([]byte(raw), "ci"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	root := t.TempDir()
	dir := filepath.Join(root, "status")
	single := filepath.Join(root, "status.json")
	if err := os.WriteFile(single, []byte(`{"version":1,"items":[{"id":"n","title":"note"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f, _ := ParseStatus([]byte(good), "ci")
	if err := WriteStatus(dir, f); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "broken.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	files, errs := ReadStatus(dir, single)
	if len(files) != 2 || files[0].Source != "ci" || files[1].Source != DefaultStatusSource {
		t.Fatalf("files %+v", files)
	}
	if len(errs) != 1 || errs[0].Source != "broken" {
		t.Fatalf("errs %+v", errs)
	}
	if err := WriteStatus(dir, StatusFile{Version: 1, Source: "../x"}); err == nil {
		t.Fatal("WriteStatus accepted a path in the source")
	}
	if err := DeleteStatus(dir, "ci"); err != nil {
		t.Fatal(err)
	}
	if files, _ := ReadStatus(dir, ""); len(files) != 0 {
		t.Fatalf("after delete: %+v", files)
	}
}

func TestWriteLogOverCapIsInvalid(t *testing.T) {
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	u, err := s.NewUpload()
	if err != nil {
		t.Fatal(err)
	}
	defer u.Abort()
	err = u.WriteLog(strings.NewReader("0123456789"), 4)
	if err == nil || !IsInvalid(err) {
		t.Fatalf("log over the cap: %v, want an invalid-upload error", err)
	}
	if err := u.WriteLog(strings.NewReader("0123"), 4); err != nil {
		t.Fatalf("log at the cap: %v", err)
	}
}
