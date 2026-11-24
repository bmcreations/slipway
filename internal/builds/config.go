// Package builds stores the app builds that `slipway build` uploads, gives
// each one an install link, and reads .slipway.json, the file in an app's
// repository that says how the app is built.
package builds

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/bmcreations/slipway/internal/board"
)

// ConfigFile is the name `slipway build` looks for in a repository.
const ConfigFile = ".slipway.json"

// DefaultKeep is how many builds a project keeps per platform when the
// server is not told otherwise. Pinned builds are not counted.
const DefaultKeep = 10

// DefaultMaxUploadBytes bounds one uploaded IPA or APK.
const DefaultMaxUploadBytes int64 = 2 << 30

// MaxLogBytes bounds an upload's build log. `slipway build` sends the tail
// of a longer one, and the server refuses more.
const MaxLogBytes int64 = 4 << 20

// DefaultServer is where `slipway serve` listens for the API unless told
// otherwise.
const DefaultServer = "http://127.0.0.1:18470"

// Platforms a build can be for.
const (
	IOS     = "ios"
	Android = "android"
)

// RepoConfig is .slipway.json. `slipway build` and `slipway board mirror`
// read it, in the caller's shell, with the same trust as a Makefile in the
// same repository: the server never sees the commands it names.
type RepoConfig struct {
	Version int `json:"version"`
	// Name is the project: a path segment in install links and a directory
	// in the store.
	Name  string `json:"name"`
	Label string `json:"label,omitempty"`
	// Server is the slipway API to upload to. Empty: SLIPWAY_SERVER, then
	// DefaultServer.
	Server  string         `json:"server,omitempty"`
	IOS     *IOSRecipe     `json:"ios,omitempty"`
	Android *AndroidRecipe `json:"android,omitempty"`
	// Board is the repository's channel on the team board, and whether
	// `slipway board mirror` copies its tasks to GitHub issues. Nil: no
	// mirror.
	Board *BoardConfig `json:"board,omitempty"`
}

// BoardConfig names the repository's board channel. It names no board,
// no other channel and no person: the file can be public.
type BoardConfig struct {
	Channel string        `json:"channel"`
	Mirror  *MirrorConfig `json:"mirror,omitempty"`
}

// MirrorConfig says where the channel's tasks are copied. To is "github",
// the only target so far; Repo is owner/name; Kinds maps a task's kind label
// to the GitHub label its issue gets, and a kind not listed is not copied.
type MirrorConfig struct {
	To    string            `json:"to"`
	Repo  string            `json:"repo"`
	Kinds map[string]string `json:"kinds,omitempty"`
}

// DefaultMirrorKinds is what Kinds means when it is left out.
var DefaultMirrorKinds = map[string]string{"bug": "bug", "feature": "enhancement"}

// KindLabels is Kinds, or DefaultMirrorKinds when it is left out.
func (m *MirrorConfig) KindLabels() map[string]string {
	if m.Kinds == nil {
		return DefaultMirrorKinds
	}
	return m.Kinds
}

// IOSRecipe builds a device IPA. With Steps, they run and App names the
// product. Without, slipway runs xcodebuild itself with Scheme and Project or
// Workspace.
type IOSRecipe struct {
	// Dir is where commands run, relative to the config file. Empty: the
	// config file's directory.
	Dir           string       `json:"dir,omitempty"`
	Scheme        string       `json:"scheme,omitempty"`
	Team          Team         `json:"team,omitzero"`
	Configuration string       `json:"configuration,omitempty"`
	Project       string       `json:"project,omitempty"`
	Workspace     string       `json:"workspace,omitempty"`
	BuildNumber   *BuildNumber `json:"buildNumber,omitempty"`
	PreSteps      [][]string   `json:"preSteps,omitempty"`
	Steps         [][]string   `json:"steps,omitempty"`
	App           string       `json:"app,omitempty"`
	// BundleID is "built" (or empty) to take the built app's, or a literal
	// the build must match.
	BundleID                 string `json:"bundleId,omitempty"`
	AllowProvisioningUpdates bool   `json:"allowProvisioningUpdates,omitempty"`
}

// AndroidRecipe builds an APK: Steps run in Dir and APK is a glob, relative
// to Dir, that must match exactly one file afterwards.
type AndroidRecipe struct {
	Dir      string     `json:"dir,omitempty"`
	PreSteps [][]string `json:"preSteps,omitempty"`
	Steps    [][]string `json:"steps"`
	APK      string     `json:"apk"`
	BundleID string     `json:"bundleId,omitempty"`
}

// Team is the team the app is signed by. In JSON it is either a team ID
// ("ABCDE12345"), or {"from": "pbxproj", "path": ...} to take the one
// DEVELOPMENT_TEAM that project file names, read when a build starts.
type Team struct {
	ID   string
	From string
	Path string
}

