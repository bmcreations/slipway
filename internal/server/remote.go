package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bmcreations/slipway/internal/builds"
	"github.com/bmcreations/slipway/internal/jobs"
	"github.com/bmcreations/slipway/internal/notify"
	"github.com/bmcreations/slipway/web"
)

// The remote build page under /c/<key>/, on the TLS listener a phone
// reaches. It is the one place off loopback that starts a build: the key
// in its path is the credential, and a wrong key is the same 404 as any
// other unknown path. Its routes are its own, narrower than the loopback
// API: a project is named by an id, never a path, and a job takes only a
// project, a ref and a platform. Writes carry RequestHeader and, when the
// browser sends them, an Origin of the public base and a Sec-Fetch-Site of
// same-origin.

// remoteProject is one project the page may build.
type remoteProject struct {
	id, path string
}

// remoteProjects gives each project the runner builds an id: its
// .slipway.json name, or, when two share one, the name and a hash of the
// path. The page and its requests use only the id.
func remoteProjects(paths []string) []remoteProject {
	seen := map[string]int{}
	out := make([]remoteProject, 0, len(paths))
	for _, p := range paths {
		name := ""
		if cfg, err := builds.LoadRepoConfig(filepath.Join(p, builds.ConfigFile)); err == nil && builds.ValidProjectName(cfg.Name) {
			name = cfg.Name
		} else {
			name = "project"
		}
		seen[name]++
		out = append(out, remoteProject{id: name, path: p})
	}
	for i, rp := range out {
		if seen[rp.id] > 1 {
			sum := sha256.Sum256([]byte(rp.path))
			out[i].id = rp.id + "-" + hex.EncodeToString(sum[:3])
		}
	}
	return out
}

// remoteOn is whether /c/ serves the page: serve keeps its key and has
// projects to build.
func (s *Server) remoteOn() bool {
	return s.remote != nil && s.jobs != nil && len(s.remoteProjects) > 0
}

func (s *Server) remoteProjectByID(id string) (remoteProject, bool) {
	for _, rp := range s.remoteProjects {
		if rp.id == id {
			return rp, true
		}
	}
	return remoteProject{}, false
}

func (s *Server) remoteProjectID(path string) string {
	for _, rp := range s.remoteProjects {
		if rp.path == path {
			return rp.id
		}
	}
	return ""
}

// RemoteProject is one project in GET api/projects.
type RemoteProject struct {
	ID string `json:"id"`
	// Name is the app's label, or its .slipway.json name.
	Name      string   `json:"name"`
	Platforms []string `json:"platforms"`
}

// RemoteProjectsResponse is GET /c/<key>/api/projects.
type RemoteProjectsResponse struct {
	Projects []RemoteProject `json:"projects"`
}

// RemoteConfigResponse is GET /c/<key>/api/config.
type RemoteConfigResponse struct {
	// Push is whether serve sends Web Push, and VAPIDKey the key a
	// subscription is made with.
	Push     bool   `json:"push"`
	VAPIDKey string `json:"vapidKey,omitempty"`
	// Fetch is whether the page may run git fetch.
	Fetch bool `json:"fetch"`
}

// RemoteBuild is a job's build, as the store keeps it now.
type RemoteBuild struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	Version     string     `json:"version,omitempty"`
	BuildNumber string     `json:"buildNumber,omitempty"`
	Platform    string     `json:"platform"`
	Branch      string     `json:"branch,omitempty"`
	Commit      string     `json:"commit,omitempty"`
	Dirty       bool       `json:"dirty,omitempty"`
	Size        int64      `json:"size"`
	Signing     string     `json:"signing,omitempty"`
	Created     time.Time  `json:"created"`
	Links       BuildLinks `json:"links"`
}

// RemoteJob is a job as the page sees it: its project by id, and its build
// when the store still keeps it.
type RemoteJob struct {
	ID             string       `json:"id"`
	State          string       `json:"state"`
	Project        string       `json:"project"`
	Name           string       `json:"name"`
	Ref            string       `json:"ref,omitempty"`
	Commit         string       `json:"commit,omitempty"`
	Platform       string       `json:"platform,omitempty"`
	Created        time.Time    `json:"created"`
	Started        *time.Time   `json:"started,omitempty"`
	Ended          *time.Time   `json:"ended,omitempty"`
	ElapsedSeconds float64      `json:"elapsedSeconds"`
	Canceling      bool         `json:"canceling,omitempty"`
	Error          string       `json:"error,omitempty"`
	LogTail        string       `json:"logTail,omitempty"`
	Build          *RemoteBuild `json:"build,omitempty"`
	// BuildKey is the build's key, kept when the store no longer has it.
	BuildKey string `json:"buildKey,omitempty"`
}

