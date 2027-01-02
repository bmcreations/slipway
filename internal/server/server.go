// Package server is slipway's HTTP side: the build API, the job API and
// the Builds page on a loopback listener, and the install links (/i/) on a TLS listener a
// phone can reach. One Server holds the store and serves both handlers.
package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/bmcreations/slipway/internal/builds"
	"github.com/bmcreations/slipway/internal/jobs"
	"github.com/bmcreations/slipway/internal/notify"
)

// Config is what a Server serves from.
type Config struct {
	Store *builds.Store
	Keys  *builds.ProjectKeys
	// StatusDir holds one status file per writer (status/<source>.json).
	StatusDir string
	// PublicBase is the https origin every link is built on, such as
	// https://mac.example.ts.net:18471. A request's Host never is.
	PublicBase             string
	ConfigError, ServerURL string
	// Keep is how many unpinned builds a project keeps per platform.
	Keep int
	// MaxUpload bounds one uploaded IPA or APK.
	MaxUpload int64
	// Jobs runs builds for /api/jobs. Nil: the routes answer 404.
	Jobs *jobs.Runner
	// Remote holds the remote build page's key, which /c/<key>/ needs.
	// Nil: /c/ answers 404.
	Remote *builds.KeyFile
	// RemoteFetch lets the remote build page run git fetch.
	RemoteFetch bool
	// Push sends Web Push and keeps the page's subscriptions. Nil: the
	// page offers no notifications.
	Push *notify.Push
	// Logf writes a log line. Nil means log.Printf.
	Logf func(format string, args ...any)
}

// Server serves the API handler and the open handler from one store.
type Server struct {
	store                  *builds.Store
	keys                   *builds.ProjectKeys
	statusDir              string
	public                 atomic.Pointer[publicState]
	configError, serverURL string
	keep                   int
	maxUpload              int64
	jobs                   *jobs.Runner
	logf                   func(string, ...any)
	openMisses             *missLimiter

	remote         *builds.KeyFile
	remoteFetch    bool
	remoteProjects []remoteProject
	push           *notify.Push

	statusMu   sync.Mutex
	statusSeen map[string]string
}

// New checks cfg and returns its Server.
func New(cfg Config) (*Server, error) {
	if cfg.Store == nil || cfg.Keys == nil {
		return nil, errors.New("server: a store and project keys are required")
	}
	base, err := PublicBase(cfg.PublicBase)
	if err != nil && cfg.PublicBase != "" {
		return nil, err
	}
	s := &Server{
		store: cfg.Store, keys: cfg.Keys, statusDir: cfg.StatusDir, configError: cfg.ConfigError, serverURL: cfg.ServerURL,
		keep: cfg.Keep, maxUpload: cfg.MaxUpload, jobs: cfg.Jobs, logf: cfg.Logf,
		openMisses: newMissLimiter(), statusSeen: map[string]string{},
		remote: cfg.Remote, remoteFetch: cfg.RemoteFetch, push: cfg.Push,
	}
	s.public.Store(&publicState{base, PublicStatus{Ready: base != "", Reason: ""}})
	if s.jobs != nil {
		s.remoteProjects = remoteProjects(s.jobs.Projects())
	}
	if s.keep <= 0 {
		s.keep = builds.DefaultKeep
	}
	if s.maxUpload <= 0 {
		s.maxUpload = builds.DefaultMaxUploadBytes
	}
	if s.logf == nil {
		s.logf = log.Printf
	}
	return s, nil
}

// PublicBase checks raw is an https origin (scheme and host, nothing
// after) and returns it without a trailing slash. iOS installs only from
// https, so there is no plain-http mode.
func PublicBase(raw string) (string, error) {
	raw = strings.TrimRight(raw, "/")
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("public URL %q: %w", raw, err)
	}
	if u.Scheme != "https" || u.Host == "" || u.Hostname() == "" {
		return "", fmt.Errorf("public URL %q: want an https origin such as https://mac.example.ts.net:18471; iOS installs only from https", raw)
	}
	if u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return "", fmt.Errorf("public URL %q: want only a scheme, a host and a port, nothing after", raw)
	}
	if _, port, err := net.SplitHostPort(u.Host); err == nil && port == "" {
		return "", fmt.Errorf("public URL %q: empty port", raw)
	}
	return u.Scheme + "://" + u.Host, nil
}

type PublicStatus struct {
	Ready  bool   `json:"ready"`
	Reason string `json:"reason"`
}

type publicState struct {
	base   string
	status PublicStatus
}

// SetPublic publishes the origin and its availability as one snapshot.
func (s *Server) SetPublic(base, reason string) {
	next := &publicState{base, PublicStatus{Ready: base != "", Reason: reason}}
	if *s.public.Swap(next) == *next {
		return
	}
	if base != "" {
		s.logf("slipway: install links on %s", base)
	} else {
		s.logf("%s", reason)
	}
}

// Base is the origin links are built on.
func (s *Server) Base() string { return s.public.Load().base }

// BuildLinks are a build's install links. None of them needs a
// credential: the key in the path is the credential (open.go).
type BuildLinks struct {
	// Page is the build's install page.
	Page string `json:"page"`
	// Install is what an Install button opens: the itms-services link for
	// an IPA, the APK itself for Android.
	Install string `json:"install"`
	// File is the IPA or APK.
	File string `json:"file"`
	// Manifest is the plist iOS's installer reads. iOS builds only.
	Manifest string `json:"manifest,omitempty"`
}

// BuildInfo is one stored build and its links.
type BuildInfo struct {
	builds.Build
	Links BuildLinks `json:"links"`
}

func (s *Server) keyLink(key string) string {
	base := s.Base()
	if base == "" {
		return ""
	}
	return base + "/i/" + key + "/"
}

func (s *Server) links(b builds.Build) BuildLinks {
	page := s.keyLink(b.Key)
	if page == "" {
		return BuildLinks{}
	}
	l := BuildLinks{Page: page, File: page + b.AppFile()}
	if b.Platform == builds.IOS {
		l.Manifest = page + "manifest.plist"
		l.Install = "itms-services://?action=download-manifest&url=" + url.QueryEscape(l.Manifest)
	} else {
		l.Install = l.File
	}
	return l
}

func (s *Server) info(b builds.Build) BuildInfo { return BuildInfo{Build: b, Links: s.links(b)} }

// ErrorResponse is every error the API answers.
type ErrorResponse struct {
	Error string `json:"error"`
}

// OKResponse is what a delete answers.
type OKResponse struct {
	OK bool `json:"ok"`
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, format string, args ...any) {
	writeJSON(w, status, ErrorResponse{Error: fmt.Sprintf(format, args...)})
}

func remoteHost(r *http.Request) string {
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return h
	}
	return r.RemoteAddr
}

// projectLabel is what a project is called: its newest build's app name,
// or nothing when no build names one.
func (s *Server) projectLabel(project string) string {
	for _, b := range s.store.List(project, "") {
		if b.Name != "" {
			return b.Name
		}
	}
	return ""
}
