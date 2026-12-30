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
	"js/side_session.js",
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

// FaviconSVG is the Ace Lab playing-card Ace of Spades icon served at /favicon.svg.
const FaviconSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64" width="64" height="64">
  <rect x="8" y="4" width="48" height="56" rx="10" fill="#232a2e" stroke="#a7c080" stroke-width="3"/>
  <rect x="12.5" y="8.5" width="39" height="47" rx="6.5" fill="#2d363b"/>
  <path d="M18.5 22.5L21.5 13.5L24.5 22.5M19.5 19.6H23.5" fill="none" stroke="#f0e6ce" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"/>
  <path d="M32 19C32 19 20.5 29.8 20.5 36.8C20.5 41.3 24.0 44.2 27.6 44.2C29.4 44.2 30.8 43.3 31.6 42.1C31.3 45.0 30.1 47.4 27.8 49.0H36.2C33.9 47.4 32.7 45.0 32.4 42.1C33.2 43.3 34.6 44.2 36.4 44.2C40.0 44.2 43.5 41.3 43.5 36.8C43.5 29.8 32 19 32 19Z" fill="#92d6a4"/>
  <path d="M45.5 41.5L42.5 50.5L39.5 41.5M44.5 44.4H40.5" fill="none" stroke="#f0e6ce" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" opacity="0.72"/>
</svg>
`

// WebManifestJSON is the web app manifest served at /manifest.webmanifest.
const WebManifestJSON = `{
  "name": "Ace Lab",
  "short_name": "Ace Lab",
  "start_url": "/",
  "display": "standalone",
  "background_color": "#232a2e",
  "theme_color": "#232a2e",
  "icons": [
    {
      "src": "/favicon.svg",
      "sizes": "any",
      "type": "image/svg+xml",
      "purpose": "any maskable"
    }
  ]
}
`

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
