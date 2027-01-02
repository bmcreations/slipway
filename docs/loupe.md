# Slipway in Loupe

Run `loupe ext add slipway` on the Mac and open **Builds** from Loupe’s
drawer. Loupe starts Slipway and picks a loopback API port. If 18470 is
taken, the page shows the `SLIPWAY_SERVER` value to export in your shell.

For the shell commands, run `go install ./cmd/slipway` in the Slipway
checkout. To stamp either binary, pass
`-ldflags "-X github.com/bmcreations/slipway/internal/cli.version=v1.2.3"`
to `go build`.

## Projects

A fresh install accepts uploads but refuses all jobs and returns 404 for
the remote build page. To allow a repository, run these commands on the Mac
from the directory holding its `.slipway.json`.

```sh
slipway projects add .
slipway projects list
loupe ext add slipway
slipway remote link
```

Use `slipway projects remove .` to revoke access. Paths are absolute with
symlinks resolved. If you already deleted the repository, pass the path
from `slipway projects list` to `slipway projects remove`. Run
`loupe ext add slipway` after each change to restart the extension and read
the new settings.

Managed Slipway creates `~/Library/Application Support/slipway/config.json`
with mode 0600 and these defaults.

```json
{
  "projects": [],
  "publicPort": 18471,
  "keep": 10,
  "remoteFetch": false,
  "ntfy": "",
  "ntfyTokenFile": ""
}
```

`keep` counts unpinned builds per project and platform. Enable `remoteFetch`
to let the remote page run Git fetch. Set `ntfy` to a topic URL and optionally
`ntfyTokenFile` to a file holding its token. See [notifications](remote.md).
A bad config leaves jobs off and shows the error on **Builds**. If a project
or notification setting fails validation, install links can still use an
explicit `publicPort`. Slipway leaves links off if it can't parse the file
or determine a safe port. Standalone `serve` ignores this file and uses its flags.

## Install links

Start Loupe with absolute paths to its Tailscale certificate and key.
Slipway reads the paths from Loupe and serves HTTPS on the Mac’s tailnet
address, for example `https://my-mac.tailnet-0000.ts.net:18471`. Only
`/i/` install links and the keyed `/c/` build page use that listener.
Keep renewing the pair as usual. Slipway checks for changes on connections
every five seconds and asks Loupe for the current paths every 30 seconds.

When links are off, uploads, local jobs and **Builds** still work.
`slipway build` skips link verification and reports `stored, no install link`.
`slipway remote link` exits 1. The banner, log and `publicStatus.reason`
in `GET /api/builds/projects` explain why.

- Install links are off: loupe is running without TLS. Start it with a Tailscale certificate.
- Install links are off: loupe's certificate isn't for a ts.net name. iOS won't install from it.
- Install links are off: loupe was started with a relative certificate path. Use an absolute one.
- Install links are off: the message names the unreadable or expired file and gives the reason.
- Install links are off: this Mac has no Tailscale address.
- Install links are off: port 18471 is in use. Set `publicPort` in config.json.

Slipway retries every 30 seconds. Stored builds gain links as soon as the
listener is ready.

## Moving from standalone

1. Stop the keep-alive script or LaunchAgent, then stop `slipway serve`.
   Older versions don’t take the data directory lock.
2. **Before the first upload**, match your existing retention setting.
   If you ran `-keep 50`, set `"keep": 50` in the config above. The default
   of 10 could delete older builds. Add any projects you want to build.
3. Run `loupe ext add slipway`, compare the build list and open an old link.
   Keep the same tailnet name and public port for old links to work.

Builds, install keys, the remote page key, push subscriptions and status
stay in the standalone data directory. Worktrees use
`~/Library/Caches/slipway/worktrees`. For an isolated instance,
`SLIPWAY_DATA` overrides the managed directory and puts worktrees under it.
Removing the extension leaves that data in place. To roll back, run
`loupe ext remove slipway` and restart the standalone script.

## The Builds page in loupe

At startup and every 30 seconds after, slipway registers itself as a loupe
extension:

```http
POST https://localhost:18456/api/extensions
Authorization: Bearer <loupe token>

{"name": "slipway", "url": "http://127.0.0.1:18470", "label": "Builds", "page": "/"}
```

loupe keeps a registration for 90 seconds, so the repeat keeps it listed, and
slipway takes it back with `DELETE /api/extensions?name=slipway` when it shuts
down. Registration failures are logged once each time the outcome changes, not
every 30 seconds. `-loupe ""` turns registration off.

loupe then proxies `https://<loupe>/api/ext/slipway/...` to slipway's API
listener, behind loupe's own token, and strips loupe's cookie and token before
forwarding. A loupe build that knows the `page` field lists **Builds** in its
drawer and opens the page inside loupe. An older loupe ignores the field; the
page still works at `https://<loupe>/api/ext/slipway/`.

The page uses only relative URLs, so it works under that prefix and at
`http://127.0.0.1:18470/` alike.

Install links don't go through loupe. iOS's installer sends no cookie and no
token, so loupe would refuse it; links point at slipway's own install
listener.

## Installing on a device

slipway has no route that installs on a device. That would let anyone
who can reach Slipway’s API use Loupe’s device permissions.
Instead the caller installs with its own loupe access:

```sh
slipway build ios -o /tmp/example.ipa
curl -k -X POST -H "X-Loupe-Agent: me" -H "X-Loupe-Session: $SESSION" \
  -H "Authorization: Bearer $(cat ~/Library/Caches/loupe/token)" \
  "https://localhost:18456/api/claims?target=ios:$UDID"
curl -k --data-binary @/tmp/example.ipa \
  -H "X-Loupe-Agent: me" -H "X-Loupe-Session: $SESSION" \
  -H "Authorization: Bearer $(cat ~/Library/Caches/loupe/token)" \
  "https://localhost:18456/api/install?target=ios:$UDID&launch=1"
curl -k -X DELETE -H "X-Loupe-Agent: me" -H "X-Loupe-Session: $SESSION" \
  -H "Authorization: Bearer $(cat ~/Library/Caches/loupe/token)" \
  "https://localhost:18456/api/claims?target=ios:$UDID"
```

`-k` skips the certificate check, which loupe's own clients also skip on
loopback: its certificate names the tailnet host or is self-signed.

A `slipway build ios` IPA is built for devices (`generic/platform=iOS`), so it
installs on an iPhone but not on a simulator. The
[`/install` skill](skill.md) does these steps for a Claude Code session.