// UnmarshalJSON takes a team ID string or the from/path object. Unknown
// fields in the object are refused, as they are in the rest of the file.
func (t *Team) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) > 0 && b[0] == '"' {
		*t = Team{}
		return json.Unmarshal(b, &t.ID)
	}
	if len(b) == 0 || b[0] != '{' {
		return errors.New(`team: want a team ID, or {"from": "pbxproj", "path": ...}`)
	}
	var o struct {
		From string `json:"from"`
		Path string `json:"path"`
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&o); err != nil {
		return fmt.Errorf("team: %w", err)
	}
	if o.From == "" {
		return errors.New("team.from is required")
	}
	*t = Team{From: o.From, Path: o.Path}
	return nil
}

// MarshalJSON writes the form UnmarshalJSON reads.
func (t Team) MarshalJSON() ([]byte, error) {
	if t.From == "" {
		return json.Marshal(t.ID)
	}
	return json.Marshal(struct {
		From string `json:"from"`
		Path string `json:"path"`
	}{t.From, t.Path})
}

func (t Team) validate() error {
	if t.From == "" {
		if t.ID != "" && !ValidTeamID(t.ID) {
			return fmt.Errorf("team %q: want a 10-character team ID", t.ID)
		}
		return nil
	}
	if t.From != "pbxproj" {
		return fmt.Errorf("team.from %q: only pbxproj is understood", t.From)
	}
	if t.Path == "" {
		return errors.New("team.path is required")
	}
	return nil
}

// ValidTeamID reports whether id has the shape of an Apple team ID.
func ValidTeamID(id string) bool { return teamID.MatchString(id) }

// BuildNumber stamps a fresh build number on each build. From "pbxproj"
// takes the highest CURRENT_PROJECT_VERSION in Path as {base}.
type BuildNumber struct {
	From   string `json:"from"`
	Path   string `json:"path"`
	Format string `json:"format,omitempty"`
}

// DefaultBuildNumberFormat stamps base.MMDD.HHMM, so each build installs
// over the one before it.
const DefaultBuildNumberFormat = "{base}.{MMDD}.{HHMM}"

var (
	projectName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)
	teamID      = regexp.MustCompile(`^[A-Z0-9]{10}$`)
	placeholder = regexp.MustCompile(`\{[^}]*\}`)
	configName  = regexp.MustCompile(`^[A-Za-z0-9 _-]{1,40}$`)
	buildFormat = regexp.MustCompile(`^[0-9.{}A-Za-z]+$`)
)

// ValidProjectName reports whether name can be a project: it is a path
// segment in links and a directory name in the store.
func ValidProjectName(name string) bool { return projectName.MatchString(name) }

