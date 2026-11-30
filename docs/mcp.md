# MCP server

`slipway mcp` is a stdio MCP server. Any MCP client, such as Claude Code, Codex
or Grok Build, can start it and then build apps, list builds and manage their
links through tools, without the `/install` skill.

The tools call the loopback API, so `slipway serve` has to be running. The
server still starts and lists its tools when it isn't; each tool then fails
with a message naming the address it tried and saying to start
`slipway serve`.

## Registering it

Point the client at the binary by absolute path. A client starts the server
with its own environment, which may not include `~/go/bin` on `PATH`.

Claude Code:

```sh
claude mcp add -s user slipway -- /Users/you/go/bin/slipway mcp
```

Grok Build:

```sh
grok mcp add slipway /Users/you/go/bin/slipway -- mcp
```

Codex, in `~/.codex/config.toml`:

```toml
[mcp_servers.slipway]
command = "/Users/you/go/bin/slipway"
args = ["mcp"]
```

Grok Build also reads Claude Code's `~/.claude.json` and a project's
`.mcp.json`, so the Claude Code registration above already reaches Grok. If
both name a server `slipway`, Grok keeps the one in its own
`~/.grok/config.toml` and drops the other; `grok mcp doctor` shows which.
That also means a Grok set to approve every tool call gets `build`, `rekey`
and `delete_build` from a Claude Code registration, and runs them without
asking (see [Tools](#tools)).

Each of these also takes a project scope (`claude mcp add -s project`,
`grok mcp add -s project`, or `.codex/config.toml` in a trusted project).
slipway's tools take the app's directory as an argument, so one user-scope
registration covers every app.

To check the connection without starting a model session:

```sh
claude mcp list      # slipway: ... - ✔ Connected
grok mcp doctor      # handshake OK, 10 tools discovered
```

`-server url` picks the API address. Without it the tools use
`SLIPWAY_SERVER`, then `http://127.0.0.1:18470`. `build` sends its job to that
same server, and the job uploads to the server that ran it, so a `server` in
the app's `.slipway.json` doesn't apply to it.

## Tools

| Tool | Does | Annotation |
| --- | --- | --- |
| `builds` | Lists builds, newest first. Takes `project`, `platform`, `limit`. | read-only |
| `build_info` | One build by `id`, with its links. | read-only |
| `projects` | Every project, its link and its newest build per platform. | read-only |
| `status` | The work-in-progress feed. | read-only |
| `pin` | Pins a build so it is never pruned, or unpins it with `pinned: false`. | idempotent |
| `rekey` | Gives a build (`id`) or a project (`project`) a new link. The old link stops working. | destructive |
| `delete_build` | Deletes a build and ends its link. | destructive |
| `build` | Starts a build of the app in `dir` as a job in `slipway serve`. Returns the job. | destructive |
| `build_status` | Waits for a job and returns its state, the end of its log, and on success the build and its links. | read-only |
| `build_cancel` | Stops a job and every process its build started. | |

`build` is marked destructive because an upload prunes the oldest unpinned
builds past the server's `-keep`. A client that asks before destructive tools
will ask before each build; a client set to approve every tool won't ask
before `build`, `rekey` or `delete_build`.

Every result carries its links as text: the build's page, its install link
(`itms-services://` on iOS, the APK on Android), the file, and for iOS the
manifest.

## Builds are jobs

The build tools are thin callers of `slipway serve`'s
[job API](api.md#build-jobs): `build` posts a job, `build_status` reads it and
`build_cancel` deletes it. `slipway mcp` runs no build itself. A serve too old
to have the job API makes `build` fail with a message saying so.

A real iOS build takes minutes, longer than some clients let a tool call run
(Codex cuts a call off at 60 seconds by default). So `build` starts the build
and returns a job id after a few seconds. A build that fails early, such as no
`.slipway.json` in `dir`, a repository serve won't build, or an unknown
platform, fails inside that first call.

`build_status` takes the job and `wait_seconds` (default 30, at most 50). It
returns as soon as the job finishes, or when the wait runs out with the job
still `queued` or `running`. Call it again until the state is `succeeded`,
`failed` or `canceled`.

`build` takes:

- `dir`: the app's repository, as an absolute path. The search for
  `.slipway.json` starts there, as with `slipway build -C`, and the directory
  holding it must be one serve was started with `-project` for.
- `ref`: a branch, tag or commit to build in a temporary worktree. Empty
  builds the working tree as it is. See [api.md](api.md#build-jobs) for what a
  worktree lacks.
- `platform`: `ios` or `android`. Optional when `.slipway.json` has one recipe.
- `configuration`: iOS only, as `slipway build -configuration`.
- `verify`: fetch the link the way a phone would after the upload. Default
  `true`.

serve runs one build per project at a time; a second `build` of the same
repository waits as `queued` until the first ends. A job belongs to serve, not
to the MCP session: when the client hangs up, the build goes on, and another
session can read it with `build_status`. serve keeps the last 50 finished
jobs, and stops every running build when it exits.

## Environment

A build runs with `slipway serve`'s environment, not the client's or your
login shell's. A serve started from a terminal has that terminal's `PATH`; one
started by a LaunchAgent has launchd's, which lacks Homebrew and the Android
SDK. If a build can't find `xcodebuild`, `aapt2` or the Android SDK, give serve
what it needs, as [serve.md](serve.md#starting-it-at-login) shows for the
LaunchAgent.

## Installing on a device

slipway doesn't install builds on devices. To put a build on a device loupe
drives, claim the device and install through loupe, as the
[`/install` skill](skill.md) does with `--device`. See [loupe.md](loupe.md).
