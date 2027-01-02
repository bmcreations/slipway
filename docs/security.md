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

Under `/i/` the listener answers only `GET` and `HEAD`. It also serves the
build page under `/c/<key>/` ([below](#the-build-page)). Every other path is a
404, including the Builds page and the loopback API.

## The loopback API

The API listener (`127.0.0.1:18470`) has no token, so any process running on
the Mac can list builds, read their keys, upload or delete, and start a build
of any repository serve was started with `-project` for. That is the same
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

Slipway reads Loupe’s token to register and, in managed mode, to read the TLS paths. It never forwards that token, and
nothing slipway serves contains it.

## Builds

`slipway build` runs `.slipway.json`'s commands in your shell, as you. Review
a `.slipway.json` change as you would a Makefile change.

`slipway serve` runs `slipway build` too, as a job, when `POST /api/jobs` asks
(see [api.md](api.md#build-jobs)). It runs as the user serve runs as, with
a filtered environment.

Managed Slipway captures Loupe’s token and removes every `LOUPE_*` variable
at startup. Both modes strip `LOUPE_*` and `SLIPWAY_NTFY_TOKEN` from build
jobs and Git subprocesses, including hooks. Running `slipway build` directly
in a shell keeps that shell’s environment.

**This isn’t a sandbox.** A build runs as your user and can still read
Loupe’s token file. Only allow repositories whose code you trust.
No HTTP route edits the project list. Otherwise anyone with Loupe’s
token could choose a repository and run its commands on the Mac.

Both modes lock the data directory before opening the store. If another
copy holds the lock, standalone exits. Managed Slipway reports the owner’s
PID, refuses writes and retries every 30 seconds. Older binaries don’t
take this lock. Stop them before switching modes.

- **Only listed repositories.** A job names a project, and serve builds it
  only if that directory appears in managed `projects` or standalone `-project`. Both
  sides are compared after resolving symlinks, as whole paths, never by
  prefix. An empty list refuses every job. A request can't name a
  config file, a command or an upload server: each job uploads to the serve
  that ran it, whatever the repository's `server` says.
- **Checked inputs.** `ref` must name a commit (`git rev-parse --verify`) and
  can't start with `-`; `configuration` must look like an Xcode configuration
  name; an unknown field in the request is refused.
- **Refs build in a throwaway worktree.** A job with a `ref` checks the commit
  out, detached, in its own worktree under serve's `-worktrees` directory,
  and removes it when the job ends. The repository's own working tree and
  branch are never touched. Files git doesn't track are not in that
  worktree unless `.slipway.json` lists them under `worktree.copy`; serve
  copies those from the `-project` directory, refuses a path that leaves
  it, and won't write through a symlink out of the worktree.
- **The same reach as the API.** The job routes sit behind the loopback,
  `Host` and `X-Slipway-Request` checks above, so a process on the Mac can
  start a build of a listed repository, and so can anyone who holds loupe's
  token when loupe proxies slipway's API. A listed repository's
  `.slipway.json` is code serve will run. Off the Mac, the build page's link
  grants the same, below.

`slipway mcp`'s build tools call that job API, so an MCP client that can call
`build` can build any listed repository. A client set to approve every tool
will start builds without asking.

The server checks each upload before keeping it: an IPA must be a zip holding
`Payload/<name>.app/Info.plist` and no AppleDouble (`._`) files, an APK a zip
with `AndroidManifest.xml` at its root. slipway never unpacks an upload; it
serves the file as it arrived.

## The build page

The build page at `https://<public host>/c/<key>/` (see [remote.md](remote.md))
is the only thing off loopback that starts a build. Its key is 128 random bits
like an install key, kept 0600 in `remote.key`, and it is the only credential.
Whoever has the link and can reach the tailnet listener can build any `-project`
repository at any branch or commit it has, cancel jobs, read their logs, and
subscribe a device to notifications. A ref build runs the `.slipway.json` at
that commit, so this is running commands on the Mac as you, chosen by whoever
can commit to a listed repository. A leaked install link gives away one build;
a leaked page link lets someone run builds on the Mac. `slipway remote rekey`
replaces the key.

The page doesn't open the loopback API to the tailnet. It has its own routes
(see [api.md](api.md#the-build-pages-routes)), narrower than `POST /api/jobs`. A
request names a project by an id from the page's list, never a path. A job takes
only `project`, `ref` and `platform`, with the loopback API's `ref` checks, and
the install link is always verified. `git fetch` runs only when serve was
started with `-remote-fetch`. Projects and jobs come back without the Mac's
paths, but the build log reaches the page with only the home directory written
as `~`.

A wrong key gets the same 404 as any unknown path and counts toward the same
limit of 5 a minute as install keys. Writes need what the loopback API needs,
`X-Slipway-Request: 1`, and on top of it an `Origin`, when the browser sends
one, of the page's own origin, and a `Sec-Fetch-Site`, when sent, of
`same-origin`. OPTIONS is refused and no CORS header is sent. The page's
Content-Security-Policy allows only its own scripts, styles, images, manifest
and service worker, and connections to its own origin.

## Notifications

A Web Push subscription's endpoint comes from the browser, so without a check
anyone with the page key could have serve POST to any URL. serve sends only to
the push services' hosts and their subdomains: `push.apple.com`,
`fcm.googleapis.com`, `jmt17.google.com`, `android.googleapis.com`,
`push.services.mozilla.com` and `notify.windows.com`. It sends over HTTPS,
follows no redirect, and keeps at most 32 subscriptions. Each message is
encrypted for the device (RFC 8291), so the push service sees its size and
time, not its text. The text links to the job's view, which carries the page
key, so the phone's notification history holds the key too. Whoever has the
VAPID private key in `push/vapid.json` can send to the subscribed devices.

ntfy has no such encryption. The ntfy server and every subscriber to the topic
see the title, the message, and the `Click` URL with the page key in it. On
ntfy.sh, anyone who knows a topic's name can subscribe to it, so use a long
random name, a topic that needs a token, or your own server. serve reads the
token from a file or `SLIPWAY_NTFY_TOKEN`, never from a flag.

## MCP results

Tool results carry install links, so the links land in the agent's
transcript, and from there in whatever the client sends to its model's
provider and keeps in its session history. A link is a bearer secret for one
build or one project. It still only works from your tailnet, but treat a
transcript that holds one as you would the link itself, and `rekey` a project
whose link went somewhere it shouldn't.
