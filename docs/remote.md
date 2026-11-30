# Building from a phone

`slipway serve` serves a build page on the install listener, at
`https://<public host>/c/<key>/`. From it, a phone on your tailnet picks a
project and a branch, starts a build on the Mac, follows it, and taps Install
when it's done. serve can also tell the phone when a build ends, by Web Push,
by [ntfy](https://ntfy.sh), or both.

The page is on when serve has at least one `-project`, and it builds those
projects only.

## Opening it

```sh
slipway remote link -qr
```

prints the page's link and a QR code to scan with the phone's camera. The key
is made the first time it's asked for and kept in `remote.key` in serve's data
directory.

The page has:

- **Project**, and **Platform** when the project builds both.
- **Branch**: the repository's local branches, latest commit first, and
  Current checkout, which builds the working tree as it is, uncommitted changes
  included. A branch builds in a worktree of its own (see
  [api.md](api.md#build-jobs)), so files git doesn't track are missing unless
  `.slipway.json` lists them under [`worktree.copy`](config.md#worktree). With
  `-remote-fetch`, a Fetch Branches row runs `git fetch` and adds the remote
  branches.
- **Build**, which starts the job and opens its view: elapsed time, the latest
  log line, the whole log on demand, and Cancel Build. A finished build gets
  Install and Open Install Page.
- **Recent**: the jobs serve keeps, whoever started them: this page,
  `slipway mcp`, or `POST /api/jobs` on loopback.

Jobs live in serve's memory. After a restart, a job's view says the build is no
longer listed, and still opens its install page when the link came from a
notification.

```sh
slipway remote rekey
```

replaces the key. The old link stops working, and so does a Home Screen app
made from it, so every phone has to add the new link again. Rekeying also drops
every Web Push subscription.

## Web Push

iOS sends Web Push only to a web app on the Home Screen (iOS 16.4 or later). On
the phone:

1. Open the link in Safari, tap Share, then Add to Home Screen.
2. Open Build from the Home Screen.
3. Turn on Notify Me When Builds Finish, and allow notifications when iOS asks.
4. Tap Send Test Notification to check that one arrives.

When a job succeeds or fails, serve sends "Example is ready to install" or
"Example build failed" to every subscribed device. Tapping it opens that job's
view. A canceled job sends nothing.

serve makes a VAPID key pair the first time it starts and keeps it in
`push/vapid.json`, with the subscriptions in `push/subscriptions.json`, both
0600 in the data directory. A subscription the push service answers 404 or 410
for is dropped. `-push-subject` is the contact push services see with each
message; it defaults to `-public-url`.

## ntfy

```sh
slipway serve ... -ntfy https://ntfy.sh/<topic>
```

publishes each finished job to that topic, on ntfy.sh or a server of your own:

| Header | Value |
| --- | --- |
| `Title` | `Example is ready to install` or `Example build failed` |
| body | version and build number, branch, platform; for a failure, its first error line |
| `Priority` | `high` |
| `Tags` | `white_check_mark` or `x` |
| `Click` | the job's view on the build page |
| `Actions` | for a success, a view action that opens the build's install page |

A topic that needs a token reads it from the file `-ntfy-token-file` names, or
from `SLIPWAY_NTFY_TOKEN`. There's no flag for the token itself, so it stays out
of `ps` and the LaunchAgent.

The `Click` URL carries the page key, so whoever can read the topic can open
the page. Anyone can subscribe to an ntfy.sh topic whose name they know; use a
long random name, or a server with access control. See
[security.md](security.md#notifications).
