# Installing on a phone

Open the install link on the phone. The phone must be on the same tailnet as
the Mac, since the link's host is the Mac's tailnet name.

## iPhone

Open the link in Safari and tap **Install**. iOS asks to confirm, then installs
in the background; the app appears on the home screen when it is done.

An iPhone installs a development or ad hoc build only when:

- **its UDID is in the build's provisioning profile.** The Builds page shows how
  many devices the profile lists. A phone that isn't in it shows "Unable to
  Install" after the download.
- **Developer Mode is on** (Settings → Privacy & Security → Developer Mode), for
  a development-signed build. Without it the app installs but won't open.
- **the build number is higher than the installed one**, or the same app isn't
  installed. `buildNumber` in [`.slipway.json`](config.md#buildnumber) handles
  this.

How the install works: the page links to
`itms-services://?action=download-manifest&url=<manifest>`. iOS fetches the
manifest, then a `HEAD` and a `GET` of the IPA, from its own installer
process. That process sends no cookies and no `Authorization` header, which
is why the key in the link is the only credential the install listener
checks.

## Android

Open the link and tap **Download**. The phone downloads the APK and offers to
install it. The first time, Android asks you to allow installs from the
browser (Settings → Apps → Special app access → Install unknown apps).

An Android build installs over an existing one only when it is signed with the
same key and its version code isn't lower.

To install on a device that [loupe](loupe.md#installing-on-a-device) drives,
skip the phone: loupe's `/api/install` takes the APK or IPA directly.
