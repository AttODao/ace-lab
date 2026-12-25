// Package web embeds the zero-build Everforest Dark Hard v7 single-page application
// served by ace-lab daemon and serve --fixture.
package web

import (
	"embed"
	"fmt"
	"io/fs"
)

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
