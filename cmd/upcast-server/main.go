// upcast-server - the server. This is the binary the macOS .app bundles as Contents/Helpers/
// upcast-server: the GUI launches it as a child process so the first-run
// Local-Network and ~/Downloads permission prompts are attributed to
// Upcast.app instead of a headless process (issue #7). It is also the
// standalone server binary for Linux/Windows and dev runs.
//
// It listens on 5557 (web app, keystone API, media) and on 5556, where a new
// server tells an old one to go (/terminate).
package main

import (
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/config"
	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/DigitalCyberSoft/upcast/internal/media/localhls"
	"github.com/DigitalCyberSoft/upcast/internal/media/transcode"
	"github.com/DigitalCyberSoft/upcast/internal/server"
	"github.com/DigitalCyberSoft/upcast/internal/session"
	"github.com/DigitalCyberSoft/upcast/internal/store"
)

func main() {
	cfg := config.Load()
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
	// non-zero when a listener failed, so a supervisor sees the failure
	// (systemd Restart=on-failure treats exit 0 as a clean stop).
	shutdown := func(code int) {
		log.Infof("upcast:main", "shutting down")
		mgr.Close()
		// mgr.Close() unloads each session's media, but that teardown is async
		// and would race os.Exit - so ffmpeg encoders were reparented (orphaned)
		// on every restart. StopAll synchronously kills every live transcode and
		// waits for it to exit before we leave.
		transcode.StopAll()
		// The local "This device" / APK HLS transcoder (internal/media/localhls) runs
		// its own ffmpeg per session, NOT through the cast pipeline above, so it needs
		// its own synchronous teardown here or those encoders orphan on restart too
		// (and a throttle-paused one would linger stopped, never reaching EOF).
		localhls.StopAll()
		_ = st.Close()
		os.Exit(code)
	}

	app := server.NewApp(mgr.ResolveMedia, func() { shutdown(0) })
	app.ResolveFile = mgr.ResolveFile
	app.PreferredAudioLanguage = mgr.PreferredAudioLanguage
	// Remote subtitle source for the local player (issue #100). Disabled unless
	// the user opts out of offline mode, so the default makes no outbound call.
	app.OpenSubtitles = mgr.OpenSubtitles()
	// Issue #108: the "Report a problem" diagnostics bundle draws its live server
	// state (version, library/scan summary, cast devices, session, feature flags,
	// and the secret values to redact) from the session manager.
	app.Diagnostics = mgr.Diagnostics
	// Issue #32: the gate is default-off (localhost-only); PublishLAN flips
	// UI/read/control/lifecycle tiers for LAN (and Tailscale) callers. Without
	// this line UPCAST_PUBLISH_LAN is read into config but never applied, so
	// the standalone server binary refused every non-loopback request.
	app.PublishLAN = cfg.PublishLAN
	// Issue #101: wire the #39 keystone authorizer into the whole-mux access
	// gate so a remote client holding a valid manage-folders key passes the
	// outer TierManage check (otherwise loopback-only). Keyless/revoked/expired
	// remote callers still get 403 - AuthorizeManage reuses the same authorize()
	// the inner keystone gate uses, so the two layers cannot drift.
	app.AuthorizeElevated = mgr.Keystone().AuthorizeManage
	mainMux := app.MainHandler(mgr.Keystone().RegisterRoutes)
	compatHandler := app.CompatHandler()

	mainSrv := &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.Port),
		Handler:           mainMux,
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
	log.Infof("upcast:main", "upcast %s listening on :%d (UI+API) and :%d (compat)", cfg.Version, cfg.Port, cfg.CompatPort)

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
