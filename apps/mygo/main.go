// Orbit is the Orbit app for the web, iOS, Android and the desktop: one MyGo UI codebase (internal/app) over the
// Orbit server's API (internal/api).
//
//	go tool mygo dev apps/mygo                     # desktop window
//	go tool mygo dev -web apps/mygo                # browser
//	go tool mygo build -platform android apps/mygo # APK
//	go tool mygo build -platform ios apps/mygo     # needs macOS and Xcode
package main

import (
	"log"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"github.com/coollabsio/orbit/apps/mygo/internal/app"
	"github.com/coollabsio/orbit/apps/mygo/internal/platform"
)

// version is set by release builds: -ldflags "-X main.version=1.2.3".
var version = ""

func main() {
	a := app.New(app.Options{
		Store:         platform.NewStore(),
		Native:        platform.Native,
		FixedServer:   platform.FixedServer(),
		DefaultServer: platform.DefaultServer(),
		Version:       version,
	})
	mygo.App.WhenReady(func() {
		mygo.NewWindow(mygo.WindowOptions{Title: "Orbit", Width: 420, Height: 820, Content: ui.View(a.View)})
	})
	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
}
