package builds

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Signing is what the uploader read from the app's provisioning profile.
// For an APK it is just the kind, debug or release.
type Signing struct {
	// Kind is development, ad-hoc, enterprise or app-store for an IPA;
	// debug or release for an APK.
	Kind               string `json:"kind,omitempty"`
	Team               string `json:"team,omitempty"`
	ProfileName        string `json:"profileName,omitempty"`
	ProvisionedDevices int    `json:"provisionedDevices,omitempty"`
	ProfileExpires     string `json:"profileExpires,omitempty"`
}

// Meta is what the uploader says about a build. The server checks its
// shape, not its truth: whoever uploads holds the token.
type Meta struct {
	Commit        string   `json:"commit,omitempty"`
	Branch        string   `json:"branch,omitempty"`
	Dirty         bool     `json:"dirty,omitempty"`
	Configuration string   `json:"configuration,omitempty"`
	BundleID      string   `json:"bundleId,omitempty"`
	Name          string   `json:"name,omitempty"`
	Version       string   `json:"version,omitempty"`
	BuildNumber   string   `json:"buildNumber,omitempty"`
	Signing       *Signing `json:"signing,omitempty"`
}

// Build is one stored build: meta.json in its directory.
type Build struct {
	ID       string    `json:"id"`
	Project  string    `json:"project"`
	Platform string    `json:"platform"`
	Created  time.Time `json:"created"`
	Meta
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	Pinned bool   `json:"pinned,omitempty"`
	HasLog bool   `json:"hasLog,omitempty"`
	// Key opens the build's install link.
	Key string `json:"key"`
}

// AppFile is the stored app's file name: app.ipa or app.apk.
func (b Build) AppFile() string {
	if b.Platform == IOS {
		return "app.ipa"
	}
	return "app.apk"
}

// Title is what a page calls the build: its name, or the project's.
func (b Build) Title() string {
	if b.Name != "" {
		return b.Name
	}
	return b.Project
}

