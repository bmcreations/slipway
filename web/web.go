// Package web holds the Builds page that slipway serves on its API
// listener. There is no build step: these files are served as they are.
package web

import "embed"

// FS is the page and its script and styles.
//
//go:embed index.html app.js style.css
var FS embed.FS
