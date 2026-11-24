package server

import (
	"bytes"
	"fmt"
	"html/template"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/bmcreations/slipway/internal/builds"
)

// The install links under /i/, on the TLS listener a phone reaches. Nothing
// there asks for a credential: iOS's installer fetches the manifest and the
// IPA with no cookie and no auth header, HEAD first and then GET. A key in
// the path opens one build (its page, manifest and file) or one project's
// newest builds, and nothing else. Every other path is a 404.

// openPath reports whether p is a path the open handler looks up: clean,
// under /i/ or /b/ (the board link, board.go), and short. Anything else is
// a 404 that never reaches a key.
func openPath(p string) bool {
	under := func(p string) bool { return strings.HasPrefix(p, "/i/") || strings.HasPrefix(p, "/b/") }
	if !under(p) || len(p) > 128 {
		return false
	}
	c := path.Clean(p)
	if strings.HasSuffix(p, "/") && c != "/" {
		c += "/"
	}
	return c == p && under(c)
}

const (
	// missLimit unknown keys inside missWindow from one address, and that
	// address gets 429 on /i/ until the window passes. A key is 128 random
	// bits, so this is not what keeps one from being guessed; it keeps a
	// scanner out of the log.
	missLimit  = 5
	missWindow = time.Minute
	// missAddrs bounds how many addresses the limiter remembers.
	missAddrs = 4096
)

// missLimiter counts unknown keys per address.
type missLimiter struct {
	mu   sync.Mutex
	hits map[string][]time.Time
	now  func() time.Time
}

func newMissLimiter() *missLimiter {
	return &missLimiter{hits: map[string][]time.Time{}, now: time.Now}
}

// recent is addr's misses inside the window. Caller holds mu.
func (l *missLimiter) recent(addr string, now time.Time) []time.Time {
	ts := l.hits[addr]
	i := 0
	for i < len(ts) && now.Sub(ts[i]) >= missWindow {
		i++
	}
	ts = ts[i:]
	if len(ts) == 0 {
		delete(l.hits, addr)
	} else {
		l.hits[addr] = ts
	}
	return ts
}

// Blocked reports whether addr is over the limit.
func (l *missLimiter) Blocked(addr string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.recent(addr, l.now())) >= missLimit
}

// Miss records an unknown key from addr.
func (l *missLimiter) Miss(addr string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if _, ok := l.hits[addr]; !ok && len(l.hits) >= missAddrs {
		for a := range l.hits {
			if len(l.recent(a, now)) == 0 {
				continue
			}
			delete(l.hits, a)
			break
		}
	}
	l.hits[addr] = append(l.recent(addr, now), now)
}

// setOpenHeaders is every open response's headers: nothing cached, nothing
// indexed, no Referer carrying a key off the page, and no script.
func setOpenHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Robots-Tag", "noindex")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; img-src 'self'")
}

// OpenHandler serves the install links and the board link, for the TLS
// listener. It answers GET and HEAD under /i/ and /b/ and nothing else: no
// API, no redirect.
// It takes no ServeMux, since a mux answers an unclean path with a
// redirect rather than a 404.
func (s *Server) OpenHandler() http.Handler {
	return http.HandlerFunc(s.serveOpen)
}

func (s *Server) serveOpen(w http.ResponseWriter, r *http.Request) {
	setOpenHeaders(w)
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		openError(w, http.StatusMethodNotAllowed, "Install links only open; they change nothing.")
		return
	}
	if r.URL.RawPath != "" || !openPath(r.URL.Path) {
		openError(w, http.StatusNotFound, "Nothing here.")
		return
	}
	addr := remoteHost(r)
	if strings.HasPrefix(r.URL.Path, "/b/") {
		s.serveBoardOpen(w, r, addr)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/i/")
	key, file, _ := strings.Cut(rest, "/")
	// Only a file name slipway serves reaches the log as given: whatever
	// else follows the key could be another key, from a mangled link.
	logFile := file
	switch file {
	case "", "manifest.plist", "app.ipa", "app.apk":
	default:
		logFile = "(other)"
	}
	logOpen := func(status int, what string) {
		s.logf("open: %s %s %s from %s: %d%s", r.Method, builds.Redact(key), logFile, addr, status, what)
	}
	if s.openMisses.Blocked(addr) {
		openError(w, http.StatusTooManyRequests, "Too many unknown links from this address. Try again in a minute.")
		return
	}
	miss := func() {
		s.openMisses.Miss(addr)
		logOpen(http.StatusNotFound, " (unknown key)")
		openError(w, http.StatusNotFound, "No build at this link. It may have been replaced by a newer link, or removed.")
	}
	if !builds.ValidKey(key) || !strings.Contains(rest, "/") {
		miss()
		return
	}
	if b, ok := s.store.ByKey(key); ok {
		what := " (" + b.ID + ")"
		switch {
		case file == "":
			logOpen(http.StatusOK, what)
			renderOpen(w, "build", s.buildView(b))
		case file == "manifest.plist" && b.Platform == builds.IOS:
			logOpen(http.StatusOK, what)
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write(builds.Manifest(s.links(b).File, b.BundleID, b.Version, b.Title()))
		case file == b.AppFile():
			s.serveBuildFile(w, r, b, logOpen)
		default:
			logOpen(http.StatusNotFound, what)
			openError(w, http.StatusNotFound, "No such file for this build.")
		}
		return
	}
	if project, ok := s.keys.Lookup(key); ok && file == "" {
		logOpen(http.StatusOK, " (project "+project+")")
		s.serveProjectPage(w, project)
		return
	}
	miss()
}