var (
	idPattern       = regexp.MustCompile(`^[0-9]{8}-[0-9]{6}-(ios|android)-[0-9a-z]{4,7}(-[0-9]{1,3})?$`)
	commitPattern   = regexp.MustCompile(`^[0-9a-f]{4,40}$`)
	bundlePattern   = regexp.MustCompile(`^[A-Za-z0-9.-]{1,155}$`)
	packagePattern  = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*(\.[A-Za-z][A-Za-z0-9_]*)+$`)
	versionPattern  = regexp.MustCompile(`^[0-9A-Za-z.+_-]{1,40}$`)
	signingKinds    = map[string]bool{"development": true, "ad-hoc": true, "enterprise": true, "app-store": true, "debug": true, "release": true}
	errNotZip       = errors.New("not a zip: an .ipa or .apk starts with PK")
	zipMagic        = []byte("PK\x03\x04")
	uploadDirPrefix = ".upload-"
)

// ErrNoBuild is returned for an unknown build id.
var ErrNoBuild = errors.New("no such build")

// ValidID reports whether id has a build id's shape.
func ValidID(id string) bool { return idPattern.MatchString(id) }

// ValidPlatform reports whether p is ios or android.
func ValidPlatform(p string) bool { return p == IOS || p == Android }

// Validate checks the shape of what an uploader sent for platform.
func (m Meta) Validate(platform string) error {
	if m.Commit != "" && !commitPattern.MatchString(m.Commit) {
		return fmt.Errorf("commit %q: want 4 to 40 lowercase hex digits", m.Commit)
	}
	for field, v := range map[string]string{"branch": m.Branch, "name": m.Name, "configuration": m.Configuration} {
		if len(v) > 200 || strings.IndexFunc(v, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
			return fmt.Errorf("%s: at most 200 printable characters", field)
		}
	}
	for field, v := range map[string]string{"version": m.Version, "buildNumber": m.BuildNumber} {
		if v != "" && !versionPattern.MatchString(v) {
			return fmt.Errorf("%s %q: want letters, digits, dots, plus, dashes or underscores", field, v)
		}
	}
	switch platform {
	case IOS:
		if !bundlePattern.MatchString(m.BundleID) {
			return fmt.Errorf("bundleId %q: an iOS build needs its bundle identifier, for the install manifest", m.BundleID)
		}
	case Android:
		if m.BundleID != "" && !packagePattern.MatchString(m.BundleID) {
			return fmt.Errorf("bundleId %q: not an Android package name", m.BundleID)
		}
	}
	if sg := m.Signing; sg != nil {
		if sg.Kind != "" && !signingKinds[sg.Kind] {
			return fmt.Errorf("signing.kind %q: want development, ad-hoc, enterprise, app-store, debug or release", sg.Kind)
		}
		if sg.Team != "" && !teamID.MatchString(sg.Team) {
			return fmt.Errorf("signing.team %q: want a 10-character team ID", sg.Team)
		}
		if len(sg.ProfileName) > 200 || len(sg.ProfileExpires) > 40 || sg.ProvisionedDevices < 0 {
			return errors.New("signing: profileName over 200, profileExpires over 40 or a negative device count")
		}
	}
	return nil
}

// Store keeps builds in dir, one directory each:
// <id>/{meta.json, app.ipa|app.apk, build.log}.
type Store struct {
	dir    string
	mu     sync.Mutex
	builds map[string]*Build
}

// NewStore opens dir, creating it, and loads every build in it. Uploads a
// crash left half written are removed.
func NewStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &Store{dir: dir, builds: map[string]*Build{}}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, uploadDirPrefix) {
			_ = os.RemoveAll(filepath.Join(dir, name))
			continue
		}
		if !e.IsDir() || !ValidID(name) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, name, "meta.json"))
		if err != nil {
			continue
		}
		var b Build
		if json.Unmarshal(raw, &b) != nil || b.ID != name || !ValidKey(b.Key) || !ValidPlatform(b.Platform) {
			continue
		}
		s.builds[b.ID] = &b
	}
	return s, nil
}

// Dir is where the store keeps its builds.
func (s *Store) Dir() string { return s.dir }

// List returns project's builds for platform, newest first. An empty
// project or platform matches all.
func (s *Store) List(project, platform string) []Build {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Build
	for _, b := range s.builds {
		if (project == "" || b.Project == project) && (platform == "" || b.Platform == platform) {
			out = append(out, *b)
		}
	}
	sortNewest(out)
	return out
}

func sortNewest(bs []Build) {
	sort.Slice(bs, func(i, j int) bool {
		if !bs[i].Created.Equal(bs[j].Created) {
			return bs[i].Created.After(bs[j].Created)
		}
		return bs[i].ID > bs[j].ID
	})
}

// Projects names every project that has a build.
func (s *Store) Projects() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[string]bool{}
	var out []string
	for _, b := range s.builds {
		if !seen[b.Project] {
			seen[b.Project] = true
			out = append(out, b.Project)
		}
	}
	sort.Strings(out)
	return out
}

// Get returns one build.
func (s *Store) Get(id string) (Build, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.builds[id]
	if !ok {
		return Build{}, false
	}
	return *b, true
}

// ByKey finds the build a key opens.
func (s *Store) ByKey(key string) (Build, bool) {
	if !ValidKey(key) {
		return Build{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, b := range s.builds {
		if b.Key == key {
			return *b, true
		}
	}
	return Build{}, false
}

// AppPath is where b's IPA or APK is.
func (s *Store) AppPath(b Build) string { return filepath.Join(s.dir, b.ID, b.AppFile()) }

// LogPath is where b's build log is, when it has one.
func (s *Store) LogPath(b Build) string { return filepath.Join(s.dir, b.ID, "build.log") }

// Delete removes a build, its file and its key.
func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.builds[id]; !ok {
		return ErrNoBuild
	}
	delete(s.builds, id)
	return os.RemoveAll(filepath.Join(s.dir, id))
}

// SetPinned pins or unpins a build. A pinned build is never pruned.
func (s *Store) SetPinned(id string, pinned bool) (Build, error) {
	return s.update(id, func(b *Build) { b.Pinned = pinned })
}

// Rekey gives a build a new key; its old link stops working.
func (s *Store) Rekey(id string) (Build, error) {
	return s.update(id, func(b *Build) { b.Key = NewKey() })
}

func (s *Store) update(id string, change func(*Build)) (Build, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.builds[id]
	if !ok {
		return Build{}, ErrNoBuild
	}
	next := *cur
	change(&next)
	if err := s.writeMeta(next); err != nil {
		return Build{}, err
	}
	*cur = next
	return next, nil
}

func (s *Store) writeMeta(b Build) error {
	raw, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(filepath.Join(s.dir, b.ID, "meta.json"), raw)
}

// Upload is a build being received. Its files land in a directory inside
// the store, so Commit is a rename.
type Upload struct {
	dir    string
	size   int64
	sum    string
	hasApp bool
	hasLog bool
}

// NewUpload starts receiving a build.
func (s *Store) NewUpload() (*Upload, error) {
	dir, err := os.MkdirTemp(s.dir, uploadDirPrefix)
	if err != nil {
		return nil, err
	}
	return &Upload{dir: dir}, nil
}

// Abort throws an upload away. Safe after Commit, which has moved it.
func (u *Upload) Abort() { _ = os.RemoveAll(u.dir) }

// WriteApp streams the IPA or APK. It refuses a body that is not a zip
// from the first four bytes, before the rest is read.
func (u *Upload) WriteApp(r io.Reader) error {
	if u.hasApp {
		return errors.New("two app files in one upload")
	}
	head := make([]byte, len(zipMagic))
	if _, err := io.ReadFull(r, head); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
			return errNotZip
		}
		return err
	}
	if !bytes.Equal(head, zipMagic) {
		return errNotZip
	}
	f, err := os.OpenFile(filepath.Join(u.dir, "app"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.MultiReader(bytes.NewReader(head), r))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	u.size, u.sum, u.hasApp = n, hex.EncodeToString(h.Sum(nil)), true
	return nil
}

// WriteLog stores the build's log, at most max bytes. A longer log is
// refused as invalid (IsInvalid), not as a failure on this Mac.
func (u *Upload) WriteLog(r io.Reader, max int64) error {
	f, err := os.OpenFile(filepath.Join(u.dir, "build.log"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	n, err := io.Copy(f, io.LimitReader(r, max+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if n > max {
		return invalid(fmt.Errorf("log is over %d bytes; send its tail", max))
	}
	u.hasLog = true
	return nil
}

// Commit checks the uploaded app, files it as project's newest build for
// platform, and prunes that project's builds for platform to keep. It
// returns the build and the ids pruned.
func (s *Store) Commit(u *Upload, project, platform string, meta Meta, keep int, now time.Time) (Build, []string, error) {
	if !ValidProjectName(project) {
		return Build{}, nil, invalid(fmt.Errorf("project %q: want lowercase letters, digits and dashes", project))
	}
	if !ValidPlatform(platform) {
		return Build{}, nil, invalid(fmt.Errorf("platform %q: want ios or android", platform))
	}
	if !u.hasApp {
		return Build{}, nil, invalid(errors.New("no app file in the upload"))
	}
	if err := meta.Validate(platform); err != nil {
		return Build{}, nil, invalid(err)
	}
	b := Build{
		Project: project, Platform: platform, Created: now.UTC().Truncate(time.Second),
		Meta: meta, Size: u.size, SHA256: u.sum, HasLog: u.hasLog, Key: NewKey(),
	}
	if err := os.Rename(filepath.Join(u.dir, "app"), filepath.Join(u.dir, b.AppFile())); err != nil {
		return Build{}, nil, err
	}
	if err := CheckArchive(filepath.Join(u.dir, b.AppFile()), platform); err != nil {
		return Build{}, nil, invalid(err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	short := "local"
	if len(meta.Commit) >= 7 {
		short = meta.Commit[:7]
	} else if meta.Commit != "" {
		short = meta.Commit
	}
	base := b.Created.Format("20060102-150405") + "-" + platform + "-" + short
	b.ID = base
	for i := 2; s.builds[b.ID] != nil; i++ {
		if i > 999 {
			return Build{}, nil, errors.New("too many builds in one second")
		}
		b.ID = fmt.Sprintf("%s-%d", base, i)
	}
	raw, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return Build{}, nil, err
	}
	if err := WriteFileAtomic(filepath.Join(u.dir, "meta.json"), raw); err != nil {
		return Build{}, nil, err
	}
	if err := os.Rename(u.dir, filepath.Join(s.dir, b.ID)); err != nil {
		return Build{}, nil, err
	}
	s.builds[b.ID] = &b
	return b, s.pruneLocked(project, platform, keep), nil
}

// pruneLocked drops all but the newest keep unpinned builds of project for
// platform.
func (s *Store) pruneLocked(project, platform string, keep int) []string {
	if keep <= 0 {
		keep = DefaultKeep
	}
	var unpinned []Build
	for _, b := range s.builds {
		if b.Project == project && b.Platform == platform && !b.Pinned {
			unpinned = append(unpinned, *b)
		}
	}
	sortNewest(unpinned)
	var pruned []string
	for _, b := range unpinned[min(keep, len(unpinned)):] {
		delete(s.builds, b.ID)
		_ = os.RemoveAll(filepath.Join(s.dir, b.ID))
		pruned = append(pruned, b.ID)
	}
	return pruned
}

// CheckArchive opens the zip's directory and checks it holds an app the
// platform installs: Payload/<name>.app/Info.plist for iOS with no
// AppleDouble files (they make the install fail), AndroidManifest.xml at
// the root for Android. `slipway build` runs it on what it packaged, before
// uploading.
func CheckArchive(p, platform string) error {
	zr, err := zip.OpenReader(p)
	if err != nil {
		return fmt.Errorf("not a readable zip: %w", err)
	}
	defer zr.Close()
	found := false
	for _, f := range zr.File {
		name := f.Name
		switch platform {
		case IOS:
			for _, seg := range strings.Split(name, "/") {
				if strings.HasPrefix(seg, "._") || seg == "__MACOSX" {
					return fmt.Errorf("%s: AppleDouble file in the IPA; zip it with ditto --norsrc --noextattr", name)
				}
			}
			dir, file := path.Split(name)
			if file == "Info.plist" && strings.HasPrefix(dir, "Payload/") && strings.Count(dir, "/") == 2 && strings.HasSuffix(dir, ".app/") {
				found = true
			}
		case Android:
			if name == "AndroidManifest.xml" {
				found = true
			}
		}
	}
	if !found {
		if platform == IOS {
			return errors.New("no Payload/<name>.app/Info.plist in the IPA")
		}
		return errors.New("no AndroidManifest.xml in the APK")
	}
	return nil
}

// IsNotZip reports whether err is WriteApp refusing a body that is not a zip.
func IsNotZip(err error) bool { return errors.Is(err, errNotZip) }

// invalidError marks an upload refused for what it holds, not for a
// failure on this Mac: the server answers it 422, not 500.
type invalidError struct{ err error }

func (e invalidError) Error() string { return e.err.Error() }
func (e invalidError) Unwrap() error { return e.err }

func invalid(err error) error { return invalidError{err} }

// IsInvalid reports whether Commit refused the upload for its contents.
func IsInvalid(err error) bool {
	var ie invalidError
	return errors.As(err, &ie) || IsNotZip(err)
}
