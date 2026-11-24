# HTTP API

The Builds page and `slipway build` use these routes. They answer on the API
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
  405 with `Allow`. The only redirect is `/board` to `board/`, relative so it
  works under loupe's proxy too.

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
| GET | `/api/builds/projects` | `{"projects": [...], "publicBase": "..."}` |
| GET | `/api/builds/projects/{name}/qr.png` | a QR code of the project link |
| POST | `/api/builds/projects/{name}/rekey` | a new project key; `{"project", "link"}` |
| GET | `/api/status` | `{"sources": [...], "errors": [...]}` |
| PUT, DELETE | `/api/status/{source}` | replace or remove one source's status |
| GET | `/board/` | the board view; see [board.md](board.md) |
| GET | `/board/t/{message id}` | one thread on the board |
| GET | `/api/board` | the last read of the board: `{"snapshot": {...}, "staleSince", "error"}` |
| GET | `/api/board/link` | `{"link": "https://<public host>/b/<key>/"}` |
| GET | `/api/board/qr.png` | a QR code of the board link |
| POST | `/api/board/rekey` | a new board key, so the old link stops working; `{"link"}` |

A project route answers 404 for a name with no builds.

Without `-board-url`, the `/api/board` routes answer 404 with an error saying
how to turn the view on, and `/board/` says the same as a page.
`snapshot` is null until the first read works. `staleSince` and `error` are
there only while reads are failing; `snapshot` then holds the last read that
worked, if one has.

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