func (s *Server) serveBuildFile(w http.ResponseWriter, r *http.Request, b builds.Build, logOpen func(int, string)) {
	f, err := os.Open(s.store.AppPath(b))
	if err != nil {
		logOpen(http.StatusNotFound, " ("+b.ID+"): "+err.Error())
		openError(w, http.StatusNotFound, "This build's file is gone.")
		return
	}
	defer f.Close()
	if b.Platform == builds.Android {
		w.Header().Set("Content-Type", "application/vnd.android.package-archive")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", apkName(b)))
	} else {
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	what := " (" + b.ID + ")"
	if rg := r.Header.Get("Range"); rg != "" {
		what += " range " + rg
	}
	logOpen(http.StatusOK, what)
	http.ServeContent(w, r, b.AppFile(), b.Created, f)
}

// apkName is what a phone's browser saves the APK as.
func apkName(b builds.Build) string {
	name := b.Project
	if b.BuildNumber != "" {
		name += "-" + b.BuildNumber
	} else if b.Version != "" {
		name += "-" + b.Version
	}
	safe := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			return r
		}
		return '-'
	}, name)
	return safe + ".apk"
}

func openError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = openPages.ExecuteTemplate(w, "error", map[string]any{"Status": status, "Message": msg})
}

// openBuildView is what the build page and a project page's rows show.
type openBuildView struct {
	Title    string
	Version  string
	Source   string
	Built    string
	Signing  []string
	Install  template.URL
	Action   string
	Note     string
	Page     string
	Platform string
	Size     string
}

func (s *Server) buildView(b builds.Build) openBuildView {
	l := s.links(b)
	v := openBuildView{
		Title: b.Title(), Platform: b.Platform, Page: l.Page,
		Built: b.Created.Local().Format("Jan 2 15:04"),
		Size:  humanBytes(b.Size),
		// itms-services is not a scheme html/template passes, and this URL
		// is ours: built from the public base and a key ValidKey accepted.
		Install: template.URL(l.Install),
	}
	switch {
	case b.Version != "" && b.BuildNumber != "":
		v.Version = b.Version + " (" + b.BuildNumber + ")"
	case b.Version != "":
		v.Version = b.Version
	default:
		v.Version = b.BuildNumber
	}
	var src []string
	if b.Branch != "" || b.Commit != "" {
		c := b.Commit
		if len(c) > 7 {
			c = c[:7]
		}
		switch {
		case b.Branch != "" && c != "":
			src = append(src, b.Branch+" @ "+c)
		case c != "":
			src = append(src, c)
		default:
			src = append(src, b.Branch)
		}
		if b.Dirty {
			src[len(src)-1] += " (uncommitted changes)"
		}
	}
	if b.Configuration != "" {
		src = append(src, b.Configuration)
	}
	v.Source = strings.Join(src, " · ")

	if b.Platform == builds.Android {
		v.Action = "Download APK"
		v.Signing = []string{"Installs on any Android device that allows installs from the browser."}
		if sg := b.Signing; sg != nil && sg.Kind == "debug" {
			v.Signing = append([]string{"Debug-signed."}, v.Signing...)
			v.Note = "It can't replace a Play Store install of the same app; uninstalling that one first deletes its data."
		}
		return v
	}
	v.Action = "Install"
	sg := b.Signing
	if sg == nil {
		v.Signing = []string{"Installs only on iPhones in the profile it was signed with."}
		return v
	}
	team := ""
	if sg.Team != "" {
		team = " for team " + sg.Team
	}
	phones := "the iPhones"
	if sg.ProvisionedDevices > 0 {
		phones = fmt.Sprintf("the %d iPhones", sg.ProvisionedDevices)
		if sg.ProvisionedDevices == 1 {
			phones = "the one iPhone"
		}
	}
	switch sg.Kind {
	case "development":
		v.Signing = []string{"Development-signed" + team + ".", "Installs only on " + phones + " in that team's profile."}
		v.Note = "Developer Mode must be on to open it."
	case "ad-hoc":
		v.Signing = []string{"Ad Hoc-signed" + team + ".", "Installs only on " + phones + " in its profile."}
		v.Note = "Developer Mode must be on to open it."
	case "enterprise":
		v.Signing = []string{"Enterprise-signed" + team + "."}
	case "app-store":
		v.Signing = []string{"Signed for the App Store" + team + ". iOS won't install it from a link; send it through TestFlight."}
		v.Install, v.Action = "", ""
	default:
		v.Signing = []string{"Installs only on iPhones in the profile it was signed with."}
	}
	if sg.ProfileExpires != "" {
		v.Signing = append(v.Signing, "Profile expires "+sg.ProfileExpires+".")
	}
	return v
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KB", n>>10)
	}
	return fmt.Sprintf("%d B", n)
}

