package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/skip2/go-qrcode"

	"github.com/bmcreations/slipway/internal/builds"
	"github.com/bmcreations/slipway/web"
)

// RequestHeader is the header every request other than GET and HEAD must
// carry, with the value 1. A page on another origin can send a custom
// header only after a CORS preflight, and slipway grants none, so it can't
// make this listener change anything. loupe's proxy passes the header on.
const RequestHeader = "X-Slipway-Request"

const (
	// maxMetaBytes bounds an upload's meta part.
	maxMetaBytes = 64 << 10
	// maxFieldBytes bounds an upload's project and platform parts.
	maxFieldBytes = 256
	// uploadSlack is what a multipart body carries beyond the app: the
	// meta and log parts and the part headers.
	uploadSlack = maxMetaBytes + builds.MaxLogBytes + 64<<10
)

// BuildListResponse is GET /api/builds: builds, newest first.
type BuildListResponse []BuildInfo

// UploadResponse is POST /api/builds: the stored build, and the ids of the
// builds that made room for it.
type UploadResponse struct {
	BuildInfo
	Pruned []string `json:"pruned"`
}

// BuildLatest is a project's newest build on each platform it has one for.
type BuildLatest struct {
	IOS     *BuildInfo `json:"ios,omitempty"`
	Android *BuildInfo `json:"android,omitempty"`
}

// BuildProject is one name builds were uploaded under.
type BuildProject struct {
	Name string `json:"name"`
	// Label is the newest build's app name, or empty.
	Label     string   `json:"label"`
	Platforms []string `json:"platforms"`
	// Link is the project's page, which always lists its newest builds.
	Link   string      `json:"link"`
	Latest BuildLatest `json:"latest"`
}

// BuildProjectsResponse is GET /api/builds/projects.
type BuildProjectsResponse struct {
	Projects []BuildProject `json:"projects"`
	// PublicBase is the origin the links are built on.
	PublicBase   string       `json:"publicBase"`
	PublicStatus PublicStatus `json:"publicStatus"`
	ConfigError  string       `json:"configError,omitempty"`
	ServerURL    string       `json:"serverURL,omitempty"`
}

// ProjectRekeyResponse is POST /api/builds/projects/{name}/rekey: the
// project's new link. The old one answers 404 from then on.
type ProjectRekeyResponse struct {
	Project string `json:"project"`
	Link    string `json:"link"`
}

// StatusResponse is GET /api/status: every source that read cleanly, and
// why each other one did not.
type StatusResponse struct {
	Sources []builds.StatusFile  `json:"sources"`
	Errors  []builds.StatusError `json:"errors,omitempty"`
}

// APIHandler serves the Builds page and the API, for the loopback listener
// on port. Nothing on it asks for a credential, so it answers only
// requests addressed to this listener by a loopback name (no DNS
// rebinding), and changes something only for a request that carries
// RequestHeader (no cross-site request). Requests loupe proxies from
// /api/ext/slipway/ arrive addressed to 127.0.0.1:port and carry the
// header the page sent.
func (s *Server) APIHandler(port int) http.Handler {
	p := strconv.Itoa(port)
	hosts := map[string]bool{
		net.JoinHostPort("127.0.0.1", p): true,
		net.JoinHostPort("localhost", p): true,
		net.JoinHostPort("::1", p):       true,
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hosts[strings.ToLower(r.Host)] {
			writeError(w, http.StatusMisdirectedRequest,
				"host %q is not this server: slipway answers only 127.0.0.1:%s, localhost:%s or [::1]:%s", r.Host, p, p, p)
			return
		}
		if r.Method == http.MethodOptions {
			w.Header().Set("Allow", "GET, HEAD, POST, PUT, DELETE")
			writeError(w, http.StatusMethodNotAllowed, "slipway answers no OPTIONS and grants no cross-origin requests")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get(RequestHeader) != "1" {
			writeError(w, http.StatusForbidden, "send the header %s: 1 with every request other than GET and HEAD", RequestHeader)
			return
		}
		s.serveAPI(w, r)
	})
}

