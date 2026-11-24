# Security

## Install links

An install link is `https://<public host>/i/<key>/`. The key is 128 random bits,
written as 26 lowercase base32 characters, and it is the only thing the
install listener checks. Whoever has a build's link and can reach the
listener can download that build: its page, its manifest, and its IPA or APK.
Nothing else.

- **Keys are per build and per project.** A build's link opens that build. A
  project's link opens its newest build for each platform, so it follows new
  builds. Leaking one build's link doesn't expose the others.
- **Keys can be replaced.** "New link" on the Builds page gives a project a new
  key and the old link stops working. Build links don't change when a
  project's does. Deleting a build ends its link.
- **Keys are stored readable**, 0600 in the data directory, because the page
  shows links again. Anyone who can read your files can read them.
- **Guessing is limited.** After 5 unknown keys in a minute from one address,
  the listener answers 429 to that address until the minute passes. With 128
  bits to guess, the limit only keeps the log quiet.
- **Keys stay out of logs.** A logged path shows only a key's first four
  characters.
- **The pages leak nothing onward.** Install responses carry
  `Cache-Control: no-store`, `Referrer-Policy: no-referrer`,
  `X-Robots-Tag: noindex` and a Content-Security-Policy with no script.

Reach is the second gate. The listener binds the tailnet address, not every
interface, so only devices on your tailnet can open a link. For iOS a third
gate applies: a development or ad hoc build installs only on devices listed in
its provisioning profile. An APK has no such gate; anyone with the link and
tailnet access can install it.

The listener answers only `GET` and `HEAD` under `/i/`, and under `/b/` when
the board view is on. Every other path is a 404, including the page and the
API.

## The board link

With `-board-url` set (see [board.md](board.md)), the same listener serves the
board view at `https://<public host>/b/<key>/`. Its key is made the same way
as an install key, and it is the only check.

- **It reads the whole board.** The page shows what the `vercel` CLI's
  account can read, and `t/<message id>` under the link opens any thread by
  ID, so whoever holds the link and can reach the listener can read every
  channel, private ones included.
- **Testers are on the tailnet too.** Install links go to people testing a
  build, so others may be able to reach the listener. Reaching it isn't
  enough without the board link, but keep the board link out of anywhere an
  install link goes.
- **One key, replaceable.** `slipway board rekey` replaces it, and the old
  link 404s at once. There is no MCP tool for it.
- **Same limits as install links.** A wrong key is a 404 and counts toward the
  5 unknown keys a minute per address. Logs show only the key's first four
  characters. The pages send the same headers, with a Content-Security-Policy
  that allows no script, and board text renders through `html/template`,
  which escapes it.
- **Nothing on the page writes.** The view runs only the CLI's read verbs,
  and the page's filters never reach the CLI. The one board write slipway
  makes is `slipway board mirror -apply`'s: one `github=` label per issue it
  opens.

## The board mirror

`slipway board mirror` copies a channel's tasks to GitHub issues, which may be
public (see [board.md](board.md#copying-a-channel-to-github)). A public issue
can be read and indexed before anyone deletes it, so the mirror errs toward
sending less.

- **Off unless the repository says so.** Only a `board.mirror` block in the
  repository's own `.slipway.json` turns it on, and it names one channel and
  one repository.
- **Text only.** The issue gets the task's text and no labels, IDs, author or
  board links. `@name` loses its `@`.
- **Held, not sent.** Text with a tailnet name or address, a slipway link, a
  board message ID, an email address, the board's URL or another channel's
  name is reported and never sent.
- **Nothing without a plan.** A run without `-apply` changes nothing.
  `-apply` acts only on a plan's entries whose task text still hashes the
  same, and decides each one again from a fresh read.
- **No MCP tool.** An agent can't publish an issue through slipway.

## The loopback API

The API listener (`127.0.0.1:18470`) has no token, so any process running on
the Mac can list builds, read their keys, upload or delete. That is the same
reach as any process that can read your files, which already includes the
keys. The listener refuses to bind a non-loopback address.

Browsers can reach loopback too, so the API refuses what a web page could
forge:

- **DNS rebinding.** A page on `evil.example` could point that name at
  `127.0.0.1` and read the API as same-origin. The API answers only when `Host`
  is `127.0.0.1`, `localhost` or `[::1]` with its own port, and returns 421
  otherwise.
- **Cross-site writes.** A page on another origin can send a form `POST` to
  loopback without asking. The API refuses every method but `GET` and `HEAD`
  unless the request carries `X-Slipway-Request: 1`. A page on another origin
  can't add that header without a CORS preflight, and slipway never answers
  one with `Access-Control-Allow-*`.

## Through loupe

When loupe proxies the page (see [loupe.md](loupe.md)), it serves it on
loupe's origin behind loupe's token, and strips loupe's cookie and token
before the request reaches slipway. The page runs with the viewer's loupe
session, so a bug in the Builds page that ran injected script would act as
the viewer in loupe, and could read loupe's `loupe_token` cookie, which
isn't HttpOnly. The page builds its DOM with `textContent` and never sets
`innerHTML`, so build fields such as the branch or commit subject render as
text.

Loupe passes the browser's `Origin` through, so a proxied request carries
loupe's origin while `Host` is slipway's own address. The API guard checks
`Host` and the `X-Slipway-Request` header, not `Origin`, which is why the
proxied page's writes still pass.

slipway reads loupe's token to register. It never forwards that token, and
nothing slipway serves contains it.

## Builds

`slipway build` runs `.slipway.json`'s commands in your shell, as you. The
server never runs a command. Review a `.slipway.json` change as you would a
Makefile change.

`slipway mcp` runs `slipway build` for the directory a client names, so an MCP
client that can call `build` can run any `.slipway.json` on the Mac, as you.
That is the reach of an agent that can already run a shell command, but a
client set to approve every tool will start builds without asking.

The server checks each upload before keeping it: an IPA must be a zip holding
`Payload/<name>.app/Info.plist` and no AppleDouble (`._`) files, an APK a zip
with `AndroidManifest.xml` at its root. slipway never unpacks an upload; it
serves the file as it arrived.

## MCP results

Tool results carry install links, so the links land in the agent's
transcript, and from there in whatever the client sends to its model's
provider and keeps in its session history. A link is a bearer secret for one
build or one project. It still only works from your tailnet, but treat a
transcript that holds one as you would the link itself, and `rekey` a project
whose link went somewhere it shouldn't.

`board_link` puts the board link in the transcript the same way. It reads the
whole board, so if a transcript holding it went somewhere it shouldn't, run
`slipway board rekey`.
