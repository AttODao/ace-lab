// Package web embeds the zero-build Everforest Dark Hard v8 single-page application
// served by ace-lab daemon and serve --fixture.
package web

import (
	"embed"
	"fmt"
	"io/fs"
)

// ScriptLoadOrder defines the exact classic <script> execution order for the
// embedded zero-build SPA modules sharing window.AceLab.
var ScriptLoadOrder = []string{
	"js/core.js",
	"js/icons.js",
	"js/markdown.js",
	"js/menus.js",
	"js/file_viewer.js",
	"js/stream_sync.js",
	"js/sidebar_sessions.js",
	"js/view_chat.js",
	"js/cards_evidence_handoff.js",
	"js/view_flow_ops.js",
	"js/view_swarm.js",
	"js/modals.js",
	"js/view_settings.js",
	"app.js",
}

//go:embed static
var embeddedStatic embed.FS

// StaticFS returns the embedded static asset filesystem rooted at static/.
func StaticFS() fs.FS {
	sub, err := fs.Sub(embeddedStatic, "static")
	if err != nil {
		panic(fmt.Sprintf("web: embed sub fs failed: %v", err))
	}
	return sub
}
