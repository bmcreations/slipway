package server

import (
	"bytes"
	"context"
	"errors"
	"html/template"
	"net/http"
	"strings"
	"time"

	"github.com/bmcreations/slipway/internal/board"
	"github.com/bmcreations/slipway/internal/builds"
)

// The board view: a page of the team's Vercel Board, read through the
// vercel CLI (internal/board). On loopback it is /board/; on the TLS
// listener it is /b/<key>/, a read-only link that carries its own key, for
// a phone. Both pages are server-rendered with no script, and every link on
// them is relative, so they work under /board/, /b/<key>/ and loupe's
// /api/ext/slipway/board/ alike. Nothing here writes to the board.

// BoardSource is what the board view reads: the cache's last snapshot, and
// one whole thread. *board.Cache is one.
type BoardSource interface {
	Status() board.Status
	Thread(ctx context.Context, id string) (board.FullThread, error)
}

// BoardStatusResponse is GET /api/board: the last good snapshot, and since
// when reading the board has failed.
type BoardStatusResponse = board.Status

// BoardLinkResponse is GET /api/board/link and POST /api/board/rekey.
type BoardLinkResponse struct {
	Link string `json:"link"`
}

const boardOff = "the board view is off: start slipway serve with -board-url <url>, the board URL `vercel board whoami --json` prints"

func (s *Server) boardLink(key string) string { return s.base + "/b/" + key + "/" }

// serveBoardAPI is /api/board, /api/board/link, /api/board/qr.png and
// /api/board/rekey, on loopback.
func (s *Server) serveBoardAPI(w http.ResponseWriter, r *http.Request, op string) {
	method := http.MethodGet
	switch op {
	case "", "link", "qr.png":
	case "rekey":
		method = http.MethodPost
	default:
		writeError(w, http.StatusNotFound, "no route /api/board/%s; GET /api/board, /api/board/link or /api/board/qr.png, or POST /api/board/rekey", op)
		return
	}
	if !allow(w, r, method) {
		return
	}
	if s.board == nil {
		writeError(w, http.StatusNotFound, "%s", boardOff)
		return
	}
	switch op {
	case "":
		writeJSON(w, http.StatusOK, s.board.Status())
		return
	case "rekey":
		key, err := s.boardKey.Rekey()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "%v", err)
			return
		}
		s.logf("rekey: board")
		writeJSON(w, http.StatusOK, BoardLinkResponse{Link: s.boardLink(key)})
		return
	}
	key, err := s.boardKey.Key()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "%v", err)
		return
	}
	if op == "qr.png" {
		serveQR(w, s.boardLink(key))
		return
	}
	writeJSON(w, http.StatusOK, BoardLinkResponse{Link: s.boardLink(key)})
}

// serveBoardPage is /board, /board/ and /board/t/<id>, on loopback. rest is
// the path after /board.
func (s *Server) serveBoardPage(w http.ResponseWriter, r *http.Request, rest string) {
	if !allow(w, r, http.MethodGet) {
		return
	}
	setOpenHeaders(w)
	if rest == "" {
		// Relative, so it lands on board/ under loupe's proxy too;
		// http.Redirect would make it /board/.
		w.Header().Set("Location", "board/")
		w.WriteHeader(http.StatusFound)
		return
	}
	if s.board == nil {
		renderBoard(w, http.StatusOK, boardPage{Title: "Board", Off: true, Builds: "../"})
		return
	}
	if rest == "/" {
		s.renderBoardView(w, r, "../")
		return
	}
	if id, ok := strings.CutPrefix(rest, "/t/"); ok && board.ValidID(id) {
		s.renderThread(w, r, id, "../../")
		return
	}
	renderBoard(w, http.StatusNotFound, boardPage{Title: "Board", Root: upTo(rest[1:]), Message: "No such page on the board."})
}

// upTo is the relative link from page, a path under the board page, back
// to the board page.
func upTo(page string) string { return "./" + strings.Repeat("../", strings.Count(page, "/")) }

