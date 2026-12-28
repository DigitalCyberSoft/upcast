// upcast - the server for a TV: it listens on 5557 (web app, keystone API,
// media) and on 5556, where a new server tells an old one to go (/terminate).
//
// Access (issue #32): the control UI + keystone API are localhost-only by
// default; pass --publish-lan (or set UPCAST_PUBLISH_LAN=1) to opt in to
// LAN/Tailscale callers. Media stays LAN-reachable regardless (the cast
// device pulls it), so casting needs no flag. Folder management
// (/directories*) is loopback-only even when published - the only remote
// escape hatch is a valid elevated manage-folders key (issue #39/#101, now
// wired: App.AuthorizeElevated -> keystone AuthorizeManage).
package main

import (
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/config"
	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/DigitalCyberSoft/upcast/internal/server"
	"github.com/DigitalCyberSoft/upcast/internal/session"
	"github.com/DigitalCyberSoft/upcast/internal/store"
)

func main() {
	publishLAN := flag.Bool("publish-lan", false,
		"publish the control UI/API to LAN callers (default: localhost-only; media is always LAN-reachable)")
	flag.Parse()

	cfg := config.Load()
	if *publishLAN {
		cfg.PublishLAN = true
	}
	log.Init(log.Usual, cfg.Debug)

	st, err := store.Open(cfg.DataDir)
	if err != nil {
		log.Errorf("upcast:main", "cannot open store: %v", err)
		os.Exit(1)
	}
	defer st.Close()

	mgr, err := session.NewManager(cfg, st, nil)
	if err != nil {
		log.Errorf("upcast:main", "cannot build manager: %v", err)
		os.Exit(1)
	}

	// shutdown exits with code: 0 for a requested stop (signal, /terminate),
	// non-zero when a listener failed, so a supervisor sees the failure.
	shutdown := func(code int) {
		log.Infof("upcast:main", "shutting down")
		mgr.Close()
		_ = st.Close()
		os.Exit(code)
	}

	app := server.NewApp(mgr.ResolveMedia, func() { shutdown(0) })
	app.ResolveFile = mgr.ResolveFile
	app.PreferredAudioLanguage = mgr.PreferredAudioLanguage
	// Remote subtitle source for the local player (issue #100). Disabled unless
	// the user opts out of offline mode, so the default makes no outbound call.
	app.OpenSubtitles = mgr.OpenSubtitles()
	// Issue #32: the gate is default-off (localhost-only); PublishLAN flips
	// UI/read/control/lifecycle tiers for LAN callers.
	app.PublishLAN = cfg.PublishLAN
	// Issue #101: wire the #39 keystone authorizer into the whole-mux access
	// gate so a remote client holding a valid manage-folders key passes the
	// outer TierManage check (folder management etc.), which is otherwise
	// loopback-only. Keyless/revoked/expired remote callers still get 403 -
	// AuthorizeManage reuses the same authorize() the inner keystone gate uses.
	app.AuthorizeElevated = mgr.Keystone().AuthorizeManage
	mainHandler := app.MainHandler(mgr.Keystone().RegisterRoutes)
	compatHandler := app.CompatHandler()

	mainSrv := &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.Port),
		Handler:           mainHandler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	compatSrv := &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.CompatPort),
		Handler:           compatHandler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	errCh := make(chan error, 2)
	go func() { errCh <- mainSrv.ListenAndServe() }()
	go func() { errCh <- compatSrv.ListenAndServe() }()
	// Log the effective access mode so the operator can see it: the demo box
	// (192.168.1.41:5557/app) must launch with UPCAST_PUBLISH_LAN=1 (or
	// --publish-lan) to stay phone-reachable.
	mode := "localhost-only"
	if cfg.PublishLAN {
		mode = "published to LAN"
	}
	log.Infof("upcast:main", "upcast %s listening on :%d (UI+API) and :%d (compat); control UI %s (media always LAN-reachable)", cfg.Version, cfg.Port, cfg.CompatPort, mode)

	// Boot registration runs AFTER the listeners are bound (refs #1): keystone
	// construction is network-free, so this is the point where the first-boot
	// discovery-registry POST fires (in its own goroutine). Doing it here - not
	// in NewManager - is what keeps startup <1s on an offline/firewalled box
	// while mobile discovery still gets registered once the server is up.
	mgr.StartKeystone()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	select {
	case s := <-sig:
		log.Infof("upcast:main", "signal %v", s)
		shutdown(0)
	case err := <-errCh:
		log.Errorf("upcast:main", "http server failed: %v", err)
		shutdown(1)
	}
}
