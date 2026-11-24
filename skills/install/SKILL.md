---
name: install
description: >
  Build the app in this repository with slipway and give back an install link for a phone,
  or install the build on a device loupe drives. Use when asked for an install link, an OTA
  link, "a build on my phone", or a fresh build on a device without TestFlight. Needs a
  .slipway.json in the repository and `slipway serve` running on this Mac.
user-invocable: true
argument-hint: "[ios|android] [--release] [--device <loupe target>]"
---

# Install a build

## 1. Build and upload

From the repository (a worktree is fine):

```sh
slipway build [ios|android] [-configuration Release] -json -o "$SCRATCH/app.$EXT" > "$SCRATCH/build.json"
```

- Leave out the platform when `.slipway.json` has one recipe. `$EXT` is `ipa`
  for iOS, `apk` for Android. `-o` is only needed for step 3.
- `--release` from the user means `-configuration Release`. Otherwise use the
  recipe's configuration (Debug unless it says otherwise).
- Progress goes to stderr; stdout is one JSON object: the build, with
  `links.page`, `links.install`, `links.file`, and `projectLink`.

If it fails, read the log lines it printed, and the kept log it names. Common
causes:

- **No `.slipway.json`.** Show the user the example in slipway's
  `docs/config.md` and ask before adding one: it decides what runs.
- **`connect: connection refused`.** `slipway serve` isn't running. Tell the user;
  don't start a server yourself.
- **Signing.** A team mismatch, or no profile for the bundle ID. Never add
  `allowProvisioningUpdates` or `-allowProvisioningUpdates` without asking: it
  registers devices and changes profiles in the developer account. If `team`
  reads from the project file and it names no team or several, ask the user
  which team ID to write into `team`.

## 2. Report the link

Give the user `links.page`, and `projectLink` if they want a link that always
opens the newest build. They open it on a phone on the tailnet and tap Install.
Report the build as the JSON gives it: project, platform, branch, commit (and
`dirty`), configuration, version and build number. For iOS also give the
profile kind and how many devices it lists, from `signing`.

Tell the user when it applies:

- iOS installs only on devices in the build's provisioning profile, and a
  development build needs Developer Mode on to open.
- The phone must be on the same tailnet as this Mac.

## 3. Install on a device (`--device`)

Only when asked. The target is a loupe target ID (`ios:<UDID>` or an Android
serial). A `slipway build ios` IPA is a device build, so it does not install on a
simulator.

Claim the target, install, release, with loupe's token and your own
`X-Loupe-Agent` and `X-Loupe-Session` on every call. `-k` because loupe's
certificate names its tailnet host or is self-signed, not `localhost`; loupe's
own clients skip the check on loopback too.

```sh
LOUPE=https://localhost:18456
AUTH="Authorization: Bearer $(cat ~/Library/Caches/loupe/token)"
H=(-k -H "$AUTH" -H "X-Loupe-Agent: claude" -H "X-Loupe-Session: $SESSION_ID")
curl -fsS -X POST "${H[@]}" "$LOUPE/api/claims?target=$TARGET"
curl -sS --data-binary @"$SCRATCH/app.$EXT" "${H[@]}" "$LOUPE/api/install?target=$TARGET&launch=1"
curl -fsS -X DELETE "${H[@]}" "$LOUPE/api/claims?target=$TARGET"
```

- A 409 with `claimedBy` means another session holds the device; with
  `handsOff`, the user marked it off limits. Stop and ask; never force it.
- Release the claim on every path, including a failed install.
- A 422 from the install carries the reason: adb's `INSTALL_FAILED_*` code, or
  CoreDevice's error for an iPhone.

Report the device's name and target ID, and what is on it now: the build's
commit and version, and the install time.