// serveBoardOpen is /b/<key>/ and /b/<key>/t/<id>, on the TLS listener.
// serveOpen has set the headers, checked the method and that the path is
// clean.
func (s *Server) serveBoardOpen(w http.ResponseWriter, r *http.Request, addr string) {
	rest := strings.TrimPrefix(r.URL.Path, "/b/")
	key, page, slash := strings.Cut(rest, "/")
	what := "page"
	if page != "" {
		what = "(other)"
		if id, ok := strings.CutPrefix(page, "t/"); ok && board.ValidID(id) {
			what = page
		}
	}
	logOpen := func(status int, note string) {
		s.logf("board: %s %s %s from %s: %d%s", r.Method, builds.Redact(key), what, addr, status, note)
	}
	if s.openMisses.Blocked(addr) {
		openError(w, http.StatusTooManyRequests, "Too many unknown links from this address. Try again in a minute.")
		return
	}
	if s.board == nil || !slash || !s.boardKey.Match(key) {
		s.openMisses.Miss(addr)
		logOpen(http.StatusNotFound, " (unknown key)")
		openError(w, http.StatusNotFound, "No board at this link. It may have been replaced by a newer link.")
		return
	}
	switch {
	case page == "":
		logOpen(http.StatusOK, "")
		s.renderBoardView(w, r, "")
	case what != "(other)":
		logOpen(http.StatusOK, "")
		s.renderThread(w, r, strings.TrimPrefix(page, "t/"), "")
	default:
		logOpen(http.StatusNotFound, "")
		renderBoard(w, http.StatusNotFound, boardPage{Title: "Board", Root: upTo(page), Message: "No such page on the board."})
	}
}

// boardPage is what the board templates render.
type boardPage struct {
	Title string
	// Root is what makes a link relative to the board page: "" there,
	// "../" on a thread page.
	Root string
	// Builds is the link to the Builds page, empty on the TLS listener,
	// where there is none.
	Builds  string
	Off     bool
	Message string

	View   *board.View
	States []string
	Groups []string

	Thread    *board.ThreadView
	ThreadErr string
	Stale     bool
	StaleFor  string
}

func (s *Server) renderBoardView(w http.ResponseWriter, r *http.Request, builds string) {
	v := board.Build(s.board.Status(), board.ParseFilter(r.URL.Query()), time.Now())
	renderBoard(w, http.StatusOK, boardPage{
		Title: "Board", Builds: builds, View: &v,
		States: board.States, Groups: board.Groups,
	})
}

func (s *Server) renderThread(w http.ResponseWriter, r *http.Request, id, builds string) {
	p := boardPage{Title: "Thread", Root: "../", Builds: builds}
	st := s.board.Status()
	if st.StaleSince != nil {
		p.Stale, p.StaleFor = true, board.Ago(*st.StaleSince, time.Now())
	}
	ctx, cancel := context.WithTimeout(r.Context(), board.DefaultTimeout)
	defer cancel()
	t, err := s.board.Thread(ctx, id)
	if err != nil {
		status := http.StatusBadGateway
		var ce *board.CallError
		switch {
		case errors.Is(err, board.ErrBusy):
			status = http.StatusServiceUnavailable
		case errors.As(err, &ce) && ce.Reason == "not_found":
			status = http.StatusNotFound
		}
		s.logf("board: thread %s: %v", id, err)
		p.ThreadErr = "Couldn't read this thread: " + err.Error()
		renderBoard(w, status, p)
		return
	}
	tv := board.BuildThread(t, st.Snapshot, time.Now())
	p.Thread = &tv
	renderBoard(w, http.StatusOK, p)
}