func (s *Server) serveAPI(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	switch {
	case p == "/" || p == "/index.html":
		serveAsset(w, r, "index.html", "text/html; charset=utf-8")
	case p == "/app.js":
		serveAsset(w, r, "app.js", "text/javascript; charset=utf-8")
	case p == "/style.css":
		serveAsset(w, r, "style.css", "text/css; charset=utf-8")
	case p == "/api/builds":
		if allow(w, r, http.MethodGet, http.MethodPost) {
			if r.Method == http.MethodPost {
				s.uploadBuild(w, r)
			} else {
				s.listBuilds(w, r)
			}
		}
	case p == "/api/builds/projects":
		if allow(w, r, http.MethodGet) {
			s.listProjects(w)
		}
	case strings.HasPrefix(p, "/api/builds/projects/"):
		s.handleProjectItem(w, r, strings.TrimPrefix(p, "/api/builds/projects/"))
	case strings.HasPrefix(p, "/api/builds/"):
		s.handleBuildItem(w, r, strings.TrimPrefix(p, "/api/builds/"))
	case p == "/api/status":
		if allow(w, r, http.MethodGet) {
			s.handleStatus(w)
		}
	case strings.HasPrefix(p, "/api/status/"):
		if allow(w, r, http.MethodPut, http.MethodDelete) {
			s.handleStatusSource(w, r, strings.TrimPrefix(p, "/api/status/"))
		}
	case strings.HasPrefix(p, "/api/remote/"):
		s.serveRemoteLinkAPI(w, r, strings.TrimPrefix(p, "/api/remote/"))
	case p == "/api/jobs":
		s.serveJobs(w, r, "")
	case strings.HasPrefix(p, "/api/jobs/"):
		s.serveJobs(w, r, strings.TrimPrefix(p, "/api/jobs/"))
	default:
		writeError(w, http.StatusNotFound, "no route %s", p)
	}
}

// allow answers 405 unless r's method is one of methods, or HEAD where GET
// is.
func allow(w http.ResponseWriter, r *http.Request, methods ...string) bool {
	for _, m := range methods {
		if r.Method == m || (r.Method == http.MethodHead && m == http.MethodGet) {
			return true
		}
	}
	w.Header().Set("Allow", strings.Join(methods, ", "))
	writeError(w, http.StatusMethodNotAllowed, "method %s not allowed; use %s", r.Method, strings.Join(methods, " or "))
	return false
}

func serveAsset(w http.ResponseWriter, r *http.Request, name, contentType string) {
	if !allow(w, r, http.MethodGet) {
		return
	}
	raw, err := web.FS.ReadFile(name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%s: %v", name, err)
		return
	}
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(raw)
}

// listBuilds is GET /api/builds?project=&platform=&limit=.
func (s *Server) listBuilds(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	project, platform := q.Get("project"), q.Get("platform")
	if platform != "" && !builds.ValidPlatform(platform) {
		writeError(w, http.StatusBadRequest, "platform %q: want ios or android", platform)
		return
	}
	limit := 0
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			writeError(w, http.StatusBadRequest, "limit: a positive number")
			return
		}
		limit = n
	}
	list := s.store.List(project, platform)
	if limit > 0 && len(list) > limit {
		list = list[:limit]
	}
	out := BuildListResponse{}
	for _, b := range list {
		out = append(out, s.info(b))
	}
	writeJSON(w, http.StatusOK, out)
}