// LoadRepoConfig reads and checks a .slipway.json. Unknown fields are
// refused, so a typo fails instead of building the wrong thing.
func LoadRepoConfig(path string) (RepoConfig, error) {
	var c RepoConfig
	fh, err := os.Open(path)
	if err != nil {
		return c, err
	}
	defer fh.Close()
	dec := json.NewDecoder(io.LimitReader(fh, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return RepoConfig{}, fmt.Errorf("%s: %w", path, err)
	}
	if err := c.Validate(); err != nil {
		return RepoConfig{}, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// FindRepoConfig walks up from dir to the first directory holding
// ConfigFile, stopping at a repository root (a directory holding .git).
func FindRepoConfig(dir string) (string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	for {
		p := filepath.Join(dir, ConfigFile)
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", fmt.Errorf("no %s here or above it, up to the repository root", ConfigFile)
}

// Platforms lists the platforms the config has a recipe for.
func (c RepoConfig) Platforms() []string {
	var out []string
	if c.IOS != nil {
		out = append(out, IOS)
	}
	if c.Android != nil {
		out = append(out, Android)
	}
	return out
}

// Validate checks the config without running anything.
func (c RepoConfig) Validate() error {
	if c.Version != 1 {
		return fmt.Errorf("version %d: only 1 is understood", c.Version)
	}
	if !ValidProjectName(c.Name) {
		return fmt.Errorf("name %q: want lowercase letters, digits and dashes, at most 40", c.Name)
	}
	if len(c.Label) > 80 {
		return errors.New("label is over 80 characters")
	}
	if c.Server != "" && !strings.HasPrefix(c.Server, "http://") && !strings.HasPrefix(c.Server, "https://") {
		return fmt.Errorf("server %q: want an http or https URL", c.Server)
	}
	if c.IOS == nil && c.Android == nil && c.Board == nil {
		return errors.New("has neither ios nor android, nor a board")
	}
	if c.Board != nil {
		if err := c.Board.validate(); err != nil {
			return fmt.Errorf("board: %w", err)
		}
	}
	if c.IOS != nil {
		if err := c.IOS.validate(); err != nil {
			return fmt.Errorf("ios: %w", err)
		}
	}
	if c.Android != nil {
		if err := c.Android.validate(); err != nil {
			return fmt.Errorf("android: %w", err)
		}
	}
	return nil
}

var (
	// githubRepo is owner/name as GitHub allows them.
	githubRepo = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})/[A-Za-z0-9._-]{1,100}$`)
	kindName   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	// githubLabel is a label name gh passes on as one: no comma, which gh
	// splits on, and no leading dash.
	githubLabel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._:/-]{0,49}$`)
)

// ValidGitHubRepo reports whether s is owner/name.
func ValidGitHubRepo(s string) bool {
	if !githubRepo.MatchString(s) {
		return false
	}
	name := s[strings.Index(s, "/")+1:]
	return name != "." && name != ".."
}

func (b *BoardConfig) validate() error {
	// `vercel board read` takes a message ID or number where a channel
	// goes, so a channel that looks like one is refused.
	if !board.ValidChannel(b.Channel) || strings.HasPrefix(b.Channel, "msg_") || strings.Trim(b.Channel, "0123456789") == "" {
		return fmt.Errorf("channel %q: want a channel path such as app or team/app", b.Channel)
	}
	m := b.Mirror
	if m == nil {
		return nil
	}
	if m.To != "github" {
		return fmt.Errorf("mirror.to %q: not supported yet; only github is", m.To)
	}
	if !ValidGitHubRepo(m.Repo) {
		return fmt.Errorf("mirror.repo %q: want owner/name", m.Repo)
	}
	if m.Kinds != nil && len(m.Kinds) == 0 {
		return errors.New("mirror.kinds is empty, so nothing would be copied; leave it out for bug and feature")
	}
	for kind, label := range m.Kinds {
		if !kindName.MatchString(kind) {
			return fmt.Errorf("mirror.kinds: %q is not a kind label", kind)
		}
		if !githubLabel.MatchString(label) {
			return fmt.Errorf("mirror.kinds[%q]: %q is not a GitHub label slipway passes on (no comma, at most 50 characters)", kind, label)
		}
	}
	return nil
}

// iosPlaceholders are what an iOS step or app path may name.
var iosPlaceholders = map[string]bool{
	"{configuration}": true, "{derivedData}": true, "{buildNumber}": true, "{scheme}": true, "{team}": true,
}

func checkDir(dir string) error {
	if dir != "" && filepath.IsAbs(dir) {
		return fmt.Errorf("dir %q: want a path relative to %s", dir, ConfigFile)
	}
	return nil
}

func (r *IOSRecipe) validate() error {
	if err := checkDir(r.Dir); err != nil {
		return err
	}
	if err := r.Team.validate(); err != nil {
		return err
	}
	if r.Configuration != "" && !configName.MatchString(r.Configuration) {
		return fmt.Errorf("configuration %q: want letters, digits, spaces, dashes or underscores", r.Configuration)
	}
	if err := checkSteps("preSteps", r.PreSteps, iosPlaceholders); err != nil {
		return err
	}
	if err := checkSteps("steps", r.Steps, iosPlaceholders); err != nil {
		return err
	}
	if len(r.Steps) > 0 {
		if r.App == "" {
			return errors.New("app is required with steps: the path of the built .app")
		}
	} else {
		if r.Scheme == "" {
			return errors.New("scheme is required without steps")
		}
		if (r.Project == "") == (r.Workspace == "") {
			return errors.New("without steps, set exactly one of project and workspace")
		}
		if r.App != "" {
			return errors.New("app is only read with steps; without them slipway asks xcodebuild where the product is")
		}
	}
	if r.App != "" {
		if err := checkPlaceholders("app", r.App, iosPlaceholders); err != nil {
			return err
		}
	}
	if bn := r.BuildNumber; bn != nil {
		if bn.From != "pbxproj" {
			return fmt.Errorf("buildNumber.from %q: only pbxproj is understood", bn.From)
		}
		if bn.Path == "" {
			return errors.New("buildNumber.path is required")
		}
		f := bn.Format
		if f == "" {
			f = DefaultBuildNumberFormat
		}
		if err := checkPlaceholders("buildNumber.format", f, map[string]bool{"{base}": true, "{MMDD}": true, "{HHMM}": true}); err != nil {
			return err
		}
		if !buildFormat.MatchString(f) {
			return fmt.Errorf("buildNumber.format %q: a build number is digits and dots", f)
		}
	}
	return nil
}

func (r *AndroidRecipe) validate() error {
	if err := checkDir(r.Dir); err != nil {
		return err
	}
	if len(r.Steps) == 0 {
		return errors.New("steps is required")
	}
	if err := checkSteps("preSteps", r.PreSteps, nil); err != nil {
		return err
	}
	if err := checkSteps("steps", r.Steps, nil); err != nil {
		return err
	}
	if r.APK == "" {
		return errors.New("apk is required: a glob for the built APK")
	}
	if _, err := filepath.Match(r.APK, ""); err != nil {
		return fmt.Errorf("apk %q: %w", r.APK, err)
	}
	return nil
}

func checkSteps(field string, steps [][]string, allowed map[string]bool) error {
	for i, argv := range steps {
		if len(argv) == 0 || argv[0] == "" {
			return fmt.Errorf("%s[%d]: empty command", field, i)
		}
		for _, a := range argv {
			if err := checkPlaceholders(fmt.Sprintf("%s[%d]", field, i), a, allowed); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkPlaceholders(field, s string, allowed map[string]bool) error {
	for _, ph := range placeholder.FindAllString(s, -1) {
		if !allowed[ph] {
			return fmt.Errorf("%s: unknown placeholder %s", field, ph)
		}
	}
	return nil
}

// ExpandHome turns a leading ~/ into the user's home directory.
func ExpandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}