// RemoteJobsResponse is GET /c/<key>/api/jobs, newest first.
type RemoteJobsResponse struct {
	Jobs []RemoteJob `json:"jobs"`
}

// RemoteJobRequest is POST /c/<key>/api/jobs: all a phone may ask for.
type RemoteJobRequest struct {
	// Project is an id from api/projects.
	Project string `json:"project"`
	// Ref is a branch, tag or commit; empty builds the project's checkout
	// as it is.
	Ref      string `json:"ref,omitempty"`
	Platform string `json:"platform,omitempty"`
}

// maskHome writes the home directory as ~ in a log line or tail the page
// shows, so the log names fewer of the Mac's paths. The rest of the log
// reaches the page as it is.
func maskHome(s string) string {
	home, err := os.UserHomeDir()
	if err != nil || len(home) < 2 {
		return s
	}
	home = strings.TrimRight(home, "/")
	return strings.ReplaceAll(s, home+"/", "~/")
}

// remoteJob is info as the page sees it.
func (s *Server) remoteJob(info jobs.Info, withLog bool) RemoteJob {
	j := RemoteJob{
		ID: info.ID, State: info.State, Project: s.remoteProjectID(info.Project), Name: notify.AppName(info.Project),
		Ref: info.Ref, Commit: info.Commit, Platform: info.Platform, Created: info.Created,
		Started: info.Started, Ended: info.Ended, ElapsedSeconds: info.ElapsedSeconds,
		Canceling: info.Canceling, Error: info.Error,
	}
	if withLog {
		j.LogTail = maskHome(info.LogTail)
	}
	var res struct {
		Key string `json:"key"`
	}
	if len(info.Result) > 0 && json.Unmarshal(info.Result, &res) == nil && builds.ValidKey(res.Key) {
		j.BuildKey = res.Key
		if b, ok := s.store.ByKey(res.Key); ok {
			rb := &RemoteBuild{
				ID: b.ID, Name: b.Title(), Version: b.Version, BuildNumber: b.BuildNumber,
				Platform: b.Platform, Branch: b.Branch, Commit: b.Commit, Dirty: b.Dirty,
				Size: b.Size, Created: b.Created, Links: s.links(b),
			}
			if b.Signing != nil {
				rb.Signing = b.Signing.Kind
			}
			j.Build = rb
		}
	}
	return j
}

const (
	// maxRemoteBody bounds a write's body on the page's API.
	maxRemoteBody = 8 << 10
	// remoteCSP lets the page load its own script, styles, icons, manifest
	// and service worker, and talk to its own origin, and nothing else.
	remoteCSP = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; " +
		"manifest-src 'self'; worker-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
)

// remoteAssets are the page's files, by the name they are served under.
var remoteAssets = map[string]string{
	"":                     "text/html; charset=utf-8",
	"app.js":               "text/javascript; charset=utf-8",
	"remote.js":            "text/javascript; charset=utf-8",
	"remote.css":           "text/css; charset=utf-8",
	"sw.js":                "text/javascript; charset=utf-8",
	"manifest.webmanifest": "application/manifest+json",
	"icon-180.png":         "image/png",
	"icon-192.png":         "image/png",
	"icon-512.png":         "image/png",
}

