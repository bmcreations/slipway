# `.slipway.json`

`.slipway.json` sits in an app's repository and says how to build it.
`slipway build` looks for it in the current directory and each parent up to
the repository root.

Only `slipway build` reads the file: in your shell, or as a build job in
`slipway serve` for a repository serve was started with `-project` for (see
[api.md](api.md#build-jobs)). Treat it like a Makefile: whoever can change it
can run commands as you the next time you, or serve, build it.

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
| `ios`, `android` | at least one | A recipe per platform. |
| `worktree` | | What a serve job with a `ref` needs beyond what git checks out. See [`worktree`](#worktree). |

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

## `worktree`

A serve job with a `ref` builds in a fresh worktree, which holds only what
git tracks. A build that needs an ignored file, such as `local.properties` or
a secrets `.xcconfig`, lists it here:

```json
"worktree": {"copy": ["Configurations/secrets.local.xcconfig"]}
```

| Field | | |
| --- | --- | --- |
| `copy` | | Up to 64 files or directories, relative to the directory holding `.slipway.json`. Each must stay inside that directory and can't be under `.git`. |

serve reads the list from the `.slipway.json` in the `-project` directory,
not from the commit, so it applies to every ref, older ones included. Each
path is copied from that directory into the same place in the worktree,
keeping file modes. A file the commit already has is left as committed, a
path that doesn't exist is logged and skipped, and symlinks inside a copied
directory are skipped. A copy that would land outside the worktree, through
a symlink in the commit, fails the job.
