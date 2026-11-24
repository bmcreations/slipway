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
grok mcp doctor      # handshake OK, 11 tools discovered
```

`-server url` picks the API address. Without it the tools use
`SLIPWAY_SERVER`, then `http://127.0.0.1:18470`. A `build` without `-server`
resolves the address the way `slipway build` does, so a `server` in the app's
`.slipway.json` applies.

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
| `build` | Starts a build of the app in `dir`. Returns a job. | destructive |
| `build_status` | Waits for a job and returns its state, the end of its log, and on success the build and its links. | read-only |
| `build_cancel` | Stops a job and every process its build started. | |
| `board_link` | The board view's link, when `slipway serve` runs with `-board-url`. See [board.md](board.md). | read-only |

`build` is marked destructive because an upload prunes the oldest unpinned
builds past the server's `-keep`. A client that asks before destructive tools
will ask before each build; a client set to approve every tool won't ask
before `build`, `rekey` or `delete_build`.

The board link has no rekey tool for that reason: a client approving every
tool could replace it and break the owner's bookmark without asking. Run
`slipway board rekey` instead. For the same reason no tool copies the board to
GitHub: such a client would publish issues without asking. Run
`slipway board mirror` instead.

Every result carries its links as text: the build's page, its install link
(`itms-services://` on iOS, the APK on Android), the file, and for iOS the
manifest.

## Builds are jobs

A real iOS build takes minutes, longer than some clients let a tool call run
(Codex cuts a call off at 60 seconds by default). So `build` starts the build
and returns a job id after a few seconds. A build that fails early, such as no
`.slipway.json` in `dir`, `slipway serve` not running, or an unknown platform,
fails inside that first call.

`build_status` takes the job and `wait_seconds` (default 30, at most 50). It
returns as soon as the job finishes, or when the wait runs out with the job
still `running`. Call it again until the state is `succeeded`, `failed` or
`canceled`.

`build` takes:

- `dir`: the app's repository, as an absolute path. The search for
  `.slipway.json` starts there, as with `slipway build -C`.
- `platform`: `ios` or `android`. Optional when `.slipway.json` has one recipe.
- `configuration`: iOS only, as `slipway build -configuration`.
- `verify`: fetch the link the way a phone would after the upload. Default
  `true`.

Each job runs `slipway build -json` as a child process, so a build behaves as
it does in your shell: the same packaging, the same link check, the same
output. One directory runs one build at a time; a second `build` for the same
`dir` fails while the first runs. Jobs last as long as the MCP session, and the
last 20 finished ones stay readable.

When the client hangs up or `slipway mcp` gets SIGINT or SIGTERM, every
running build is stopped along with every process it started.

## Environment

The build runs with the environment the client gave `slipway mcp`, not your
login shell's. Claude Code and Grok Build started from a terminal pass that
terminal's `PATH` through unchanged; a client started some other way may not.
If a build can't find `xcodebuild`, `aapt2` or the Android SDK, pass what it
needs when you register the server:

```sh
claude mcp add -s user -e ANDROID_HOME=/Users/you/Library/Android/sdk \
  slipway -- /Users/you/go/bin/slipway mcp
grok mcp add -e ANDROID_HOME=/Users/you/Library/Android/sdk \
  slipway /Users/you/go/bin/slipway -- mcp
```

For Codex, add `env = { ANDROID_HOME = "..." }` to its `[mcp_servers.slipway]`
table.

## Installing on a device

slipway doesn't install builds on devices. To put a build on a device loupe
drives, claim the device and install through loupe, as the
[`/install` skill](skill.md) does with `--device`. See [loupe.md](loupe.md).