// serveRemote answers everything under /c/.
func (s *Server) serveRemote(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if !s.remoteOn() || r.URL.RawPath != "" || len(p) > 256 || cleanPath(p) != p {
		openError(w, http.StatusNotFound, "Nothing here.")
		return
	}
	addr := remoteHost(r)
	if s.openMisses.Blocked(addr) {
		openError(w, http.StatusTooManyRequests, "Too many unknown links from this address. Try again in a minute.")
		return
	}
	key, sub, ok := strings.Cut(strings.TrimPrefix(p, "/c/"), "/")
	if !ok || !s.remote.Match(key) {
		s.openMisses.Miss(addr)
		s.logf("remote: %s %s from %s: 404 (unknown key)", r.Method, builds.Redact(key), addr)
		openError(w, http.StatusNotFound, "Nothing here.")
		return
	}
	if r.Method == http.MethodOptions {
		w.Header().Set("Allow", "GET, HEAD, POST, DELETE")
		writeError(w, http.StatusMethodNotAllowed, "no OPTIONS: this page grants no cross-origin requests")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		if msg := s.checkRemoteWrite(r); msg != "" {
			s.logf("remote: %s %s from %s: 403 %s", r.Method, sub, addr, msg)
			writeError(w, http.StatusForbidden, "%s", msg)
			return
		}
	}
	if strings.HasPrefix(sub, "api/") {
		s.serveRemoteAPI(w, r, strings.TrimPrefix(sub, "api/"), key)
		return
	}
	contentType, ok := remoteAssets[sub]
	if !ok {
		openError(w, http.StatusNotFound, "Nothing here.")
		return
	}
	if !allow(w, r, http.MethodGet) {
		return
	}
	name := sub
	if name == "" {
		name = "remote.html"
	}
	raw, err := web.FS.ReadFile(name)
	if err != nil {
		openError(w, http.StatusInternalServerError, "This page failed to load.")
		return
	}
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("Content-Security-Policy", remoteCSP)
	if strings.HasSuffix(name, ".png") {
		// The icons never change with the key: a day is fine.
		h.Set("Cache-Control", "private, max-age=86400")
	}
	_, _ = w.Write(raw)
}

// cleanPath is p cleaned, keeping a trailing slash.
func cleanPath(p string) string {
	if !strings.HasPrefix(p, "/c/") {
		return ""
	}
	c := filepath.ToSlash(filepath.Clean(p))
	if strings.HasSuffix(p, "/") && c != "/" {
		c += "/"
	}
	return c
}

// checkRemoteWrite answers why r may not change anything, or "".
func (s *Server) checkRemoteWrite(r *http.Request) string {
	if r.Header.Get(RequestHeader) != "1" {
		return "send the header " + RequestHeader + ": 1 with every request other than GET and HEAD"
	}
	if o := r.Header.Get("Origin"); o != "" && o != s.Base() {
		return "origin " + o + " is not this page's"
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
		return "a " + site + " request may not change anything"
	}
	return ""
}

func (s *Server) serveRemoteAPI(w http.ResponseWriter, r *http.Request, route, key string) {
	switch {
	case route == "config":
		if allow(w, r, http.MethodGet) {
			res := RemoteConfigResponse{Fetch: s.remoteFetch && s.jobs != nil}
			if s.push != nil {
				res.Push, res.VAPIDKey = true, s.push.PublicKey()
			}
			writeJSON(w, http.StatusOK, res)
		}
	case route == "projects":
		if allow(w, r, http.MethodGet) {
			res := RemoteProjectsResponse{Projects: []RemoteProject{}}
			for _, rp := range s.remoteProjects {
				pr := RemoteProject{ID: rp.id, Name: notify.AppName(rp.path), Platforms: []string{}}
				if cfg, err := builds.LoadRepoConfig(filepath.Join(rp.path, builds.ConfigFile)); err == nil {
					pr.Platforms = cfg.Platforms()
				}
				res.Projects = append(res.Projects, pr)
			}
			writeJSON(w, http.StatusOK, res)
		}
	case strings.HasPrefix(route, "projects/"):
		s.serveRemoteProject(w, r, strings.TrimPrefix(route, "projects/"))
	case route == "jobs" || strings.HasPrefix(route, "jobs/"):
		s.serveRemoteJobs(w, r, strings.TrimPrefix(strings.TrimPrefix(route, "jobs"), "/"))
	case strings.HasPrefix(route, "push/"):
		s.serveRemotePush(w, r, strings.TrimPrefix(route, "push/"), key)
	default:
		writeError(w, http.StatusNotFound, "no route")
	}
}

