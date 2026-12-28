// Package cast is the native Google Cast (castv2) client for the Upcast
// server. It replaces the browser's chrome.cast path with a direct, native
// connection to the device: mDNS discovery, TLS to the castv2 port, virtual
// CONNECT channels, LAUNCH of the media receiver app, and MEDIA LOAD carrying
// WebVTT subtitle tracks.
//
// The protocol path is proven by the upcast-probe program (a verified Google
// TV Streamer test: BUFFERING -> PLAYING with the device fetching video and
// .vtt over HTTP). This package turns that probe into a production client.
//
// # Overview
//
//	devices, _ := cast.DiscoverWithTimeout(8 * time.Second)
//	if len(devices) == 0 {
//		// no cast device on the LAN
//	}
//	cl := cast.NewClient(cast.WithReceiver(cfg.CastReceiver))
//	go drainEvents(cl.Events())
//	err := cl.Connect(ctx, devices[0]) // TLS + CONNECT + LAUNCH "CC1AD845"
//	sessionID, err := cl.LoadMedia(ctx, cast.LoadMediaRequest{
//		URL:           "http://10.0.0.5:5557/session-1/media?id=123.m3u8",
//		ContentType:   "application/x-mpegurl",
//		StartTime:     12.5, // resume position (currentTime)
//		Autoplay:      true,
//		Tracks:        []cast.Track{/* WebVTT subtitles */},
//		ActiveTrackIDs: []int{1},
//	})
//	cl.Play(); cl.Pause(); cl.Seek(30); cl.SetVolume(0.5); cl.SetMuted(false)
//	st, _ := cl.GetStatus(ctx) // fresh MEDIA_STATUS snapshot
//	cl.Close()
//	cl.Wait()
//
// # Events
//
// Client.Events() delivers typed events: SessionConnected,
// SessionDisconnected, MediaStateChange (IDLE/BUFFERING/PLAYING/PAUSED),
// Progress, Volume and Error. Dispatch with a type switch; the event channel
// must be drained (events are dropped, with a debug log, when the buffer
// overflows).
//
// # RPC wiring (for the integration agent)
//
//	castOpenSession           -> cast.NewClient(cast.WithReceiver(cfg.CastReceiver)) + Connect
//	castCloseSession          -> Client.Close() + Wait()
//	castHasSession            -> Client.IsConnected() (or Client.Status().Connected)
//	castLoadMedia             -> Client.LoadMedia(ctx, LoadMediaRequest)
//	castPlay / castPause      -> Client.Play() / Client.Pause()
//	castSeekSeconds           -> Client.Seek(seconds)
//	castSetVolume             -> Client.SetVolume(level)
//	castSetMuted              -> Client.SetMuted(muted)
//	castGetDuration           -> Client.Status().Duration
//	castGetCurrentTime        -> Client.Status().CurrentTime
//	castIsPlaying             -> Client.Status().PlayerState == "PLAYING"
//	castIsMuted / castGetVolume -> Client.Status().Muted / VolumeLevel
//	castGetValidIpRoute       -> cast.LocalIP(deviceAddr)
//	castGetMediaProfile       -> active device's profile (model/eureka
//	                            table, refs #47 - default receiver profile
//	                            only as the conservative fallback), with the
//	                            AC3 5.1 passthrough surround profile still
//	                            selected when the surround policy is "ac3" and
//	                            the connected device is video-capable (issue #3;
//	                            see session.receiverMediaProfile)
//
// Session events map onto the UI's BackgroundMethods events:
// castSessionConnected/SessionDisconnected, castPlaying/Paused/Buffering/
// Complete (MediaStateChange), castProgress (Progress), castVolume (Volume),
// castError (Error), castReady (first SessionConnected after startup).
//
// # MANUAL TEST - real device
//
// To try this package against a TV of your own, use a tiny program (drop it in
// cmd/castsmoke):
//
//	devs, _ := cast.DiscoverWithTimeout(8 * time.Second)
//	// or: dev, _ := cast.DeviceFromAddr("192.168.1.114:8009")
//	cl := cast.NewClient()
//	go func() { for ev := range cl.Events() { fmt.Printf("%T %+v\n", ev, ev) } }()
//	cl.Connect(context.Background(), devs[0])
//	localIP := cast.LocalIP(devs[0].Addr)
//	cl.LoadMedia(context.Background(), cast.LoadMediaRequest{
//	URL:         "http://" + localIP + ":34455/test-clip.mp4",
//	ContentType: "video/mp4",
//	Autoplay:    true,
//	Tracks: []cast.Track{{
//	TrackID: 1, Type: "TEXT",
//	TrackContentID: "http://" + localIP + ":34455/test-subs.vtt",
//	TrackContentType: "text/vtt", Subtype: "SUBTITLES",
//	Name: "English", Language: "en-US",
//	}},
//	ActiveTrackIDs: []int{1},
//	})
//	cl.Seek(10); cl.Pause(); cl.Play(); cl.SetVolume(0.6); cl.SetMuted(true)
//	time.Sleep(30 * time.Second) // watch MEDIA_STATUS events stream in
//	cl.Close()
//
// Expected on the TV: clip plays with subtitles; pausing/seek/volume react
// within a second. Expected events: SessionConnected, MediaStateChange
// (BUFFERING then PLAYING), Progress every ~1s, Volume after set, and a
// MediaStateChange with IdleReason "FINISHED" when the clip ends.
//
// # Session model
//
// A Client is single-use for one session: after Close() a fresh
// Client should be created (castOpenSession should construct a new client).
// Within a session the client reconnects automatically after network drops:
// it re-dials, re-CONNECTs, attaches to the running app when it is still up
// (otherwise relaunches it) and emits SessionConnected with
// Reconnected=true. Media resumes via the GET_STATUS poll loop.
package cast