// uploadBuild stores one build from a multipart body: a file part (the
// IPA or APK), a meta part (builds.Meta as JSON), an optional log part,
// and the project and platform, as query parameters or as parts. The app
// streams to disk; nothing holds it in memory.
func (s *Server) uploadBuild(w http.ResponseWriter, r *http.Request) {
	began := time.Now()
	q := r.URL.Query()
	project, platform := q.Get("project"), q.Get("platform")
	if project != "" && !builds.ValidProjectName(project) {
		writeError(w, http.StatusBadRequest, "project %q: want lowercase letters, digits and dashes", project)
		return
	}
	if platform != "" && !builds.ValidPlatform(platform) {
		writeError(w, http.StatusBadRequest, "platform %q: want ios or android", platform)
		return
	}
	limit := s.maxUpload + uploadSlack
	tooBig := fmt.Sprintf("upload is over %d bytes (slipway serve --max-upload)", s.maxUpload)
	if r.ContentLength > limit {
		writeError(w, http.StatusRequestEntityTooLarge, "%s", tooBig)
		return
	}
	mediaType, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType != "multipart/form-data" || params["boundary"] == "" {
		writeError(w, http.StatusBadRequest, "send multipart/form-data with a file part, a meta part and an optional log part")
		return
	}
	up, err := s.store.NewUpload()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	defer up.Abort()

	body := &countingReader{r: http.MaxBytesReader(w, r.Body, limit)}
	parts, status, err := readParts(multipart.NewReader(body, params["boundary"]), up, s.maxUpload)
	if err == nil {
		project, platform, status, err = pickField("project", project, parts.project, project, platform)
	}
	if err == nil {
		_, platform, status, err = pickField("platform", platform, parts.platform, project, platform)
	}
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) || errors.Is(err, errAppTooBig) {
			status, err = http.StatusRequestEntityTooLarge, errors.New(tooBig)
		}
		s.logf("upload refused: project %s platform %s, %d bytes: %d %v", project, platform, body.n, status, err)
		writeError(w, status, "%v", err)
		return
	}
	b, pruned, err := s.store.Commit(up, project, platform, parts.meta, s.keep, time.Now())
	if err != nil {
		status := http.StatusInternalServerError
		if builds.IsInvalid(err) {
			status = http.StatusUnprocessableEntity
		}
		s.logf("upload refused: project %s platform %s, %d bytes: %d %v", project, platform, body.n, status, err)
		writeError(w, status, "%v", err)
		return
	}
	if pruned == nil {
		pruned = []string{}
	}
	s.logf("upload: %s (%s %s, %d bytes in %s), pruned %d", b.ID, project, platform, b.Size, time.Since(began).Round(time.Millisecond), len(pruned))
	writeJSON(w, http.StatusCreated, UploadResponse{BuildInfo: s.info(b), Pruned: pruned})
}

// pickField settles project or platform between the query and a part: either
// may give it, and both must agree.
func pickField(name, fromQuery, fromPart, project, platform string) (string, string, int, error) {
	v := fromQuery
	if fromPart != "" {
		if fromQuery != "" && fromQuery != fromPart {
			return project, platform, http.StatusBadRequest, fmt.Errorf("%s: the query says %q and the %s part says %q", name, fromQuery, name, fromPart)
		}
		v = fromPart
	}
	if name == "project" {
		if !builds.ValidProjectName(v) {
			return project, platform, http.StatusBadRequest, fmt.Errorf("project %q: want lowercase letters, digits and dashes", v)
		}
		return v, platform, 0, nil
	}
	if !builds.ValidPlatform(v) {
		return project, platform, http.StatusBadRequest, fmt.Errorf("platform %q: want ios or android", v)
	}
	return project, v, 0, nil
}

type uploadParts struct {
	meta              builds.Meta
	project, platform string
}

// readParts reads an upload's parts into up and returns what they said,
// or the status and error to answer with: 400 for a body that isn't one,
// 422 for contents the store refuses, 500 for a failure on this Mac.
func readParts(mr *multipart.Reader, up *builds.Upload, maxApp int64) (uploadParts, int, error) {
	var out uploadParts
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			return out, 0, nil
		}
		if err != nil {
			return out, http.StatusBadRequest, fmt.Errorf("read multipart body: %w", err)
		}
		name := part.FormName()
		status := http.StatusBadRequest
		switch name {
		case "file", "log":
			src := &readErrReader{r: part}
			if name == "file" {
				src.r = &appCap{r: part, left: maxApp}
				err = up.WriteApp(src)
			} else {
				err = up.WriteLog(src, builds.MaxLogBytes)
			}
			switch {
			case err == nil:
			case src.err != nil:
				err = src.err
			case builds.IsInvalid(err):
				status = http.StatusUnprocessableEntity
			default:
				status = http.StatusInternalServerError
			}
			if err != nil {
				err = fmt.Errorf("%s: %w", name, err)
			}
		case "meta":
			dec := json.NewDecoder(io.LimitReader(part, maxMetaBytes))
			dec.DisallowUnknownFields()
			if err = dec.Decode(&out.meta); err != nil {
				err = fmt.Errorf("meta: %w", err)
			}
		case "project", "platform":
			var raw []byte
			raw, err = io.ReadAll(io.LimitReader(part, maxFieldBytes))
			if name == "project" {
				out.project = strings.TrimSpace(string(raw))
			} else {
				out.platform = strings.TrimSpace(string(raw))
			}
		default:
			err = fmt.Errorf("part %q: send file, meta, log, project and platform", name)
		}
		part.Close()
		if err != nil {
			return out, status, err
		}
	}
}