// serveRemoteProject is api/projects/<id>/refs and api/projects/<id>/fetch.
func (s *Server) serveRemoteProject(w http.ResponseWriter, r *http.Request, rest string) {
	id, sub, _ := strings.Cut(rest, "/")
	rp, ok := s.remoteProjectByID(id)
	if !ok || s.jobs == nil {
		writeError(w, http.StatusNotFound, "no project %q", id)
		return
	}
	switch sub {
	case "refs":
		if !allow(w, r, http.MethodGet) {
			return
		}
	case "fetch":
		if !s.remoteFetch {
			writeError(w, http.StatusNotFound, "fetch is off: start slipway serve with -remote-fetch to fetch from the page")
			return
		}
		if !allow(w, r, http.MethodPost) {
			return
		}
		if err := s.jobs.Fetch(r.Context(), rp.path); err != nil {
			s.logf("remote: fetch %s: %v", rp.id, err)
			writeError(w, http.StatusBadGateway, "git fetch failed: %v", err)
			return
		}
		s.logf("remote: fetched %s", rp.id)
	default:
		writeError(w, http.StatusNotFound, "no route")
		return
	}
	refs, err := s.jobs.Refs(r.Context(), rp.path, s.remoteFetch)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "list branches: %v", err)
		return
	}
	writeJSON(w, http.StatusOK, refs)
}

// serveRemoteJobs is api/jobs and api/jobs/<id>[/events].
func (s *Server) serveRemoteJobs(w http.ResponseWriter, r *http.Request, rest string) {
	if s.jobs == nil {
		writeError(w, http.StatusNotFound, "this server runs no build jobs")
		return
	}
	if rest == "" {
		if !allow(w, r, http.MethodGet, http.MethodPost) {
			return
		}
		if r.Method == http.MethodPost {
			s.createRemoteJob(w, r)
			return
		}
		res := RemoteJobsResponse{Jobs: []RemoteJob{}}
		for _, info := range s.jobs.List() {
			res.Jobs = append(res.Jobs, s.remoteJob(info, false))
		}
		writeJSON(w, http.StatusOK, res)
		return
	}
	id, sub, _ := strings.Cut(rest, "/")
	switch sub {
	case "":
		if !allow(w, r, http.MethodGet, http.MethodDelete) {
			return
		}
		if r.Method == http.MethodDelete {
			if _, ok := s.jobs.Cancel(id); !ok {
				noJob(w, id)
				return
			}
			s.logf("remote: cancel %s from %s", id, remoteHost(r))
		}
		info, ok := s.jobs.Get(id)
		if !ok {
			noJob(w, id)
			return
		}
		writeJSON(w, http.StatusOK, s.remoteJob(info, true))
	case "events":
		if allow(w, r, http.MethodGet) {
			s.streamJob(w, r, id, func(info jobs.Info) any { return s.remoteJob(info, false) }, maskHome)
		}
	default:
		writeError(w, http.StatusNotFound, "no route")
	}
}

func (s *Server) createRemoteJob(w http.ResponseWriter, r *http.Request) {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRemoteBody))
	dec.DisallowUnknownFields()
	var req RemoteJobRequest
	if err := dec.Decode(&req); err != nil || dec.More() {
		writeError(w, http.StatusBadRequest, "the body: want one JSON object with project and optionally ref and platform")
		return
	}
	rp, ok := s.remoteProjectByID(req.Project)
	if !ok {
		writeError(w, http.StatusForbidden, "project %q is not one this server builds", req.Project)
		return
	}
	info, err := s.jobs.Submit(jobs.Request{Project: rp.path, Ref: req.Ref, Platform: req.Platform})
	if err != nil {
		var je *jobs.Error
		if errors.As(err, &je) {
			writeError(w, je.Status, "%s", je.Msg)
			return
		}
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	s.logf("remote: job %s %s %s from %s", info.ID, info.State, rp.id, remoteHost(r))
	writeJSON(w, http.StatusAccepted, s.remoteJob(info, false))
}

