package builds

import (
	"bytes"
	"encoding/xml"
)

// Manifest is the plist an itms-services link points at: iOS's installer
// reads it to find the IPA, then fetches that URL itself. Every value is
// XML-escaped; ipaURL must be absolute https, which is what the installer
// accepts.
func Manifest(ipaURL, bundleID, version, title string) []byte {
	var b bytes.Buffer
	esc := func(s string) string {
		var e bytes.Buffer
		_ = xml.EscapeText(&e, []byte(s))
		return e.String()
	}
	if version == "" {
		version = "1"
	}
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>items</key>
  <array>
    <dict>
      <key>assets</key>
      <array>
        <dict>
          <key>kind</key>
          <string>software-package</string>
          <key>url</key>
          <string>` + esc(ipaURL) + `</string>
        </dict>
      </array>
      <key>metadata</key>
      <dict>
        <key>bundle-identifier</key>
        <string>` + esc(bundleID) + `</string>
        <key>bundle-version</key>
        <string>` + esc(version) + `</string>
        <key>kind</key>
        <string>software</string>
        <key>title</key>
        <string>` + esc(title) + `</string>
      </dict>
    </dict>
  </array>
</dict>
</plist>
`)
	return b.Bytes()
}
