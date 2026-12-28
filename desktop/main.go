// Upcast Desktop — the 1:1 visible version of the server UI: a native
// window (no webpage) that looks like the old Videostream
// desktop app and drives the Upcast server's keystone API.

package main

import (
	"bytes"
	"flag"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"os"
	"os/exec"

	"gioui.org/app"
	"gioui.org/op"
	"gioui.org/unit"
)

func loadAssetPNG(name string) *image.Image {
	b, err := assetFS.ReadFile("assets/" + name)
	if err != nil {
		panic(err)
	}
	img, _, err := image.Decode(bytes.NewReader(b))
	if err != nil {
		panic(err)
	}
	return &img
}

func main() {
	server := flag.String("server", "http://127.0.0.1:5557", "Upcast server URL")
	flag.Parse()
	if v := os.Getenv("UPCAST_URL"); v != "" {
		*server = v
	}

	// macOS packaged app (issue #7): the server ships as a sibling helper
	// inside the bundle; spawn + supervise it so the first-run Local-Network
	// and ~/Downloads permission prompts are attributed to Upcast.app, not a
	// headless process. Off-mac and non-bundle layouts are no-ops, and an
	// already-running server (dev) always wins.
	var serverChild *exec.Cmd
	if c, err := spawnBundledServer(*server); err != nil {
		fmt.Fprintf(os.Stderr, "upcast-desktop: bundled server: %v\n", err)
	} else {
		serverChild = c
	}

	a := newApp(*server)
	a.boot()
	// The window invalidates after every frame — the app renders
	// continuously so async state (polls, loads) reaches the screen.
	_ = a

	go func() {
		var ops op.Ops
		w := new(app.Window)
		w.Option(
			app.Title("Upcast"),
			app.Size(unit.Dp(windowW), unit.Dp(windowH)),
			app.MinSize(unit.Dp(940), unit.Dp(600)),
		)
		for {
			switch e := w.Event().(type) {
			case app.DestroyEvent:
				// Shut the bundled server child down with the GUI (issue #7).
				if serverChild != nil {
					stopBundledServer(serverChild)
				}
				return
			case app.FrameEvent:
				gtx := app.NewContext(&ops, e)
				a.layoutRoot(gtx)
				e.Frame(&ops)
				// Render continuously: async state (status polls, load
				// completions) must reach the screen without a pointer
				// event. This also drives the loading spinner.
				w.Invalidate()
			}
		}
	}()

	app.Main()
}
