# `slipway build`

```
slipway build [ios|android] [flags]
```

Run it anywhere in an app's repository. It finds `.slipway.json`, builds one
platform, packages the result, uploads it to slipway, and fetches the new
install link before it prints anything. The platform can be left out when the
recipe has only one.

| Flag | |
| --- | --- |
| `-configuration name` | iOS: build this configuration instead of the recipe's, e.g. `Release`. |
| `-C dir` | Start looking for `.slipway.json` in `dir` instead of the current directory. |
| `-config path` | Use this file instead of looking for one. |
| `-server url` | The slipway API. Default: the file's `server`, then `SLIPWAY_SERVER`, then `http://127.0.0.1:18470`. Plain `http` only to a loopback address; another machine needs `https`. |
| `-v` | Stream the build's output. By default it goes to the log only, and the last lines are printed on failure. |
| `-no-verify` | Skip fetching the install link after the upload. |
| `-json` | Print the upload's answer as one JSON object on stdout: the build, `links`, `pruned`, and `projectLink`. Progress stays on stderr. |
| `-o path` | Also copy the uploaded IPA or APK to `path`. |

The build runs in your shell, with your environment and keychain, so it signs
the way Xcode does when you build by hand. `slipway serve` can also run this
command as a job (see [api.md](api.md#build-jobs)); a job runs with serve's
environment instead, and only for the repositories serve was started with
`-project` for.

## What it does

1. **Asks the server first**, so an unreachable server fails before a
   ten-minute build.
2. **Builds** with the recipe: `preSteps`, then `steps` or `xcodebuild`. Output
   goes to a log file. If the build fails, slipway keeps the log in the temp
   directory and prints its path and last lines.
3. **Reads what was built.** For iOS: the bundle ID, version and build number
   from `Info.plist`, and the signing from `embedded.mobileprovision`: the
   team, the profile's name, kind (development, ad hoc, enterprise) and expiry,
   and how many devices it lists. It refuses an app signed by another team
   than `team`, or with another bundle ID than `bundleId`. For Android: the
   package name and versions from `aapt2 dump badging`. Both record the git
   branch, commit, and whether the tree had changes.
4. **Packages** an iOS app as `Payload/<App>.app` in an IPA with
   `ditto -c -k --norsrc --noextattr --noqtn --keepParent`. `--keepParent`
   puts the `.app` inside `Payload/`; without it the IPA has no `Payload/`
   folder and iOS refuses it. `--norsrc --noextattr` keep AppleDouble `._`
   files out, which also break the install.
5. **Uploads** the IPA or APK with its metadata and the build log, capped at
   the last 4 MiB, to `POST /api/builds`.
6. **Checks the link** without any credential, as a phone fetches it: the
   install page, for iOS the manifest, which must point at the IPA, then a
   `HEAD` of the IPA or APK, whose size must match the file uploaded. A link
   that fails here would fail on the phone. If this Mac can't resolve its own
   tailnet name, the check asks `tailscale` for the address.

It ends with:

```
OK https://mac.example.ts.net:18471/i/<build key>/
  example, ios, 1.4 (272.1122.2158), Debug, development, 12 provisioned devices, main @ 6dc6277b
  install: itms-services://?action=download-manifest&url=...
  latest example build, always: https://mac.example.ts.net:18471/i/<project key>/
```

and a QR code of the first link when the output is a terminal.

The first link opens this build. The last opens the project's newest build for
each platform, so it can be bookmarked on a phone. Each one has its own key;
see [security.md](security.md#install-links).
