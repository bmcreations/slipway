# HTTP API

The Builds page, `slipway build` and `slipway mcp` use these routes. They answer on the API
listener (`-addr`, default `http://127.0.0.1:18470`) and, through loupe's
proxy, under `/api/ext/slipway/`. Install links are a separate listener; see
[installing.md](installing.md).

## Rules for every route

- **Host.** A `Host` other than `127.0.0.1:<port>`, `localhost:<port>` or
  `[::1]:<port>` gets 421. This stops DNS rebinding.
- **Writes.** Any method other than GET or HEAD must send
  `X-Slipway-Request: 1`, or it gets 403. A cross-site form can't set it.
- **No CORS.** OPTIONS gets 405, and no `Access-Control-*` header is ever sent.
- **Errors** are `{"error": "..."}`. An unknown route is 404; a wrong method is
  405 with `Allow`. No route redirects.

See [security.md](security.md#the-loopback-api) for why.

## Routes

| Method | Path | Answers |
| --- | --- | --- |
| GET | `/`, `/index.html`, `/app.js`, `/style.css` | the Builds page |
| GET | `/api/builds?project=&platform=&limit=` | builds, newest first. Each filter is optional; `limit` must be a positive number. |
| POST | `/api/builds` | upload one build (below). **201** |
| GET | `/api/builds/{id}` | one build |
| DELETE | `/api/builds/{id}` | `{"ok": true}` |
| GET | `/api/builds/{id}/log` | the build log as text; 404 if none was uploaded |
| GET | `/api/builds/{id}/qr.png` | a QR code of the build's page link |
| POST, DELETE | `/api/builds/{id}/pin` | pin or unpin; the build |
| POST | `/api/builds/{id}/rekey` | a new install key, so old links stop working; the build |
| GET | `/api/builds/projects` | `{"projects": [...], "publicBase": "...", "publicStatus": {"ready": true, "reason": ""}}` |
| GET | `/api/builds/projects/{name}/qr.png` | a QR code of the project link |
| POST | `/api/builds/projects/{name}/rekey` | a new project key; `{"project", "link"}` |
| GET | `/api/status` | `{"sources": [...], "errors": [...]}` |
| PUT, DELETE | `/api/status/{source}` | replace or remove one source's status |
| GET | `/api/jobs` | `{"jobs": [...], "projects": [...]}`: build jobs, newest first, and the projects serve builds |
| POST | `/api/jobs` | start a build job (below). **202** |
| GET | `/api/jobs/{id}?wait=` | one job, with the end of its log |
| DELETE | `/api/jobs/{id}?wait=` | cancel a job; the job |
| GET | `/api/jobs/{id}/events` | the job as a stream of server-sent events |
| GET | `/api/remote/link` | `{"link": "..."}`: the build page's link ([remote.md](remote.md)) |
| GET | `/api/remote/qr.png` | a QR code of that link |
| POST | `/api/remote/rekey` | a new page key, dropping every Web Push subscription; `{"link": "..."}` |

A project route answers 404 for a name with no builds. In managed mode,
`GET /api/builds/projects` also returns `configError` when a configuration
error disables jobs and `serverURL` when Loupe assigns a different
loopback address. Use `serverURL` as `SLIPWAY_SERVER` for shell commands.

When install links are off, the remote link and QR routes return 503 with
`publicStatus.reason`. You can still revoke the old key and subscriptions.
`POST /api/remote/rekey` returns `{"link": "", "reason": "..."}` in that
case. With links available, the remote routes return 404 if there are no
projects to build.

### A build

```json
{
  "id": "20261123-045553-ios-local",
  "project": "example",
  "platform": "ios",
  "created": "2026-11-23T04:55:53Z",
  "commit": "6dc6277b…", "branch": "main", "dirty": false,
  "configuration": "Debug",
  "bundleId": "com.example.app", "name": "Example",
  "version": "1.4", "buildNumber": "272",
  "signing": {"kind": "development", "team": "…", "profileName": "…",
              "provisionedDevices": 12, "profileExpires": "2027-03-01"},
  "size": 48213504, "sha256": "…",
  "pinned": false, "hasLog": true,
  "key": "…",
  "links": {
    "page": "https://mac.example.ts.net:18471/i/<key>/",
    "install": "itms-services://?action=download-manifest&url=…",
    "file": "https://mac.example.ts.net:18471/i/<key>/app.ipa",
    "manifest": "https://mac.example.ts.net:18471/i/<key>/manifest.plist"
  }
}
```

Every link is built on `-public-url`. For Android, `install` and `file` are
the same APK link and there is no `manifest`.

### A project

```json
{
  "name": "example",
  "label": "Example",
  "platforms": ["ios", "android"],
  "link": "https://mac.example.ts.net:18471/i/<project key>/",
  "latest": {"ios": { "...a build..." }, "android": { "...a build..." }}
}
```

The project link always shows the newest build of each platform.

## Uploading a build

`POST /api/builds` with a `multipart/form-data` body. Parts, in any order:

| Part | |
| --- | --- |
| `file` | the IPA or APK. Required. |
| `meta` | JSON with the build's fields: `commit`, `branch`, `dirty`, `configuration`, `bundleId`, `name`, `version`, `buildNumber`, `signing`. |
| `log` | the build log as text. Optional, at most 4 MiB. |
| `project`, `platform` | or pass them as query parameters. If both are given they must match. |

The answer is the build plus `"pruned": [ids]`: builds removed because the
project and platform now hold more than `-keep` unpinned builds. `pruned` is
never null.

| Status | Means |
| --- | --- |
| 201 | stored |
| 400 | the request's shape is wrong: a bad project or platform name, query and part disagree, not multipart, meta isn't valid JSON, an unknown part |
| 413 | the app is over `-max-upload` |
| 422 | the file isn't a valid IPA or APK (see [security.md](security.md)), or the log is over 4 MiB |
| 500 | a disk error |

```sh
curl -sS http://127.0.0.1:18470/api/builds?project=example\&platform=ios \
  -H 'X-Slipway-Request: 1' \
  -F file=@Example.ipa \
  -F 'meta={"version":"1.4","buildNumber":"272","configuration":"Debug"}'
```

## Build jobs

`slipway serve` can run `slipway build -json` itself, as a job, for the
repositories it was started with `-project` for. The job runs on the Mac
serve runs on, with serve's environment, and uploads to that serve. With no
`-project`, every job is refused.

`POST /api/jobs` takes one JSON object:

| Field | |
| --- | --- |
| `project` | The directory holding the app's `.slipway.json`, as an absolute path. Required. It must be one of serve's `-project` directories, compared after resolving symlinks. |
| `ref` | A branch, tag or commit. Optional. With one, the commit it names now is checked out, detached, in a new worktree under `-worktrees`, built there, and the worktree is removed when the job ends. Without one, the build runs in `project` as it is, uncommitted changes included. |
| `platform` | `ios` or `android`. Optional when `.slipway.json` has one recipe. |
| `configuration` | iOS only: an Xcode configuration to build instead of the recipe's. An Android recipe names its variant in its own steps. |
| `verify` | Fetch the install link the way a phone would after the upload. Default `true`. |

Any other field is refused. A job with a `ref` builds what git tracks plus
the files `.slipway.json` lists under
[`worktree.copy`](config.md#worktree): other files the repository ignores,
such as `local.properties` or a signing file, are not in the worktree. The
build sees a detached checkout, so its `branch` is empty.

The answer is the job, with `Location: /api/jobs/{id}`:

```json
{
  "id": "jq3k7xvb2mzr5tew4",
  "state": "queued",
  "project": "/Users/you/dev/example",
  "ref": "main", "commit": "6dc6277b…",
  "platform": "ios",
  "verify": true,
  "created": "2026-11-30T13:15:01Z",
  "elapsedSeconds": 0
}
```

`state` is `queued`, `running`, `succeeded`, `failed` or `canceled`. A project
runs one job at a time; the others wait as `queued`, in order. Once the job
has started it carries `started`, once it ends `ended`. A `succeeded` job's
`result` is what `slipway build -json` printed: the build, `pruned`, and the
project's link as `projectLink`. A `failed` job's `error` says how the build
ended, with the last lines of its log. `GET /api/jobs/{id}` adds `logTail`.

`?wait=` on `GET` and `DELETE /api/jobs/{id}` holds the answer up to that many
seconds (0 to 50) for the job to finish. `DELETE` stops the build and every
process it started; a job that already finished is left as it is.

| Status | Means |
| --- | --- |
| 202 | queued |
| 400 | the body's shape is wrong: not one JSON object, an unknown field, no `project`, a bad platform or configuration, or a `ref` that names no commit |
| 403 | `project` isn't one of serve's `-project` directories |
| 404 | no such job. Jobs live in memory: they end when serve restarts, and serve keeps the last 50 finished ones. A serve started without the job API answers 404 for `/api/jobs` too. |
| 429 | 64 jobs are already queued |
| 503 | serve is shutting down |

`GET /api/jobs/{id}/events` is a `text/event-stream` of the job from its
start:

| Event | `data` |
| --- | --- |
| `state` | the job, each time its state changes |
| `log` | one line of the build's log |
| `done` | the finished job, with `result` or `error`; the stream then closes |
| `error` | `{"error": "..."}` when the job was dropped from the kept ones mid-stream; the stream then closes |

A stream opened on a finished job replays its log and sends `done` at once.

```sh
curl -sS http://127.0.0.1:18470/api/jobs -H 'X-Slipway-Request: 1' \
  -d '{"project": "/Users/you/dev/example", "platform": "ios"}'
curl -sSN http://127.0.0.1:18470/api/jobs/<id>/events
```

When serve stops, it cancels every queued and running job, and each open
stream gets its `done` event before serve exits.

When a job succeeds or fails, serve sends its Web Push and ntfy notifications
([remote.md](remote.md)), whether the job came from this API, `slipway mcp` or
the build page. A canceled job sends none.

## The build page's routes

The build page has routes of its own on the install listener, under
`https://<public host>/c/<key>/api/`. They aren't the loopback API: a project
is named by an id, never a path, and a job takes fewer fields.

| Method | Path under `/c/<key>/api/` | Answers |
| --- | --- | --- |
| GET | `config` | `{"push", "vapidKey", "fetch"}`: whether serve sends Web Push, the key to subscribe with, and whether the page may fetch |
| GET | `projects` | `{"projects": [{"id", "name", "platforms"}]}` |
| GET | `projects/{id}/refs` | `{"head", "refs": [{"name", "commit", "date", "remote"}]}`: local branches, latest commit first, and remote ones with `-remote-fetch` |
| POST | `projects/{id}/fetch` | runs `git fetch`, then answers like `refs`. 404 without `-remote-fetch` |
| GET | `jobs` | `{"jobs": [...]}`, newest first |
| POST | `jobs` | `{"project", "ref", "platform"}`, with `project` an id from `projects`; starts a job. **202** |
| GET | `jobs/{id}` | one job, with the end of its log |
| DELETE | `jobs/{id}` | cancel a job; the job |
| GET | `jobs/{id}/events` | the job's event stream, as above |
| POST | `push/subscribe` | keep a `PushSubscription`'s JSON |
| POST | `push/unsubscribe` | drop one, by its `endpoint` |
| POST | `push/test` | send a test notification to one kept subscription |

A job here has `project` as an id and `name` as the app's label, and leaves out
`verify`, `configuration` and `result`. In their place it carries `build`, the
build's version, signing and links while the store keeps it, and `buildKey`.
`POST jobs` refuses any other field with 400, and a project id serve doesn't
have with 403. Every job is verified. The same 429 and 503 apply.

A key that isn't the page's gets the same 404 as any unknown path. A write
needs `X-Slipway-Request: 1`, and when the browser sends them, an `Origin` of
the page's own origin and a `Sec-Fetch-Site` of `same-origin`; otherwise 403.
See [security.md](security.md#the-build-page).

## Status

The page shows a status panel that anything can feed: a CI job, a script, an
agent. Each writer owns one source and replaces it whole with
`PUT /api/status/{source}`:

```json
{
  "version": 1,
  "items": [
    {"id": "pr-12", "kind": "pr", "state": "running",
     "title": "feat: offline mode", "detail": "2 checks left",
     "url": "https://github.com/example/app/pull/12",
     "project": "example"}
  ]
}
```

- `version` must be 1. Unknown fields are refused.
- `id` and `title` are required; `id` is 1 to 100 characters and unique
  within the source.
- `kind`, `state`, `title`, `detail`, `project` and `build` are at most 300
  printable characters. `state` is shown in colour when it is `queued`,
  `running`, `waiting`, `passed`, `failed` or `done`.
- `url` must be http or https.
- At most 200 items and 256 KiB per source.
- A source name is lowercase letters, digits, `.`, `-` or `_`, up to 64
  characters, and not `default`.

`GET /api/status` merges every source. A source whose file can't be read is
left out and named in `errors`.
