# Running the server

`slipway serve` stores builds, runs build jobs for the repositories it lists,
and answers on two listeners:

| Listener | Default | Serves | Who reaches it |
| --- | --- | --- | --- |
| API | `http://127.0.0.1:18470` | the Builds page, `/api/...`, build jobs | processes on this Mac, and loupe's proxy |
| Install links | the address of `-public-url` | `/i/...`, and the build page under `/c/<key>/` | phones on the tailnet |

The API listener has no token. It refuses any address that isn't loopback, and
it refuses requests a browser page could forge (see
[security.md](security.md#the-loopback-api)). The install listener serves
install links and, when serve has a `-project`, the build page
([remote.md](remote.md)). Each link's key is its only credential, so a phone
can install or start a build without signing in to anything.

## Flags

| Flag | Default | |
| --- | --- | --- |
| `-addr` | `127.0.0.1:18470` | API address. Must be loopback. |
| `-public-url` | required | The HTTPS origin install links are built on, e.g. `https://mac.example.ts.net:18471`. Every link and QR code uses it; slipway never builds a link from a request's `Host`. |
| `-public-addr` | the host of `-public-url`, resolved, with its port | Where the install listener binds. Resolving the tailnet name binds the tailnet address only, not every interface. |
| `-cert`, `-key` | required | The certificate and key for `-public-url`'s host. Slipway reads both files in place and reloads a renewed pair. |
| `-data` | `~/Library/Application Support/slipway` | Holds `builds/`, `keys.json`, `status/`, `jobs/`, `remote.key` and `push/`. Created 0700. |
| `-project` | none | A directory holding a `.slipway.json` that build jobs may build. Repeat it for each repository. With none, every job is refused. See [api.md](api.md#build-jobs). |
| `-worktrees` | `~/Library/Caches/slipway/worktrees` | Where a job with a `ref` checks its commit out. Each job's worktree is removed when it ends; ones left by a crash are removed at the next start. |
| `-keep` | `10` | Builds kept per project and platform. Pinned builds aren't counted. |
| `-max-upload` | 2 GiB | Largest IPA or APK an upload may carry. |
| `-loupe` | `https://localhost:18456` | The loupe to register with. `""` turns registration off. |
| `-loupe-token-file` | `~/Library/Caches/loupe/token` | loupe's shared token. `LOUPE_TOKEN` is used instead unless this flag is set. |
| `-remote-fetch` | off | Let the build page run `git fetch` in a project and list its remote branches. |
| `-push-subject` | `-public-url` | The contact push services see with each Web Push, a `mailto:` or `https:` URL. |
| `-ntfy` | none | An ntfy topic URL, such as `https://ntfy.sh/<topic>`, that each finished job is published to. See [remote.md](remote.md#ntfy). |
| `-ntfy-token-file` | `SLIPWAY_NTFY_TOKEN`, if set | A file whose first line is the ntfy access token. The token has no flag of its own, so it stays out of `ps`. |

## A certificate

iOS installs an app only from an HTTPS manifest with a certificate it trusts,
so a self-signed certificate doesn't work. Tailscale issues a publicly trusted
one for the Mac's tailnet name once HTTPS is turned on for the tailnet:

```sh
tailscale cert mac.example.ts.net
# writes mac.example.ts.net.crt and mac.example.ts.net.key
```

The certificate lasts 90 days. Run `tailscale cert` again before it expires,
writing to the same paths. On a new TLS connection Slipway checks for changes
at most once every five seconds and reloads the pair without a restart.

Any port works. An iPhone was tested installing from `:18471` as well as from
`:443`, so slipway doesn't need `tailscale serve` or a privileged port.

## Starting it at login

A LaunchAgent keeps it running. Save this as
`~/Library/LaunchAgents/dev.bmcreations.slipway.plist`, with your own paths:

```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>dev.bmcreations.slipway</string>
  <key>ProgramArguments</key>
  <array>
    <string>/Users/you/go/bin/slipway</string>
    <string>serve</string>
    <string>-public-url</string><string>https://mac.example.ts.net:18471</string>
    <string>-cert</string><string>/Users/you/.config/slipway/mac.example.ts.net.crt</string>
    <string>-key</string><string>/Users/you/.config/slipway/mac.example.ts.net.key</string>
    <string>-project</string><string>/Users/you/dev/myapp</string>
  </array>
  <key>EnvironmentVariables</key>
  <dict>
    <key>PATH</key><string>/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin</string>
    <key>ANDROID_HOME</key><string>/Users/you/Library/Android/sdk</string>
  </dict>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>StandardErrorPath</key><string>/Users/you/Library/Logs/slipway.log</string>
</dict>
</plist>
```

```sh
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/dev.bmcreations.slipway.plist
```

If the tailnet address isn't up yet when launchd starts slipway, the install
listener fails to bind, slipway exits, and `KeepAlive` starts it again.

Build jobs run with serve's environment, and launchd's `PATH` lacks Homebrew
and the Android SDK. `EnvironmentVariables` gives a build what your shell
would; leave it out if serve runs no jobs.

## Storage

Each build is a directory, `builds/<id>/`, holding `meta.json`,
`app.ipa` or `app.apk`, and `build.log` when the upload carried one. Files are
0600. An upload is written to a scratch directory and moved into place when it
is complete, so a failed upload leaves nothing behind.

After each upload slipway prunes the project's builds for that platform down
to `-keep`, oldest first, skipping pinned ones.

`remote.key` holds the build page's key, made the first time the page is
asked for. `push/vapid.json` holds the Web Push key pair, made when serve
first starts, and `push/subscriptions.json` the devices that asked for
notifications. All three are 0600.
