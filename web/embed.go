package web

import "embed"

// Assets embeds web/static and web/templates into the Go binary so runtime
// containers can run from scratch without external asset directories.
//
//go:embed static templates
var Assets embed.FS