// openRecent is how many older builds a project page lists per platform.
const openRecent = 5

type openPlatformView struct {
	Name   string
	Latest openBuildView
	Older  []openBuildView
}

func (s *Server) serveProjectPage(w http.ResponseWriter, project string) {
	title := s.projectLabel(project)
	if title == "" {
		title = project
	}
	var plats []openPlatformView
	for _, pl := range []string{builds.IOS, builds.Android} {
		list := s.store.List(project, pl)
		if len(list) == 0 {
			continue
		}
		pv := openPlatformView{Name: map[string]string{builds.IOS: "iPhone", builds.Android: "Android"}[pl], Latest: s.buildView(list[0])}
		for _, b := range list[1:] {
			if len(pv.Older) == openRecent {
				break
			}
			pv.Older = append(pv.Older, s.buildView(b))
		}
		plats = append(plats, pv)
	}
	renderOpen(w, "project", map[string]any{"Title": title, "Platforms": plats})
}

func renderOpen(w http.ResponseWriter, name string, data any) {
	var buf bytes.Buffer
	if err := openPages.ExecuteTemplate(&buf, name, data); err != nil {
		openError(w, http.StatusInternalServerError, "This page failed to render.")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(buf.Bytes())
}

var openPages = template.Must(template.New("open").Parse(`
{{define "head"}}<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="robots" content="noindex">
<meta name="referrer" content="no-referrer">
<title>{{.}}</title>
<style>
:root { color-scheme: light dark; --bg: #f6f6f4; --fg: #1b1b1a; --dim: #66665f; --card: #fff; --line: #e2e2dc; --accent: #0a62d8; --on-accent: #fff; }
@media (prefers-color-scheme: dark) { :root { --bg: #121211; --fg: #ececea; --dim: #a0a098; --card: #1c1c1b; --line: #2e2e2c; --accent: #4c94f5; --on-accent: #08111f; } }
* { box-sizing: border-box; }
body { margin: 0; background: var(--bg); color: var(--fg); font: 16px/1.45 -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif; }
main { max-width: 34rem; margin: 0 auto; padding: 24px 16px 48px; }
h1 { font-size: 1.5rem; margin: 0 0 4px; }
h2 { font-size: 1rem; margin: 28px 0 8px; color: var(--dim); font-weight: 600; }
.card { background: var(--card); border: 1px solid var(--line); border-radius: 14px; padding: 16px; margin: 12px 0; }
.dim { color: var(--dim); font-size: .92rem; }
p { margin: 4px 0; }
.btn { display: block; text-align: center; margin: 14px 0 8px; padding: 13px 16px; border-radius: 11px; background: var(--accent); color: var(--on-accent); font-weight: 600; text-decoration: none; }
ul { list-style: none; margin: 0; padding: 0; }
li { padding: 10px 0; border-top: 1px solid var(--line); }
li a { color: var(--accent); text-decoration: none; }
</style></head><body><main>{{end}}

{{define "foot"}}</main></body></html>{{end}}

{{define "card"}}<div class="card">
<h1>{{.Title}}{{if .Version}} {{.Version}}{{end}}</h1>
{{if .Source}}<p class="dim">{{.Source}} · built {{.Built}} · {{.Size}}</p>{{else}}<p class="dim">built {{.Built}} · {{.Size}}</p>{{end}}
{{range .Signing}}<p>{{.}}</p>{{end}}
{{if .Install}}<a class="btn" href="{{.Install}}">{{.Action}}</a>{{end}}
{{if .Note}}<p class="dim">{{.Note}}</p>{{end}}
</div>{{end}}

{{define "build"}}{{template "head" .Title}}{{template "card" .}}{{template "foot"}}{{end}}

{{define "project"}}{{template "head" .Title}}
<h1>{{.Title}}</h1>
{{if not .Platforms}}<p class="dim">No builds yet.</p>{{end}}
{{range .Platforms}}<h2>{{.Name}}</h2>{{template "card" .Latest}}
{{if .Older}}<ul>{{range .Older}}<li><a href="{{.Page}}">{{if .Version}}{{.Version}}{{else}}{{.Built}}{{end}}</a> <span class="dim">{{.Source}} · {{.Built}}</span></li>{{end}}</ul>{{end}}
{{end}}{{template "foot"}}{{end}}

{{define "error"}}{{template "head" "slipway"}}<div class="card"><p>{{.Message}}</p></div>{{template "foot"}}{{end}}
`))
