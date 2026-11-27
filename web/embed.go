// Package web embeds the static dashboard. Serve it with fs.Sub(web.FS, "static").
package web

import "embed"

//go:embed static
var FS embed.FS
