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
  <rect x="2" y="2" width="60" height="60" rx="13" fill="#232a2e" stroke="#a7c080" stroke-width="4"/>
  <rect x="6" y="6" width="52" height="52" rx="9" fill="#2d363b"/>
  <path d="M10 20.5L13.5 10.5L17 20.5M11.2 17.3H15.8" fill="none" stroke="#f0e6ce" stroke-width="2.6" stroke-linecap="round" stroke-linejoin="round"/>
  <path d="M32 11.6C32 11.6 16.4 26.3 16.4 35.8C16.4 41.9 21.1 45.9 26.0 45.9C28.5 45.9 30.4 44.6 31.5 43.0C31.0 47.0 29.4 50.2 26.3 52.4H37.7C34.6 50.2 33.0 47.0 32.5 43.0C33.6 44.6 35.5 45.9 38.0 45.9C42.9 45.9 47.6 41.9 47.6 35.8C47.6 26.3 32 11.6 32 11.6Z" fill="#92d6a4"/>
  <path d="M54 43.5L50.5 53.5L47 43.5M52.8 46.7H48.2" fill="none" stroke="#f0e6ce" stroke-width="2.4" stroke-linecap="round" stroke-linejoin="round" opacity="0.76"/>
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
      "purpose": "any"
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
