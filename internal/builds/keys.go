package builds

import (
	"crypto/rand"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

// A key is the secret in an install link: 128 random bits, base32 in
// lowercase so it survives being read aloud or typed. Whoever has a build's
// link can install that build and nothing else, so the key is kept readable
// (0600) for the page to show the link again, unlike a session token.
var keyPattern = regexp.MustCompile(`^[a-z2-7]{26}$`)

var keyEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewKey returns a fresh install key.
func NewKey() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic("slipway: no entropy for an install key: " + err.Error())
	}
	return strings.ToLower(keyEncoding.EncodeToString(b))
}

// ValidKey reports whether k has a key's shape. It says nothing about
// whether the key is known.
func ValidKey(k string) bool { return keyPattern.MatchString(k) }

// Redact shortens a key for the trace and the log: enough to tell two
// apart, not enough to open either.
func Redact(k string) string {
	if len(k) <= 4 {
		return "…"
	}
	return k[:4] + "…"
}

// ProjectKeys holds each project's key, for the link that always shows its
// latest builds. They live in keys.json in the data directory, outside
// builds/, so clearing the builds does not change a link a tester bookmarked.
type ProjectKeys struct {
	path string
	mu   sync.Mutex
	keys map[string]string // project name -> key
}

// NewProjectKeys loads path, which need not exist yet.
func NewProjectKeys(path string) (*ProjectKeys, error) {
	pk := &ProjectKeys{path: path, keys: map[string]string{}}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return pk, nil
	}
	if err != nil {
		return pk, err
	}
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err != nil {
		return pk, fmt.Errorf("%s: %w", path, err)
	}
	for name, k := range m {
		if ValidProjectName(name) && ValidKey(k) {
			pk.keys[name] = k
		}
	}
	return pk, nil
}

// Key returns project's key, making one the first time it is asked for.
func (pk *ProjectKeys) Key(project string) (string, error) {
	pk.mu.Lock()
	defer pk.mu.Unlock()
	if k, ok := pk.keys[project]; ok {
		return k, nil
	}
	k := NewKey()
	pk.keys[project] = k
	if err := pk.saveLocked(); err != nil {
		delete(pk.keys, project)
		return "", err
	}
	return k, nil
}

// Rekey replaces project's key; the old link stops working.
func (pk *ProjectKeys) Rekey(project string) (string, error) {
	pk.mu.Lock()
	defer pk.mu.Unlock()
	old, had := pk.keys[project]
	k := NewKey()
	pk.keys[project] = k
	if err := pk.saveLocked(); err != nil {
		if had {
			pk.keys[project] = old
		} else {
			delete(pk.keys, project)
		}
		return "", err
	}
	return k, nil
}

// Lookup finds the project a key belongs to.
func (pk *ProjectKeys) Lookup(key string) (string, bool) {
	pk.mu.Lock()
	defer pk.mu.Unlock()
	for name, k := range pk.keys {
		if k == key {
			return name, true
		}
	}
	return "", false
}

func (pk *ProjectKeys) saveLocked() error {
	raw, err := json.MarshalIndent(pk.keys, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(pk.path, raw)
}

// writeFileAtomic writes data to path through a temp file and a rename,
// 0600, so a crash leaves the old file or the new one.
func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
