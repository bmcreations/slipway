// Package web holds the pages slipway serves: the Builds page on its API
// listener, and the remote build page (remote.html and the files after it)
// under /c/<key>/ on its public listener. There is no build step: these
// files are served as they are. icons_gen.go draws the icons.
package web

import "embed"

// FS is the pages and their scripts, styles and icons.
//
//go:embed index.html app.js style.css
//go:embed remote.html remote.js remote.css sw.js manifest.webmanifest
//go:embed icon-180.png icon-192.png icon-512.png
var FS embed.FS
