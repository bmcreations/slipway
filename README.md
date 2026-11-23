# slipway

slipway keeps the development builds of your iOS and Android apps on your Mac
and gives each one an install link you can open on a phone. A tester taps the
link: an iPhone installs the IPA over the air, and an Android phone downloads
the APK.

It replaces the kind of one-off script that builds an app, zips it into an
IPA, writes a `manifest.plist` and serves the folder over HTTPS until someone
stops it.

This commit is the scaffold. The server, the `slipway build` command, the
Builds page and the `/install` skill land in the first pull request.

## License

Apache 2.0. See [LICENSE](LICENSE).