// readErrReader remembers a read error, so a failed copy can be told apart:
// the body broke (the client's problem) or the disk did (this Mac's).
type readErrReader struct {
	r   io.Reader
	err error
}

func (e *readErrReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if err != nil && err != io.EOF {
		e.err = err
	}
	return n, err
}

// errAppTooBig is an app part longer than --max-upload.
var errAppTooBig = errors.New("app is over the upload limit")

// appCap passes at most left bytes of an app part, then fails with
// errAppTooBig if the part goes on. The body limit has slack for the other
// parts, so without this an app could pass --max-upload by that slack.
type appCap struct {
	r    io.Reader
	left int64
}

func (c *appCap) Read(p []byte) (int, error) {
	if c.left <= 0 {
		var one [1]byte
		n, err := c.r.Read(one[:])
		if n > 0 {
			return 0, errAppTooBig
		}
		return 0, err
	}
	if int64(len(p)) > c.left {
		p = p[:c.left]
	}
	n, err := c.r.Read(p)
	c.left -= int64(n)
	return n, err
}

// countingReader counts what an upload delivered, for the log.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// handleBuildItem is /api/builds/{id} and the routes under it.
func (s *Server) handleBuildItem(w http.ResponseWriter, r *http.Request, rest string) {
	id, op, _ := strings.Cut(rest, "/")
	methods, known := map[string][]string{
		"":       {http.MethodGet, http.MethodDelete},
		"log":    {http.MethodGet},
		"qr.png": {http.MethodGet},
		"rekey":  {http.MethodPost},
		"pin":    {http.MethodPost, http.MethodDelete},
	}[op]
	b, found := s.store.Get(id)
	if !known || !found {
		writeError(w, http.StatusNotFound, "no such build")
		return
	}
	if !allow(w, r, methods...) {
		return
	}
	switch {
	case op == "" && r.Method == http.MethodDelete:
		if err := s.store.Delete(id); err != nil {
			writeStoreError(w, err)
			return
		}
		s.logf("delete: %s", id)
		writeJSON(w, http.StatusOK, OKResponse{OK: true})
	case op == "":
		writeJSON(w, http.StatusOK, s.info(b))
	case op == "log":
		s.serveLog(w, b)
	case op == "qr.png":
		serveQR(w, s.links(b).Page)
	case op == "rekey":
		nb, err := s.store.Rekey(id)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		s.logf("rekey: %s", id)
		writeJSON(w, http.StatusOK, s.info(nb))
	case op == "pin":
		nb, err := s.store.SetPinned(id, r.Method == http.MethodPost)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, s.info(nb))
	}
}

// writeStoreError answers a store failure on one build: 404 when another
// request deleted it first, 500 otherwise.
func writeStoreError(w http.ResponseWriter, err error) {
	if errors.Is(err, builds.ErrNoBuild) {
		writeError(w, http.StatusNotFound, "no such build")
		return
	}
	writeError(w, http.StatusInternalServerError, "%v", err)
}

