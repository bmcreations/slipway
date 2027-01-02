package builds

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
)

// Status limits, per source.
const (
	MaxStatusBytes = 256 << 10
	MaxStatusItems = 200
)

// DefaultStatusSource is the source name ReadStatus gives its single file.
// slipway serve passes no single file, and PUT /api/status refuses the name.
const DefaultStatusSource = "default"

// StatusFile is one writer's status: status/<source>.json, or status.json.
// Nothing in it is specific to any tool: a CI job, a T3 thread or jq can
// write it.
type StatusFile struct {
	Version int          `json:"version"`
	Source  string       `json:"source,omitempty"`
	Updated time.Time    `json:"updated,omitempty"`
	Items   []StatusItem `json:"items"`
}

// StatusItem is one line in the status panel.
type StatusItem struct {
	ID string `json:"id"`
	// Kind is free text shown as a label: pr, thread, board, ci, note.
	Kind string `json:"kind,omitempty"`
	// State is queued, running, waiting, passed, failed or done; anything
	// else is shown neutral.
	State   string    `json:"state,omitempty"`
	Title   string    `json:"title"`
	Detail  string    `json:"detail,omitempty"`
	URL     string    `json:"url,omitempty"`
	Project string    `json:"project,omitempty"`
	Build   string    `json:"build,omitempty"`
	Updated time.Time `json:"updated,omitempty"`
}

// StatusError is a source that could not be read.
type StatusError struct {
	Source string `json:"source"`
	Error  string `json:"error"`
}

var sourceName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// ValidSource reports whether name can be a status source: it is a file
// name in the status directory.
func ValidSource(name string) bool {
	return sourceName.MatchString(name) && !strings.Contains(name, "..") && !strings.HasSuffix(name, ".")
}

// ParseStatus reads one source's JSON and checks it.
func ParseStatus(raw []byte, source string) (StatusFile, error) {
	var f StatusFile
	if len(raw) > MaxStatusBytes {
		return f, fmt.Errorf("over %d bytes", MaxStatusBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return StatusFile{}, err
	}
	if err := f.validate(source); err != nil {
		return StatusFile{}, err
	}
	f.Source = source
	return f, nil
}

func (f StatusFile) validate(source string) error {
	if f.Version != 1 {
		return fmt.Errorf("version %d: only 1 is understood", f.Version)
	}
	if f.Source != "" && f.Source != source {
		return fmt.Errorf("source %q does not match the file's name %q", f.Source, source)
	}
	if len(f.Items) > MaxStatusItems {
		return fmt.Errorf("%d items; at most %d", len(f.Items), MaxStatusItems)
	}
	seen := map[string]bool{}
	for i, it := range f.Items {
		if it.ID == "" || len(it.ID) > 100 {
			return fmt.Errorf("items[%d].id: 1 to 100 characters", i)
		}
		if seen[it.ID] {
			return fmt.Errorf("items[%d].id %q: used twice", i, it.ID)
		}
		seen[it.ID] = true
		if it.Title == "" {
			return fmt.Errorf("items[%d].title is required", i)
		}
		for field, v := range map[string]string{"kind": it.Kind, "state": it.State, "title": it.Title, "detail": it.Detail, "project": it.Project, "build": it.Build} {
			if len(v) > 300 || strings.IndexFunc(v, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
				return fmt.Errorf("items[%d].%s: at most 300 printable characters", i, field)
			}
		}
		if it.URL != "" {
			u, err := url.Parse(it.URL)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || len(it.URL) > 2000 {
				return fmt.Errorf("items[%d].url: an http or https URL, at most 2000 characters", i)
			}
		}
	}
	return nil
}

// ReadStatus reads every source in dir (<source>.json) and the single file,
// if either exists. A source that fails to read or parse is left out and
// named in the errors.
func ReadStatus(dir, single string) ([]StatusFile, []StatusError) {
	var files []StatusFile
	var errs []StatusError
	read := func(path, source string) {
		raw, err := readCapped(path)
		if errors.Is(err, os.ErrNotExist) {
			return
		}
		if err == nil {
			var f StatusFile
			if f, err = ParseStatus(raw, source); err == nil {
				files = append(files, f)
				return
			}
		}
		errs = append(errs, StatusError{Source: source, Error: err.Error()})
	}
	if single != "" {
		read(single, DefaultStatusSource)
	}
	if dir != "" {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			name, ok := strings.CutSuffix(e.Name(), ".json")
			if !ok || e.IsDir() || !ValidSource(name) || name == DefaultStatusSource {
				continue
			}
			read(filepath.Join(dir, e.Name()), name)
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Source < files[j].Source })
	return files, errs
}

func readCapped(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, MaxStatusBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxStatusBytes {
		return nil, fmt.Errorf("over %d bytes", MaxStatusBytes)
	}
	return raw, nil
}

// WriteStatus replaces source's file in dir, atomically.
func WriteStatus(dir string, f StatusFile) error {
	if !ValidSource(f.Source) || f.Source == DefaultStatusSource {
		return fmt.Errorf("source %q: want lowercase letters, digits, dots, dashes or underscores, and not %q", f.Source, DefaultStatusSource)
	}
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(filepath.Join(dir, f.Source+".json"), raw)
}

// DeleteStatus removes source's file. Removing one that is not there is
// not an error.
func DeleteStatus(dir, source string) error {
	if !ValidSource(source) || source == DefaultStatusSource {
		return fmt.Errorf("source %q: not one slipway writes", source)
	}
	err := os.Remove(filepath.Join(dir, source+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