// pushRequest is api/push/*'s body: PushSubscription.toJSON(), or only
// its endpoint.
type pushRequest struct {
	Endpoint       string          `json:"endpoint"`
	ExpirationTime json.RawMessage `json:"expirationTime,omitempty"`
	Keys           struct {
		P256dh string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
}

// RemotePushResponse is api/push/*'s answer.
type RemotePushResponse struct {
	Subscribed bool `json:"subscribed"`
}

// serveRemotePush is api/push/subscribe, unsubscribe and test.
func (s *Server) serveRemotePush(w http.ResponseWriter, r *http.Request, route, key string) {
	if s.push == nil {
		writeError(w, http.StatusNotFound, "this server sends no push notifications")
		return
	}
	if route != "subscribe" && route != "unsubscribe" && route != "test" {
		writeError(w, http.StatusNotFound, "no route")
		return
	}
	if !allow(w, r, http.MethodPost) {
		return
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRemoteBody))
	dec.DisallowUnknownFields()
	var req pushRequest
	if err := dec.Decode(&req); err != nil || dec.More() || req.Endpoint == "" {
		writeError(w, http.StatusBadRequest, "the body: want a push subscription's JSON")
		return
	}
	addr := remoteHost(r)
	switch route {
	case "subscribe":
		var sub notify.Subscription
		sub.Endpoint, sub.Keys.P256dh, sub.Keys.Auth = req.Endpoint, req.Keys.P256dh, req.Keys.Auth
		if err := s.push.Subscribe(sub); err != nil {
			s.logf("remote: push subscribe from %s: %v", addr, err)
			writeError(w, http.StatusBadRequest, "%v", err)
			return
		}
		s.logf("remote: push subscribed from %s (%d kept)", addr, s.push.Count())
		writeJSON(w, http.StatusOK, RemotePushResponse{Subscribed: true})
	case "unsubscribe":
		if _, err := s.push.Unsubscribe(req.Endpoint); err != nil {
			writeError(w, http.StatusInternalServerError, "%v", err)
			return
		}
		s.logf("remote: push unsubscribed from %s", addr)
		writeJSON(w, http.StatusOK, RemotePushResponse{})
	case "test":
		if !s.push.Subscribed(req.Endpoint) {
			writeError(w, http.StatusNotFound, "this subscription is not kept: subscribe again")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		m := notify.Message{
			Title: "Notifications are on",
			Body:  "slipway will tell you here when a build finishes.",
			URL:   s.Base() + "/c/" + key + "/", Tag: "slipway-test",
		}
		if _, err := s.push.Send(ctx, m, req.Endpoint); err != nil {
			s.logf("remote: push test from %s: %v", addr, err)
			writeError(w, http.StatusBadGateway, "the push service refused it: %v", err)
			return
		}
		writeJSON(w, http.StatusOK, RemotePushResponse{Subscribed: s.push.Subscribed(req.Endpoint)})
	}
}

// RemoteLinkResponse is GET /api/remote/link and POST /api/remote/rekey.
type RemoteLinkResponse struct {
	Link   string `json:"link"`
	Reason string `json:"reason,omitempty"`
}

func (st *publicState) remoteLink(key string) string { return st.base + "/c/" + key + "/" }

// serveRemoteLinkAPI is /api/remote/link, /api/remote/qr.png and
// /api/remote/rekey, on loopback.
func (s *Server) serveRemoteLinkAPI(w http.ResponseWriter, r *http.Request, op string) {
	method := http.MethodGet
	switch op {
	case "link", "qr.png":
	case "rekey":
		method = http.MethodPost
	default:
		writeError(w, http.StatusNotFound, "no route /api/remote/%s; GET /api/remote/link or /api/remote/qr.png, or POST /api/remote/rekey", op)
		return
	}
	if !allow(w, r, method) {
		return
	}
	st := s.public.Load()
	if !st.status.Ready && op != "rekey" {
		writeError(w, http.StatusServiceUnavailable, "%s", st.status.Reason)
		return
	}
	if !s.remoteOn() && (st.status.Ready || s.remote == nil) {
		writeError(w, http.StatusNotFound, "the remote build page is off: start slipway serve with one or more -project flags")
		return
	}
	if op == "rekey" {
		key, err := s.remote.Rekey()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "%v", err)
			return
		}
		// A subscription was made on the old page, which no longer opens:
		// a notification would lead nowhere.
		if s.push != nil {
			if err := s.push.Clear(); err != nil {
				s.logf("rekey: remote: dropping push subscriptions: %v", err)
			}
		}
		s.logf("rekey: remote")
		st = s.public.Load()
		if !st.status.Ready {
			writeJSON(w, http.StatusOK, RemoteLinkResponse{Reason: st.status.Reason})
			return
		}
		writeJSON(w, http.StatusOK, RemoteLinkResponse{Link: st.remoteLink(key)})
		return
	}
	key, err := s.remote.Key()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	if op == "qr.png" {
		serveQR(w, st.remoteLink(key))
		return
	}
	writeJSON(w, http.StatusOK, RemoteLinkResponse{Link: st.remoteLink(key)})
}