func (s *Server) serveLog(w http.ResponseWriter, b builds.Build) {
	f, err := os.Open(s.store.LogPath(b))
	if errors.Is(err, os.ErrNotExist) {
		writeError(w, http.StatusNotFound, "this build was uploaded without a log")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = io.Copy(w, f)
}

func serveQR(w http.ResponseWriter, link string) {
	if link == "" {
		writeError(w, http.StatusServiceUnavailable, "install links are off")
		return
	}
	png, err := qrcode.Encode(link, qrcode.Medium, 512)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(png)
}

// listProjects is GET /api/builds/projects: each name builds were uploaded
// under, with its newest build per platform and its project link.
func (s *Server) listProjects(w http.ResponseWriter) {
	state := s.public.Load()
	resp := BuildProjectsResponse{Projects: []BuildProject{}, PublicBase: state.base, PublicStatus: state.status, ConfigError: s.configError, ServerURL: s.serverURL}
	for _, name := range s.store.Projects() {
		p := BuildProject{Name: name, Label: s.projectLabel(name), Platforms: []string{}}
		if key, err := s.keys.Key(name); err != nil {
			s.logf("project %s: link key: %v", name, err)
		} else {
			p.Link = s.keyLink(key)
		}
		for _, pl := range []string{builds.IOS, builds.Android} {
			list := s.store.List(name, pl)
			if len(list) == 0 {
				continue
			}
			bi := s.info(list[0])
			if pl == builds.IOS {
				p.Latest.IOS = &bi
			} else {
				p.Latest.Android = &bi
			}
			p.Platforms = append(p.Platforms, pl)
		}
		resp.Projects = append(resp.Projects, p)
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleProjectItem is GET /api/builds/projects/{name}/qr.png and POST
// /api/builds/projects/{name}/rekey.
func (s *Server) handleProjectItem(w http.ResponseWriter, r *http.Request, rest string) {
	name, op, _ := strings.Cut(rest, "/")
	if !builds.ValidProjectName(name) || (op != "rekey" && op != "qr.png") {
		writeError(w, http.StatusNotFound, "no such route; GET /api/builds/projects/{name}/qr.png or POST /api/builds/projects/{name}/rekey")
		return
	}
	method := http.MethodPost
	if op == "qr.png" {
		method = http.MethodGet
	}
	if !allow(w, r, method) {
		return
	}
	// Neither route makes a key for a name with no builds.
	if len(s.store.List(name, "")) == 0 {
		writeError(w, http.StatusNotFound, "no builds for project %q", name)
		return
	}
	if op == "qr.png" {
		key, err := s.keys.Key(name)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "%v", err)
			return
		}
		serveQR(w, s.keyLink(key))
		return
	}
	key, err := s.keys.Rekey(name)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	s.logf("rekey: project %s", name)
	writeJSON(w, http.StatusOK, ProjectRekeyResponse{Project: name, Link: s.keyLink(key)})
}

// handleStatus is GET /api/status: every source, merged.
func (s *Server) handleStatus(w http.ResponseWriter) {
	var files []builds.StatusFile
	var errs []builds.StatusError
	if s.statusDir != "" {
		files, errs = builds.ReadStatus(s.statusDir, "")
	}
	s.logStatusErrors(errs)
	if files == nil {
		files = []builds.StatusFile{}
	}
	writeJSON(w, http.StatusOK, StatusResponse{Sources: files, Errors: errs})
}

// logStatusErrors logs each source's error once, not on every poll.
func (s *Server) logStatusErrors(errs []builds.StatusError) {
	s.statusMu.Lock()
	defer s.statusMu.Unlock()
	now := map[string]string{}
	for _, e := range errs {
		now[e.Source] = e.Error
		if s.statusSeen[e.Source] != e.Error {
			s.logf("status: source %s left out: %s", e.Source, e.Error)
		}
	}
	s.statusSeen = now
}

// handleStatusSource is PUT and DELETE on /api/status/{source}: replace or
// remove one writer's file.
func (s *Server) handleStatusSource(w http.ResponseWriter, r *http.Request, source string) {
	if s.statusDir == "" {
		writeError(w, http.StatusNotImplemented, "this server has no status directory")
		return
	}
	if !builds.ValidSource(source) || source == builds.DefaultStatusSource {
		writeError(w, http.StatusBadRequest, "source %q: lowercase letters, digits, dots, dashes or underscores, and not %q", source, builds.DefaultStatusSource)
		return
	}
	if r.Method == http.MethodDelete {
		if err := builds.DeleteStatus(s.statusDir, source); err != nil {
			writeError(w, http.StatusInternalServerError, "%v", err)
			return
		}
		writeJSON(w, http.StatusOK, OKResponse{OK: true})
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, builds.MaxStatusBytes))
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "over %d bytes", builds.MaxStatusBytes)
		return
	}
	f, err := builds.ParseStatus(raw, source)
	if err != nil {
		writeError(w, http.StatusBadRequest, "%v", err)
		return
	}
	if f.Updated.IsZero() {
		f.Updated = time.Now().UTC().Truncate(time.Second)
	}
	if err := os.MkdirAll(s.statusDir, 0o700); err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	if err := builds.WriteStatus(s.statusDir, f); err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	writeJSON(w, http.StatusOK, f)
}
