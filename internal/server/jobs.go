package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/bmcreations/slipway/internal/jobs"
)

const (
	// maxJobRequestBytes bounds POST /api/jobs's body.
	maxJobRequestBytes = 16 << 10
	// MaxJobWaitSeconds bounds ?wait=, under the 60 s some clients give a
	// request.
	MaxJobWaitSeconds = 50
	// maxEventLine bounds one log line in the event stream.
	maxEventLine = 16 << 10
	// eventPoll is how often a stream looks for new log lines.
	eventPoll = 250 * time.Millisecond
)

// JobListResponse is GET /api/jobs: the jobs serve keeps, newest first,
// and the projects it builds.
type JobListResponse struct {
	Jobs     []jobs.Info `json:"jobs"`
	Projects []string    `json:"projects"`
}

// serveJobs routes /api/jobs and /api/jobs/{id}[/events].
func (s *Server) serveJobs(w http.ResponseWriter, r *http.Request, rest string) {
	if s.jobs == nil {
		writeError(w, http.StatusNotFound, "no route %s: this server runs no build jobs", r.URL.Path)
		return
	}
	if rest == "" {
		if !allow(w, r, http.MethodGet, http.MethodPost) {
			return
		}
		if r.Method == http.MethodPost {
			s.createJob(w, r)
			return
		}
		list := s.jobs.List()
		projects := s.jobs.Projects()
		writeJSON(w, http.StatusOK, JobListResponse{Jobs: list, Projects: projects})
		return
	}
	id, sub, _ := strings.Cut(rest, "/")
	switch sub {
	case "":
		if !allow(w, r, http.MethodGet, http.MethodDelete) {
			return
		}
		wait, ok := waitParam(w, r)
		if !ok {
			return
		}
		if r.Method == http.MethodDelete {
			if _, ok := s.jobs.Cancel(id); !ok {
				noJob(w, id)
				return
			}
		}
		s.jobs.Wait(r.Context(), id, wait)
		info, ok := s.jobs.Get(id)
		if !ok {
			noJob(w, id)
			return
		}
		writeJSON(w, http.StatusOK, info)
	case "events":
		if allow(w, r, http.MethodGet) {
			s.streamJob(w, r, id, func(info jobs.Info) any { return info }, nil)
		}
	default:
		writeError(w, http.StatusNotFound, "no route %s", r.URL.Path)
	}
}

func noJob(w http.ResponseWriter, id string) {
	writeError(w, http.StatusNotFound, "no job %q: jobs end when slipway serve restarts, and only the last %d finished ones are kept", id, jobs.DefaultKeep)
}

// waitParam is ?wait=, in seconds, from 0 to MaxJobWaitSeconds.
func waitParam(w http.ResponseWriter, r *http.Request) (time.Duration, bool) {
	raw := r.URL.Query().Get("wait")
	if raw == "" {
		return 0, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 || n > MaxJobWaitSeconds {
		writeError(w, http.StatusBadRequest, "wait %q: want whole seconds from 0 to %d", raw, MaxJobWaitSeconds)
		return 0, false
	}
	return time.Duration(n) * time.Second, true
}

// createJob is POST /api/jobs.
func (s *Server) createJob(w http.ResponseWriter, r *http.Request) {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxJobRequestBytes))
	// An unknown field is refused, not ignored: a request cannot name a
	// config file or a command, and a typo should not build the default.
	dec.DisallowUnknownFields()
	var req jobs.Request
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "the body: want one JSON object with project and optionally ref, platform, configuration and verify: %v", err)
		return
	}
	if dec.More() {
		writeError(w, http.StatusBadRequest, "the body: want one JSON object")
		return
	}
	info, err := s.jobs.Submit(req)
	if err != nil {
		var je *jobs.Error
		if errors.As(err, &je) {
			writeError(w, je.Status, "%s", je.Msg)
			return
		}
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	s.logf("jobs: %s %s %s from %s", info.ID, info.State, info.Project, remoteHost(r))
	w.Header().Set("Location", "/api/jobs/"+info.ID)
	writeJSON(w, http.StatusAccepted, info)
}

// streamJob is GET /api/jobs/{id}/events: a server-sent event stream of
// the job from its start. A "state" event carries the job each time its
// state changes, a "log" event carries one line of its log, and one
// "done" event carries the finished job, with its build and links, before
// the stream closes. view is what a job event carries for a job, and line,
// if not nil, rewrites each log line before it is sent.
func (s *Server) streamJob(w http.ResponseWriter, r *http.Request, id string, view func(jobs.Info) any, line func(string) string) {
	path, ok := s.jobs.LogPath(id)
	if !ok {
		noJob(w, id)
		return
	}
	f, err := os.Open(path)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "job %s's log: %v", id, err)
		return
	}
	defer f.Close()

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	rc := http.NewResponseController(w)
	// HTTPServer sets no write timeout, but a stream outlasts any that a
	// future change might add.
	_ = rc.SetWriteDeadline(time.Time{})

	ev := &eventWriter{w: w}
	sendLine := func(b []byte) {
		l := logLine(b)
		if line != nil {
			l = line(l)
		}
		ev.send("log", l)
	}
	var pending []byte
	buf := make([]byte, 32<<10)
	// readLog sends every whole line written since the last call; at the
	// end, the last line too.
	readLog := func(final bool) {
		for {
			n, err := f.Read(buf)
			pending = append(pending, buf[:n]...)
			if n == 0 || err != nil {
				break
			}
		}
		for {
			i := bytes.IndexByte(pending, '\n')
			if i < 0 {
				if len(pending) > maxEventLine || (final && len(pending) > 0) {
					sendLine(pending)
					pending = pending[:0]
				}
				return
			}
			sendLine(pending[:i])
			pending = pending[i+1:]
		}
	}

	t := time.NewTicker(eventPoll)
	defer t.Stop()
	var last jobs.Info
	for first := true; ; first = false {
		changed := s.jobs.Changed()
		info, ok := s.jobs.Status(id)
		if !ok {
			ev.send("error", `{"error":"the job is no longer kept"}`)
			_ = rc.Flush()
			return
		}
		if jobs.Final(info.State) {
			// The build has returned: its log is whole.
			readLog(true)
			ev.sendJSON("done", view(info))
			_ = rc.Flush()
			return
		}
		// The state goes first, so a client knows the job before its log.
		if first || info.State != last.State || info.Canceling != last.Canceling {
			ev.sendJSON("state", view(info))
			last = info
		}
		readLog(false)
		if ev.err != nil || rc.Flush() != nil {
			return
		}
		select {
		case <-changed:
		case <-t.C:
		case <-r.Context().Done():
			return
		}
	}
}

// logLine is a log line as an event's data: valid UTF-8, and, where a
// tool redrew the line with \r, only what a terminal would show.
func logLine(b []byte) string {
	s := strings.TrimRight(string(b), "\r")
	if i := strings.LastIndexByte(s, '\r'); i >= 0 {
		s = s[i+1:]
	}
	return strings.ToValidUTF8(s, "")
}

// eventWriter writes server-sent events and keeps the first error.
type eventWriter struct {
	w   io.Writer
	err error
}

func (e *eventWriter) send(event, data string) {
	if e.err != nil {
		return
	}
	// data has no newline: logLine cut at one, and JSON escapes them.
	_, e.err = fmt.Fprintf(e.w, "event: %s\ndata: %s\n\n", event, data)
}

func (e *eventWriter) sendJSON(event string, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		e.err = err
		return
	}
	e.send(event, string(raw))
}
