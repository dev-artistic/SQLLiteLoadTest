// Package web embeds the UI (plain HTML/CSS/JS, no build step).
package web

import "embed"

//go:embed static
var FS embed.FS