func renderBoard(w http.ResponseWriter, status int, p boardPage) {
	var buf bytes.Buffer
	if err := boardPages.ExecuteTemplate(&buf, "page", p); err != nil {
		openError(w, http.StatusInternalServerError, "This page failed to render.")
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// cardData is one card and the root its links are made from.
type cardData struct {
	board.Card
	Root string
	// Full is the thread page's own card, which links to nothing more.
	Full bool
}

var boardFuncs = template.FuncMap{
	"card": func(root string, c board.Card) cardData { return cardData{Card: c, Root: root} },
	"full": func(root string, c board.Card) cardData { return cardData{Card: c, Root: root, Full: true} },
	"plural": func(n int, one, many string) string {
		if n == 1 {
			return one
		}
		return many
	},
	"label": func(s string) string {
		if s == "" {
			return "Any"
		}
		return s
	},
}

var boardPages = template.Must(template.New("board").Funcs(boardFuncs).Parse(`
{{define "page"}}<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover">
<meta name="robots" content="noindex">
<meta name="referrer" content="no-referrer">
<meta name="color-scheme" content="light dark">
<title>{{.Title}}</title>
<style>
:root { color-scheme: light dark; --bg: #f6f6f4; --fg: #1b1b1a; --dim: #66665f; --card: #fff; --line: #e2e2dc; --accent: #0a62d8;
  --warn-bg: #fff4d6; --warn-fg: #5c4300; --bad: #b42318; --ok: #1d7a3a; --hold: #9a5b00; --chip: #efefeb; }
@media (prefers-color-scheme: dark) { :root { --bg: #121211; --fg: #ececea; --dim: #a0a098; --card: #1c1c1b; --line: #2e2e2c; --accent: #4c94f5;
  --warn-bg: #3a2e0a; --warn-fg: #f5dc94; --bad: #ff8a80; --ok: #6fcf8e; --hold: #f0b45a; --chip: #2a2a28; } }
* { box-sizing: border-box; }
body { margin: 0; background: var(--bg); color: var(--fg); font: 16px/1.45 -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif; -webkit-text-size-adjust: 100%; }
a { color: var(--accent); }
.wrap { max-width: 80rem; margin: 0 auto; padding: 16px 16px 48px; padding-left: max(16px, env(safe-area-inset-left)); padding-right: max(16px, env(safe-area-inset-right)); }
header.top { display: flex; align-items: baseline; gap: 12px; flex-wrap: wrap; }
header.top h1 { font-size: 1.4rem; margin: 0; }
header.top .dim { flex: 1; }
h2 { font-size: .95rem; margin: 24px 0 8px; color: var(--dim); font-weight: 600; text-transform: uppercase; letter-spacing: .04em; }
h2 .n { font-weight: 400; }
.dim { color: var(--dim); font-size: .9rem; }
.banner { background: var(--warn-bg); color: var(--warn-fg); border-radius: 12px; padding: 12px 14px; margin: 12px 0; overflow-wrap: anywhere; }
.banner p { margin: 2px 0; }
form.filter { display: grid; grid-template-columns: 1fr 1fr; gap: 8px; margin: 12px 0 4px; }
form.filter label { display: flex; flex-direction: column; font-size: .8rem; color: var(--dim); gap: 2px; min-width: 0; }
form.filter select, form.filter input { font: inherit; font-size: 16px; padding: 8px; border-radius: 9px; border: 1px solid var(--line); background: var(--card); color: var(--fg); width: 100%; min-width: 0; }
form.filter .q { grid-column: 1 / -1; }
form.filter button { grid-column: 1 / -1; font: inherit; font-weight: 600; padding: 10px; border-radius: 10px; border: 0; background: var(--accent); color: #fff; }
.card { background: var(--card); border: 1px solid var(--line); border-radius: 14px; padding: 12px 14px; margin: 0 0 10px; overflow-wrap: anywhere; }
.card.st-blocked { border-left: 4px solid var(--hold); }
.card.st-failed { border-left: 4px solid var(--bad); }
.meta { display: flex; flex-wrap: wrap; gap: 6px; align-items: center; font-size: .78rem; margin-bottom: 6px; }
.pill { padding: 1px 8px; border-radius: 99px; background: var(--chip); color: var(--dim); }
.pill.state { font-weight: 600; }
.pill.st-blocked { color: var(--hold); } .pill.st-failed { color: var(--bad); } .pill.st-completed { color: var(--ok); } .pill.st-claimed { color: var(--accent); }
.why { font-weight: 600; font-size: .88rem; margin: 0 0 4px; }
.text { white-space: pre-wrap; margin: 0; }
.chips { list-style: none; padding: 0; margin: 8px 0 0; display: flex; flex-wrap: wrap; gap: 4px; }
.chips li { font-size: .76rem; padding: 1px 7px; border-radius: 6px; background: var(--chip); color: var(--dim); font-family: ui-monospace, SFMono-Regular, Menlo, monospace; }
.note { font-size: .88rem; margin: 6px 0 0; }
.note.hold { color: var(--hold); } .note.bad { color: var(--bad); }
.waits { font-size: .88rem; margin: 6px 0 0; }
.waits ul { margin: 2px 0 0; padding-left: 18px; }
.foot { font-size: .8rem; color: var(--dim); margin: 8px 0 0; }
.ms { display: flex; gap: 10px; align-items: baseline; }
.ms .date { font-variant-numeric: tabular-nums; font-weight: 600; white-space: nowrap; }
.ms .late { color: var(--bad); }
.empty { color: var(--dim); }
.replies { list-style: none; padding: 0; margin: 0; }
.reply { border-left: 2px solid var(--line); padding: 4px 0 10px 12px; margin: 0 0 6px; overflow-wrap: anywhere; }
.reply .who { font-size: .82rem; color: var(--dim); margin: 0 0 2px; }
.groups { display: block; }
@media (min-width: 700px) {
  form.filter { grid-template-columns: repeat(4, 1fr) 2fr auto; align-items: end; }
  form.filter .q, form.filter button { grid-column: auto; }
  form.filter button { padding: 9px 16px; }
}
@media (min-width: 1000px) {
  .layout { display: grid; grid-template-columns: minmax(18rem, 24rem) 1fr; gap: 0 28px; align-items: start; }
  .groups { display: grid; grid-template-columns: repeat(auto-fit, minmax(17rem, 1fr)); gap: 0 16px; align-items: start; }
}
</style></head><body><div class="wrap">
<header class="top"><h1>{{if .Thread}}Thread{{else}}Board{{end}}</h1>
<span class="dim">{{with .View}}{{if .HasData}}{{if .ViewerName}}as {{.ViewerName}} · {{end}}read {{.Fetched}}{{end}}{{end}}</span>
{{if .Thread}}<a href="{{.Root}}">Board</a>{{else if .ThreadErr}}<a href="{{.Root}}">Board</a>{{end}}
{{if .Builds}}<a href="{{.Builds}}">Builds</a>{{end}}</header>
{{if .Off}}{{template "off"}}{{else if .Message}}<div class="banner"><p>{{.Message}}</p><p><a href="{{.Root}}">Back to the board</a></p></div>
{{else if .View}}{{template "board" .}}{{else}}{{template "thread" .}}{{end}}
</div></body></html>{{end}}

{{define "off"}}<div class="banner"><p>The board view is off.</p>
<p>Start <code>slipway serve</code> with <code>-board-url</code> set to the board URL <code>vercel board whoami --json</code> prints as <code>board</code>.</p></div>{{end}}

{{define "board"}}{{$root := .Root}}{{with .View}}
{{if .Stale}}<div class="banner" role="alert">{{if .HasData}}<p>Couldn't read the board. The first failed read was {{.StaleFor}}; this is what it said at {{.FetchedAt}}.</p>{{else}}<p>Couldn't read the board yet.</p>{{end}}<p class="dim">{{.Error}}</p></div>
{{else if not .HasData}}<div class="banner"><p>Reading the board. Reload in a few seconds.</p></div>{{end}}
{{if .HasData}}
{{if .Truncated}}<div class="banner"><p>The board has more open tasks than slipway reads in one go. The newest are missing from this page.</p></div>{{end}}
<form class="filter" method="get" action="./">
<label>Channel<select name="channel"><option value="">All</option>{{range .Channels}}<option value="{{.}}"{{if eq . $.View.Filter.Channel}} selected{{end}}>{{.}}</option>{{end}}</select></label>
<label>State<select name="state">{{range $.States}}<option value="{{.}}"{{if eq . $.View.Filter.State}} selected{{end}}>{{label .}}</option>{{end}}</select></label>
<label>Kind<select name="kind"><option value="">Any</option>{{range .Kinds}}<option value="{{.}}"{{if eq . $.View.Filter.Kind}} selected{{end}}>{{.}}</option>{{end}}</select></label>
<label>Group by<select name="group">{{range $.Groups}}<option value="{{.}}"{{if eq . $.View.Filter.Group}} selected{{end}}>{{.}}</option>{{end}}</select></label>
<label class="q">Text<input type="search" name="q" value="{{.Filter.Q}}" placeholder="Search tasks" autocapitalize="off"></label>
<button type="submit">Show</button>
</form>
<div class="layout"><div class="side">
<h2>Needs you <span class="n">{{len .NeedsYou}}</span></h2>
{{range .NeedsYou}}{{template "card" (card $root .)}}{{else}}<p class="empty">Nothing waits on you.</p>{{end}}
<h2>Milestones <span class="n">{{len .Milestones}}</span></h2>
{{range .Milestones}}<div class="card ms"><span class="date{{if .Late}} late{{end}}">{{.Date}}</span><span><a href="{{$root}}t/{{.ID}}">{{.Text}}</a><br><span class="dim">{{.Due}} · #{{.Channel}}</span></span></div>{{else}}<p class="empty">No milestones.</p>{{end}}
</div><div class="main">
<h2>Tasks <span class="n">{{.Shown}}</span></h2>
{{if not .Groups}}<p class="empty">No tasks match.</p>{{end}}
<div class="groups">{{range .Groups}}<section><h2>{{.Name}} <span class="n">{{len .Cards}}</span></h2>{{range .Cards}}{{template "card" (card $root .)}}{{end}}</section>{{end}}</div>
</div></div>
{{end}}{{end}}{{end}}

{{define "card"}}<article class="card{{if .State}} st-{{.State}}{{end}}">
<div class="meta">{{if .State}}<span class="pill state st-{{.State}}">{{.State}}</span>{{end}}{{if .Kind}}<span class="pill">{{.Kind}}</span>{{end}}<span class="dim">#{{.Channel}}</span></div>
{{if .Why}}<p class="why">{{range $i, $w := .Why}}{{if $i}} · {{end}}{{$w}}{{end}}</p>{{end}}
<p class="text">{{.Text}}</p>{{if .Cut}} <a href="{{.Root}}t/{{.ID}}">Read all</a>{{end}}
{{if .Labels}}<ul class="chips">{{range .Labels}}<li>{{.Key}}={{.Value}}</li>{{end}}</ul>{{end}}
{{if .Blocked}}<p class="note hold">Held: {{.Blocked}}</p>{{end}}
{{if .WaitsOn}}<div class="waits">Waits on<ul>{{range .WaitsOn}}<li>{{if .Known}}<a href="{{$.Root}}t/{{.ID}}">{{.Text}}</a> <span class="dim">{{.State}}</span>{{else}}a task this page doesn't have{{end}}</li>{{end}}</ul></div>{{end}}
{{if .ClaimedBy}}<p class="note">Claimed by {{.ClaimedBy}} {{.ClaimUntil}}</p>{{end}}
{{if .For}}<p class="note">For {{.For}}</p>{{end}}
{{if .Reason}}<p class="note bad">{{.Reason}}</p>{{end}}
{{if .Result}}<p class="note">Result: {{.Result}}</p>{{end}}
{{if .Date}}<p class="note">{{.Date}} · {{.Due}}</p>{{end}}
<p class="foot">{{.Author}}{{if eq .AuthorKind "agent"}} (agent){{end}} · {{.Age}}{{if not .Full}} · <a href="{{.Root}}t/{{.ID}}">{{if .Replies}}{{.Replies}} {{plural .Replies "reply" "replies"}}{{else}}Open{{end}}</a>{{end}}</p>
</article>{{end}}

{{define "thread"}}
{{if .Stale}}<div class="banner" role="alert"><p>Couldn't refresh the board (the first failed read was {{.StaleFor}}), so what this task waits on may be out of date.</p></div>{{end}}
{{if .ThreadErr}}<div class="banner" role="alert"><p>{{.ThreadErr}}</p></div>{{end}}
{{with .Thread}}{{template "card" (full $.Root .Root)}}
<h2>Replies <span class="n">{{len .Replies}}</span></h2>
<ol class="replies">{{range .Replies}}<li class="reply"><p class="who">{{.Author}}{{if eq .AuthorKind "agent"}} (agent){{end}} · {{.Age}}{{if .Edited}} · edited{{end}}</p><p class="text">{{.Text}}</p>{{if .Labels}}<ul class="chips">{{range .Labels}}<li>{{.Key}}={{.Value}}</li>{{end}}</ul>{{end}}</li>{{else}}<li class="empty">No replies.</li>{{end}}</ol>
{{end}}{{end}}
`))
