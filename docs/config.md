# `.slipway.json`

`.slipway.json` sits in an app's repository and says how to build it, and
whether its board channel is copied to GitHub issues. `slipway build` and
`slipway board mirror` look for it in the current directory and each parent up
to the repository root.

Only those two commands read the file, in your shell. The server never sees
the commands it names. Treat it like a Makefile: whoever can change it can run
commands as you the next time you build.

Unknown fields are refused, so a typo fails before anything builds.

```json
{
  "version": 1,
  "name": "example",
  "label": "Example",
  "ios": {
    "scheme": "Example",
    "workspace": "Example.xcworkspace",
    "team": "ABCDE12345",
    "configuration": "Debug",
    "buildNumber": { "from": "pbxproj", "path": "Example.xcodeproj/project.pbxproj" }
  },
  "android": {
    "steps": [["./gradlew", ":app:assembleDebug"]],
    "apk": "app/build/outputs/apk/debug/*.apk"
  }
}
```

## Top level

| Field | | |
| --- | --- | --- |
| `version` | required | `1`. |
| `name` | required | The project: lowercase letters, digits and dashes, at most 40. It appears in install links and names the project on the Builds page. |
| `label` | | A display name, at most 80 characters. |
| `server` | | The slipway API to upload to. Default: `SLIPWAY_SERVER`, then `http://127.0.0.1:18470`. Plain `http` only to a loopback address; another machine needs `https`. |
| `ios`, `android` | at least one, or `board` | A recipe per platform. |
| `board` | | The repository's board channel. See [`board`](#board). A file with `version`, `name` and `board` but no recipe loads, and `slipway build` says there is nothing to build. |

## `ios`

Set `scheme` and exactly one of `project` and `workspace`, and slipway runs
`xcodebuild` for you:

```sh
xcodebuild build -scheme <scheme> -workspace <workspace> \
  -destination generic/platform=iOS -configuration <configuration> \
  -derivedDataPath <derivedData> \
  DEVELOPMENT_TEAM=<team> CURRENT_PROJECT_VERSION=<buildNumber>
```

then asks `xcodebuild -showBuildSettings` where the `.app` went.

If the repository has its own build script, give `steps` instead, and `app`
for the path of the `.app` they produce. slipway doesn't run `xcodebuild`
then.

| Field | | |
| --- | --- | --- |
| `dir` | | Where commands run, relative to `.slipway.json`. Default: its directory. |
| `scheme` | without `steps` | |
| `project`, `workspace` | one, without `steps` | Relative to `dir`. |
| `team` | | A 10-character team ID, or read from the project file. See below. Passed as `DEVELOPMENT_TEAM`, and the built app's signing team must match it. |
| `configuration` | | Default `Debug`. `slipway build -configuration Release` overrides it for one build. |
| `buildNumber` | | Stamps a fresh build number on each build. See below. |
| `preSteps` | | Commands to run before the build, e.g. to generate a project. |
| `steps` | | Commands that build the app, in place of `xcodebuild`. |
| `app` | with `steps` | The built `.app`, relative to `dir`. |
| `bundleId` | | `built` or empty to take the built app's. Otherwise the built app's bundle ID must equal it. |
| `allowProvisioningUpdates` | | Pass `-allowProvisioningUpdates`. This lets Xcode register devices and change profiles in your developer account, so leave it off unless you want that. |

Each command is an argument list, run without a shell. These placeholders are
replaced in `preSteps`, `steps` and `app`:

| Placeholder | |
| --- | --- |
| `{configuration}` | The configuration for this build. |
| `{derivedData}` | `~/Library/Caches/slipway/derived/<name>/ios`. Kept between builds so they are incremental. |
| `{buildNumber}` | The stamped build number. |
| `{scheme}` | The field of the same name. |
| `{team}` | The team ID, as written in `team` or read from the project file. |

A placeholder with no value, such as `{buildNumber}` without `buildNumber` or
`{team}` without `team`, stops the build rather than expanding to nothing.

A recipe that wraps a build script:

```json
"ios": {
  "team": { "from": "pbxproj", "path": "Example.xcodeproj/project.pbxproj" },
  "buildNumber": { "from": "pbxproj", "path": "Example.xcodeproj/project.pbxproj" },
  "steps": [[
    "./Scripts/build.sh", "-destination", "generic/platform=iOS",
    "-configuration", "{configuration}", "-derivedDataPath", "{derivedData}",
    "CURRENT_PROJECT_VERSION={buildNumber}"
  ]],
  "app": "{derivedData}/Build/Products/{configuration}-iphoneos/Example.app"
}
```

### `team`

Either a team ID, `"team": "ABCDE12345"`, or an object that reads the team
from the project file when each build starts, so the config doesn't repeat it:

```json
"team": { "from": "pbxproj", "path": "Example.xcodeproj/project.pbxproj" }
```

| Field | | |
| --- | --- | --- |
| `from` | required | `pbxproj`: the one team the project's `DEVELOPMENT_TEAM` settings name. |
| `path` | required | Relative to `dir`. |

Empty settings and references such as `$(TEAM_ID)` are skipped. If the
project file names no team, or more than one, the build stops and says which
it found; write the team ID into `team` then.

### `buildNumber`

iOS installs over an app only when the new build number is higher, and a log
exported from the phone names the build that wrote it. `buildNumber` makes
each build's number unique and increasing.

| Field | | |
| --- | --- | --- |
| `from` | required | `pbxproj`: the base is the highest `CURRENT_PROJECT_VERSION` in `path`. |
| `path` | required | Relative to `dir`. |
| `format` | | Default `{base}.{MMDD}.{HHMM}`, e.g. `272.1122.2158`. Digits, dots and the placeholders `{base}`, `{MMDD}`, `{HHMM}`. |

The project file isn't changed. The number goes to `xcodebuild` as
`CURRENT_PROJECT_VERSION`, or to your steps as `{buildNumber}`.

## `android`

| Field | | |
| --- | --- | --- |
| `dir` | | As for iOS. |
| `preSteps` | | |
| `steps` | required | The commands that build the APK. No placeholders. |
| `apk` | required | A glob, relative to `dir`, that must match exactly one file after the steps run. |
| `bundleId` | | As for iOS: the APK's package name must equal it. |

slipway reads the package name, version name and version code from the APK
with `aapt2 dump badging`, from the Android SDK's newest build-tools.

## `board`

Names the repository's channel on the team board, and whether
`slipway board mirror` copies its tasks to GitHub issues. Without `mirror`,
or without a `board` block at all, the mirror copies nothing.

```json
"board": {
  "channel": "app",
  "mirror": {
    "to": "github",
    "repo": "example/app",
    "kinds": { "bug": "bug", "feature": "enhancement" }
  }
}
```

| Field | | |
| --- | --- | --- |
| `channel` | required | The channel's path, such as `app` or `team/app`. Only tasks posted to exactly this channel are copied. |
| `mirror.to` | required | `github`, the only target so far. |
| `mirror.repo` | required | The repository the issues go to, `owner/name`. |
| `mirror.kinds` | | Maps a task's `kind` label to the GitHub label its issue gets. A kind not listed isn't copied. Default: `bug` to `bug`, `feature` to `enhancement`. |

The board's URL isn't here, since it carries the board's ID; the mirror takes
it from `-board-url` or from `slipway serve`. Nothing in the block names
another channel, the board or a person, so the file can sit in a public
repository. What the mirror copies, and what it holds back, is in
[board.md](board.md#copying-a-channel-to-github).
