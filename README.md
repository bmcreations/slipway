# slipway

slipway keeps the development builds of your iOS and Android apps on your Mac
and gives each one an install link you can open on a phone. Open the link on an
iPhone and tap Install, and iOS installs the IPA over the air. On an Android
phone the link downloads the APK.

It replaces the one-off script that builds an app, zips it into an IPA, writes
a `manifest.plist` and serves a folder over HTTPS until someone stops it.

- **`slipway build`** runs in your shell, in the app's repository. It reads
  `.slipway.json`, builds the app, packages it, uploads it, then fetches its
  install link the way a phone would before it prints the link and a QR code.
- **`slipway serve`** stores the builds and serves two listeners. The API and
  the Builds page are on loopback. The install links are on your tailnet, over
  HTTPS with the tailnet certificate, and that listener serves nothing else.
- **The Builds page** lists each project's builds with their branch, commit,
  version and signing. From it you can copy a link, show its QR code, read the
  build log, pin a build so it is never pruned, or delete it. It also shows a
  feed of work in progress that other tools write to.
- **loupe**: when [loupe](https://github.com/bmcreations/loupe) runs on the same
  Mac, slipway registers as a loupe extension, and the Builds page opens from
  loupe's drawer behind loupe's token.
- **The board view**: with `-board-url`, `slipway serve` shows a Vercel Board
  at `/board/`, and as a read-only link a phone on the tailnet opens: what
  needs you, milestones, and tasks grouped by state, channel or kind. It reads
  through the `vercel` CLI and never writes to the board.
- **The board mirror**: `slipway board mirror` copies an app's board channel
  to its GitHub issues, when the app's `.slipway.json` asks for it. It prints
  what it would open and close first, holds back tasks that name tailnet
  hosts or other channels, and `-apply` acts only on a plan you made, labelling
  each task it copied so it isn't opened twice.
- **`slipway mcp`** is an MCP server, so Claude Code, Codex, Grok Build or any
  other MCP client can start builds, wait on them, list, pin, rekey or delete
  builds, and get the board link, as tools.
- **The `/install` skill** lets a Claude Code or Grok Build session build an
  app and hand back its link, and optionally install it on a device loupe
  drives.

## Quick start

You need Go 1.26, Xcode for iOS builds, and a Mac on a
[Tailscale](https://tailscale.com) tailnet with HTTPS certificates turned on.

```sh
git clone https://github.com/bmcreations/slipway && cd slipway
go install ./cmd/slipway

# A certificate for this Mac's tailnet name.
tailscale cert mac.example.ts.net

slipway serve \
  -public-url https://mac.example.ts.net:18471 \
  -cert mac.example.ts.net.crt -key mac.example.ts.net.key
```

Then add a `.slipway.json` to an app's repository:

```json
{
  "version": 1,
  "name": "example",
  "label": "Example",
  "ios": {
    "scheme": "Example",
    "project": "Example.xcodeproj",
    "team": "ABCDE12345"
  }
}
```

and build it from anywhere in that repository:

```sh
slipway build
```

It ends with `OK https://mac.example.ts.net:18471/i/...`. Open that link on a
phone on the same tailnet.

## Docs

- [Running the server](docs/serve.md): flags, the two listeners, certificates,
  starting it at login.
- [`.slipway.json`](docs/config.md): the recipe for an app's builds.
- [`slipway build`](docs/build.md): what it runs, how it packages, how it
  checks the link.
- [Installing on a phone](docs/installing.md): what an iPhone and an Android
  phone need.
- [HTTP API](docs/api.md): the routes the page and the CLI use, and the status
  feed.
- [loupe](docs/loupe.md): registering as an extension, and installing on a
  device loupe drives.
- [Board view](docs/board.md): what it shows, the phone link, and which
  `vercel board` commands it runs.
- [MCP server](docs/mcp.md): registering `slipway mcp` with a client, its
  tools, and builds as jobs.
- [The `/install` skill](docs/skill.md).
- [Security](docs/security.md): what an install link and the board link
  grant, and what the loopback API trusts.

## License

Apache 2.0. See [LICENSE](LICENSE).
