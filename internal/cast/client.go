package cast

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/config"
	"github.com/DigitalCyberSoft/upcast/internal/log"
	"github.com/vishen/go-chromecast/cast"
	pb "github.com/vishen/go-chromecast/cast/proto"
)

// DefaultReceiverAppID is the default media receiver, launched by the probe
// and proven against a real Google TV Streamer.
const DefaultReceiverAppID = "CC1AD845"

// castv2 channel constants.
const (
	senderID   = "sender-0"
	receiverID = "receiver-0"

	nsConnection = "urn:x-cast:com.google.cast.tp.connection"
	nsHeartbeat  = "urn:x-cast:com.google.cast.tp.heartbeat"
	nsReceiver   = "urn:x-cast:com.google.cast.receiver"
	nsMedia      = "urn:x-cast:com.google.cast.media"
)

// appIn reports whether id is in the list (used by the attach path).
func appIn(id string, apps []string) bool {
	for _, a := range apps {
		if a == id {
			return true
		}
	}
	return false
}

// Errors returned by Client operations.
var (
	ErrClosed           = errors.New("cast: client is closed")
	ErrNoSession        = errors.New("cast: no active session")
	ErrNoMedia          = errors.New("cast: no media loaded")
	ErrBusy             = errors.New("cast: a session is already active or reconnecting")
	ErrVolumeOutOfRange = errors.New("cast: volume must be between 0 and 1")
)

const logNS = "upcast:cast"

// nsPos is the high-volume position-tick namespace (issue #106/#14). It is
// deliberately NOT a child of any namespace enabled by default (see
// cmd/*/main.go log.Init), so posf() stays silent in normal operation and only
// prints once the debug level is on (UPCAST_DEBUG=1) - keeping steady-state
// logs readable while a debug run reveals the full position feed end-to-end.
const nsPos = "upcast:pos"

func debugf(format string, args ...interface{}) {
	log.Debugf(logNS, format, args...)
}

// infof records a cast-session lifecycle line (always printed + kept in the
// /diagnostics ring, issue #108). Lifecycle is low-volume, so it stays at info.
func infof(format string, args ...interface{}) {
	log.Infof(logNS, format, args...)
}

// posf records a high-volume position tick, gated behind the debug level via
// the dedicated nsPos namespace (off unless UPCAST_DEBUG=1).
func posf(format string, args ...interface{}) {
	log.Debugf(nsPos, format, args...)
}

// conn is the subset of cast.Conn the client depends on, so tests can fake
// the connection. cast.Conn satisfies it.
type conn interface {
	Start(addr string, port int) error
	MsgChan() chan *pb.CastMessage
	Send(requestID int, payload cast.Payload, sourceID, destinationID, namespace string) error
	Close() error
}

// options holds Client configuration.
type options struct {
	appID             string
	senderID          string
	receiverID        string
	statusInterval    time.Duration
	launchTimeout     time.Duration
	requestTimeout    time.Duration
	reconnectBase     time.Duration
	reconnectMax      time.Duration
	maxReconnects     int           // 0 = retry forever until Close
	livenessTimeout   time.Duration // no inbound traffic for this long -> connection lost
	livenessInterval  time.Duration // how often the liveness monitor checks
	heartbeatInterval time.Duration // how often the client PINGs the receiver (sender heartbeat)
	attachApps        []string      // receiver appIds to attach to instead of launching (session takeover)
	eventsBuf         int
	newConn           func() conn
}

func defaultOptions() options {
	return options{
		appID:             DefaultReceiverAppID,
		senderID:          senderID,
		receiverID:        receiverID,
		statusInterval:    time.Second,
		launchTimeout:     10 * time.Second,
		requestTimeout:    10 * time.Second,
		reconnectBase:     2 * time.Second,
		reconnectMax:      30 * time.Second,
		maxReconnects:     0,
		livenessTimeout:   25 * time.Second, // no inbound traffic (incl. heartbeat PONGs) for this long -> lost
		livenessInterval:  time.Second,
		heartbeatInterval: 10 * time.Second, // sender PINGs every 10s; devices PONG, keeping liveness fed
		eventsBuf:         64,
		newConn:           func() conn { return cast.NewConnection() },
	}
}

// Option configures a Client.
type Option func(*options)

// WithReceiver sets the receiver app id to launch (default CC1AD845, the
// default media receiver; set from config.CastReceiver by
// NewClientFromConfig).
func WithReceiver(appID string) Option {
	return func(o *options) {
		if appID != "" {
			o.appID = appID
		}
	}
}

// WithSenderID overrides the virtual sender id (default "sender-0").
func WithSenderID(id string) Option {
	return func(o *options) {
		if id != "" {
			o.senderID = id
		}
	}
}

// WithStatusPollInterval sets how often GET_STATUS is sent while a media
// session is active (default 1s).
func WithStatusPollInterval(d time.Duration) Option {
	return func(o *options) {
		if d > 0 {
			o.statusInterval = d
		}
	}
}

// WithLaunchTimeout sets the per-step session establishment timeout
// (default 10s).
func WithLaunchTimeout(d time.Duration) Option {
	return func(o *options) {
		if d > 0 {
			o.launchTimeout = d
		}
	}
}

// WithReconnect configures automatic reconnection after a lost connection.
// maxRetries 0 (default) retries forever (with backoff up to maxBackoff)
// until Close. A positive maxRetries gives up after that many attempts,
// emitting an Error event.
// WithLivenessTimeout sets how long a connected session may go without any
// inbound traffic (device PINGs, status responses) before the client declares
// the connection lost and reconnects. The cast devices ping roughly every 10s.
func WithLivenessTimeout(d time.Duration) Option {
	return func(o *options) { o.livenessTimeout = d }
}

// WithLivenessInterval sets how often the liveness monitor checks the last
// heard timestamp. Only used in tests; the default of 1s is fine in prod.
func WithLivenessInterval(d time.Duration) Option {
	return func(o *options) { o.livenessInterval = d }
}

// WithHeartbeatInterval sets how often the client sends heartbeat PINGs to
// the receiver. Cast devices (Google TV Streamer included) do not ping an
// idle sender; the sender is responsible for the heartbeat, and the device's
// PONGs are what keep the liveness monitor fed. Only used in tests; 10s is
// the castv2 norm in prod.
func WithHeartbeatInterval(d time.Duration) Option {
	return func(o *options) { o.heartbeatInterval = d }
}

// WithAttachApps lists receiver appIds to attach to when already running
// instead of LAUNCHing our own. The mobile app's session (its GMS sender
// runs Videostream's custom receiver 0A11BFA7) then survives the server's
// join: the server attaches to the same receiver, so the app's control
// screen keeps working and the two senders drive the same playback.
func WithAttachApps(apps ...string) Option {
	return func(o *options) {
		o.attachApps = append([]string{}, apps...)
	}
}

func WithReconnect(maxRetries int, baseBackoff, maxBackoff time.Duration) Option {
	return func(o *options) {
		o.maxReconnects = maxRetries
		if baseBackoff > 0 {
			o.reconnectBase = baseBackoff
		}
		if maxBackoff > 0 {
			o.reconnectMax = maxBackoff
		}
	}
}

// WithEventBuffer sets the Events() channel buffer size (default 64).
func WithEventBuffer(n int) Option {
	return func(o *options) {
		if n > 0 {
			o.eventsBuf = n
		}
	}
}

// withConnFactory is used by tests to inject a fake connection.
func withConnFactory(f func() conn) Option {
	return func(o *options) { o.newConn = f }
}

// Client drives a castv2 session with one cast device: virtual CONNECT
// channels to the platform receiver and the app transport, LAUNCH of the
// media receiver app, MEDIA commands, and a state machine fed by pushed
// MEDIA_STATUS / RECEIVER_STATUS messages and a periodic GET_STATUS poll.
//
// A Client is single-use for one session: after Close, create a new Client
// for the next session (the server's castOpenSession should construct a new
// client each time). Automatic reconnection happens inside a live session;
// use Close to end it permanently.
type Client struct {
	opts options
	dev  Device

	mu           sync.Mutex
	conn         conn
	msgCh        chan *pb.CastMessage
	state        state
	closed       bool
	discEmitted  bool
	reconnecting bool
	done         chan struct{}

	// sendMu serializes writes to the underlying connection; the library's
	// Conn.Send is not documented as concurrency-safe.
	sendMu sync.Mutex

	pendingMu sync.Mutex
	pending   map[int]chan *pb.CastMessage

	events chan Event
	wg     sync.WaitGroup
	once   sync.Once // starts the status poll loop

	nextID int32

	// liveness monitoring: lastHeardNanos is stamped on every inbound
	// message; if no traffic arrives within livenessTimeout while a session
	// is established, the connection is considered lost. go-chromecast's
	// connection never closes its message channel on read errors (it just
	// exits its receive loop), so a closed channel is NOT a reliable drop
	// signal on real hardware - this monitor is. (T3-verified live.)
	lastHeardNanos   atomic.Int64
	livenessStarted  bool
	heartbeatStarted bool

	// lastVolumeReqID is the requestId of the most recent volume command;
	// RECEIVER_STATUS responses to OLDER commands carry a pre-command
	// snapshot and must be dropped (see isStaleReceiverStatus).
	lastVolumeReqID int

	// launchedApp records whether the current app transport came from OUR
	// LAUNCH (true) or from attaching to an already-running instance (false).
	// A launch is known to be on screen (splash and all) even with no media
	// loaded yet, so the receiver-app verify trusts it; an inherited instance
	// is trusted only while its media session is live (a backgrounded zombie
	// stays in the status list and would otherwise play media invisibly).
	// Guarded by mu.
	launchedApp bool
	// launchedAt is when we LAUNCHed the current app. The "we launched it, so
	// it's on screen" trust is only sound briefly: the user can press HOME or
	// switch inputs afterwards, backgrounding an app we launched, and castv2
	// gives no foreground signal for an IDLE app. So the verify trusts a launch
	// only within launchTrustWindow of it; past that, an idle (no live media)
	// receiver is relaunched to guarantee it is actually on screen. Guarded by mu.
	launchedAt time.Time
}

// launchTrustWindow is how long after our LAUNCH the receiver is trusted to
// still be on screen without a live-media check. Long enough that a connect
// immediately followed by a play does not relaunch twice; short enough that a
// receiver the user has since backgrounded is re-surfaced on the next action.
const launchTrustWindow = 12 * time.Second

// NewClient builds a Client with the given options. Start with Connect.
func NewClient(opts ...Option) *Client {
	o := defaultOptions()
	for _, opt := range opts {
		opt(&o)
	}
	c := &Client{
		opts:    o,
		done:    make(chan struct{}),
		events:  make(chan Event, o.eventsBuf),
		pending: map[int]chan *pb.CastMessage{},
	}
	c.wg.Add(1)
	go c.runLoop()
	return c
}

// NewClientFromConfig builds a Client from server config: the receiver app
// id comes from config.CastReceiver (default "CC1AD845"), and logging uses
// the "upcast:cast" namespace. Additional options override config-derived
// defaults.
func NewClientFromConfig(cfg config.Config, opts ...Option) *Client {
	opts = append([]Option{WithReceiver(cfg.CastReceiver)}, opts...)
	return NewClient(opts...)
}

// CustomReceiverAppID is Videostream's published custom receiver. The
// mobile app's GMS sender launches it; the server's join attaches to it so
// the app's session and control screen survive the server-side cast.
const CustomReceiverAppID = "0A11BFA7"

// Events returns the channel of typed session events (see Event). Drain it
// promptly; events are dropped, with a debug log, if the buffer overflows.
func (c *Client) Events() <-chan Event { return c.events }

// IsConnected reports whether a session is currently established (i.e.
// between a successful Connect/reconnect and the next disconnect).
func (c *Client) IsConnected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state.connected
}

// Device returns the device this client is bound to (zero Device if never
// connected).
func (c *Client) Device() Device {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dev
}

// Wait blocks until all of the client's background goroutines (message loop,
// reconnect loop, status poller) have exited. Call after Close for a clean
// shutdown.
func (c *Client) Wait() { c.wg.Wait() }

// Connect establishes a session with dev: TLS connect to the castv2 port,
// virtual CONNECT to the platform receiver, LAUNCH of the receiver app
// (c.opts.appID), CONNECT to the app transport. It blocks until the session
// is live or ctx ends (a timeout is applied when ctx has no deadline).
// Emits SessionConnected on success. Idempotent while already connected.
func (c *Client) Connect(ctx context.Context, dev Device) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return ErrClosed
	}
	if c.state.connected {
		c.mu.Unlock()
		return nil
	}
	if c.reconnecting {
		c.mu.Unlock()
		return ErrBusy
	}
	c.dev = dev
	c.mu.Unlock()

	c.startLivenessMonitor()
	c.startHeartbeat()

	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.opts.launchTimeout)
		defer cancel()
	}

	if err := c.dial(ctx); err != nil {
		return err
	}
	// With attachApps configured, prefer attaching to an already-running
	// receiver (the mobile app's session) over launching a competing one.
	transportID, appID, err := c.launchAndAttach(ctx, len(c.opts.attachApps) > 0)
	if err != nil {
		c.dropConn()
		return err
	}

	c.mu.Lock()
	c.state.connected = true
	c.state.transportID = transportID
	c.state.appID = appID
	dev = c.dev
	c.mu.Unlock()

	c.emit(SessionConnected{
		TransportID:  transportID,
		FriendlyName: dev.FriendlyName(),
		AppID:        appID,
		Capabilities: dev.Capabilities(),
	})
	c.startPolling()
	return nil
}

// Close ends the session: best-effort CLOSE messages on the connection and
// media transports, then the TLS socket; emits SessionDisconnected (Reason
// "closed") and stops the background loops. Idempotent.
func (c *Client) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	conn, transportID := c.conn, c.state.transportID
	c.conn, c.msgCh = nil, nil
	c.state.connected = false
	c.mu.Unlock()
	close(c.done)

	if conn != nil {
		_ = c.sendRaw(conn, &cast.PayloadHeader{Type: "CLOSE"}, c.opts.senderID, c.opts.receiverID, nsConnection)
		if transportID != "" {
			_ = c.sendRaw(conn, &cast.PayloadHeader{Type: "CLOSE"}, c.opts.senderID, transportID, nsConnection)
		}
		_ = conn.Close()
	}
	c.emitDisconnect("closed")
	return nil
}

// sendRaw sends a fire-and-forget payload under the connection write lock.
func (c *Client) sendRaw(conn conn, payload cast.Payload, src, dst, ns string) error {
	id := int(atomic.AddInt32(&c.nextID, 1))
	payload.SetRequestId(id)
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	err := conn.Send(id, payload, src, dst, ns)
	if err != nil {
		c.noteSendFailure(err)
	}
	return err
}

// sendAndWait sends a payload and waits for the response carrying the same
// requestId (delivered by the message loop through the pending map).
func (c *Client) sendAndWait(ctx context.Context, conn conn, payload cast.Payload, dst, ns string) (*pb.CastMessage, error) {
	reqID := int(atomic.AddInt32(&c.nextID, 1))
	payload.SetRequestId(reqID)
	result := make(chan *pb.CastMessage, 1)
	c.pendingMu.Lock()
	c.pending[reqID] = result
	c.pendingMu.Unlock()
	defer func() {
		c.pendingMu.Lock()
		delete(c.pending, reqID)
		c.pendingMu.Unlock()
	}()

	c.sendMu.Lock()
	err := conn.Send(reqID, payload, c.opts.senderID, dst, ns)
	c.sendMu.Unlock()
	if err != nil {
		c.noteSendFailure(err)
		return nil, err
	}

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.done:
		return nil, ErrClosed
	case msg := <-result:
		return msg, nil
	}
}

// dial opens a fresh TLS connection and swaps it in as the current one.
func (c *Client) dial(ctx context.Context) error {
	nc := c.opts.newConn()
	if err := nc.Start(c.dev.Addr, c.dev.Port); err != nil {
		return fmt.Errorf("cast: connect to %s: %w", c.dev.Address(), err)
	}
	c.mu.Lock()
	c.conn = nc
	c.msgCh = nc.MsgChan()
	c.mu.Unlock()
	c.lastHeardNanos.Store(0)
	return nil
}

// dropConn discards the current connection without emitting events (used
// when session establishment fails).
func (c *Client) dropConn() {
	c.mu.Lock()
	old := c.conn
	c.conn, c.msgCh = nil, nil
	c.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
}

// launchAndAttach establishes the virtual channels: CONNECT to the platform
// receiver, then either attach to the already-running app (attach=true, used
// by reconnection) or LAUNCH it, then CONNECT to the app transport. Returns
// the transport id and the app id actually attached-to or launched - which
// can differ from the configured c.opts.appID when attaching to a running
// receiver (the mobile app's custom 0A11BFA7), and is what the protocol
// selection (IsCustomReceiver) keys on.
func (c *Client) launchAndAttach(ctx context.Context, attach bool) (string, string, error) {
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil {
		return "", "", ErrNoSession
	}

	// Virtual connection to the platform receiver.
	if err := c.sendRaw(conn, &cast.PayloadHeader{Type: "CONNECT"}, c.opts.senderID, c.opts.receiverID, nsConnection); err != nil {
		return "", "", fmt.Errorf("cast: connect to platform receiver: %w", err)
	}

	// Heartbeat virtual channel: castv2 requires a CONNECT before PING, and
	// the sender owns the heartbeat (the receiver only answers).
	if err := c.sendRaw(conn, &cast.PayloadHeader{Type: "CONNECT"}, c.opts.senderID, c.opts.receiverID, nsHeartbeat); err != nil {
		return "", "", fmt.Errorf("cast: connect heartbeat channel: %w", err)
	}

	transportID, appID := "", ""
	adopted := false // attached to a running instance (vs launched by us)
	if attach {
		// After a connection loss the app may still be running; attach to it
		// so playback survives the blip. With attachApps configured, attach
		// to any listed receiver that is running (session takeover: the
		// mobile app's custom receiver must not be displaced by a LAUNCH).
		resp, err := c.sendAndWait(ctx, conn, &cast.PayloadHeader{Type: "GET_STATUS"}, c.opts.receiverID, nsReceiver)
		if err != nil {
			return "", "", fmt.Errorf("cast: receiver status: %w", err)
		}
		rs, err := parseReceiverStatus(resp)
		if err == nil {
			c.applyReceiverStatus(resp.GetPayloadUtf8(), rs)
			for _, app := range rs.Status.Applications {
				if app.TransportId == "" {
					continue
				}
				if app.AppId == c.opts.appID || appIn(app.AppId, c.opts.attachApps) {
					// "Running" per the status list does NOT mean on screen: a
					// Google TV keeps a backgrounded/zombie receiver listed,
					// and attaching to one plays media invisibly ("in the
					// background", observed live). Attach ONLY to an instance
					// with live media (an active cast is on screen); an idle
					// instance is stopped and relaunched fresh, which forces
					// the receiver to the foreground.
					if c.appMediaLive(ctx, conn, app.TransportId) {
						transportID = app.TransportId
						appID = app.AppId
						adopted = true
						infof("cast session: ATTACHED to already-running receiver appId=%s transport=%s (media live)", app.AppId, transportID)
					} else {
						infof("cast session: idle receiver instance appId=%s (session=%s) - stopping it and launching fresh", app.AppId, app.SessionId)
						c.stopReceiverApp(conn, app.SessionId)
					}
					break
				}
			}
		}
	}
	if transportID == "" {
		// Launch the receiver app.
		resp, err := c.sendAndWait(ctx, conn, &cast.LaunchRequest{
			PayloadHeader: cast.PayloadHeader{Type: "LAUNCH"},
			AppId:         c.opts.appID,
		}, c.opts.receiverID, nsReceiver)
		if err != nil {
			return "", "", fmt.Errorf("cast: launch %s: %w", c.opts.appID, err)
		}
		rs, err := parseReceiverStatus(resp)
		if err != nil {
			return "", "", fmt.Errorf("cast: parse launch response: %w", err)
		}
		c.applyReceiverStatus(resp.GetPayloadUtf8(), rs)
		for _, app := range rs.Status.Applications {
			if app.AppId == c.opts.appID && app.TransportId != "" {
				transportID = app.TransportId
				appID = app.AppId
				break
			}
		}
		if transportID == "" {
			return "", "", fmt.Errorf("cast: receiver did not launch %q", c.opts.appID)
		}
		infof("cast session: LAUNCHED receiver appId=%s transport=%s", c.opts.appID, transportID)
	}

	// Virtual connection to the app transport. This one CONNECT covers every
	// namespace addressed to the transport, the custom urn:x-cast:videostream
	// bus included - no separate connect is needed for it.
	if err := c.sendRaw(conn, &cast.PayloadHeader{Type: "CONNECT"}, c.opts.senderID, transportID, nsConnection); err != nil {
		return "", "", fmt.Errorf("cast: connect to app transport: %w", err)
	}
	c.mu.Lock()
	c.launchedApp = !adopted
	if !adopted {
		c.launchedAt = time.Now()
	}
	c.mu.Unlock()
	return transportID, appID, nil
}

// EnsureReceiverApp verifies the attached receiver app is STILL RUNNING on
// the device, re-attaching or relaunching it when it is not. A session can
// stay transport-connected while the receiver app itself has exited (the
// receiver's media-stop idle timeout, a HOME press on the TV), and a later
// join must bring the receiver back on screen instead of silently no-opping
// against the dead app. Returns whether a re-attach/relaunch happened.
func (c *Client) EnsureReceiverApp(ctx context.Context) (bool, error) {
	c.mu.Lock()
	conn, connected, transportID := c.conn, c.state.connected, c.state.transportID
	c.mu.Unlock()
	if !connected || conn == nil {
		return false, ErrNoSession
	}
	resp, err := c.sendAndWait(ctx, conn, &cast.PayloadHeader{Type: "GET_STATUS"}, c.opts.receiverID, nsReceiver)
	if err != nil {
		return false, fmt.Errorf("cast: receiver status: %w", err)
	}
	rs, err := parseReceiverStatus(resp)
	if err != nil {
		return false, fmt.Errorf("cast: parse receiver status: %w", err)
	}
	c.applyReceiverStatus(resp.GetPayloadUtf8(), rs)
	c.mu.Lock()
	ours, launchedAt := c.launchedApp, c.launchedAt
	c.mu.Unlock()
	// Trust "we launched it, so it's on screen" only briefly after the launch:
	// the user can HOME/switch-input afterwards, and castv2 gives no foreground
	// signal for an idle app, so an app we launched a while ago may now be
	// backgrounded.
	freshLaunch := ours && time.Since(launchedAt) < launchTrustWindow
	attach := true
	for _, app := range rs.Status.Applications {
		if app.TransportId != "" && app.TransportId == transportID {
			// The attached app is still listed - but "listed" is not "on
			// screen" (a backgrounded instance stays listed and plays media
			// invisibly). Live media proves it is on screen (never interrupt
			// it); a just-launched app is on screen (splash/menu) even with no
			// media. Otherwise - an inherited instance, or one WE launched but
			// long enough ago that the user may have backgrounded it - stop it
			// and relaunch fresh so the receiver actually comes to the front.
			if freshLaunch || c.appMediaLive(ctx, conn, transportID) {
				return false, nil
			}
			infof("cast session: attached receiver is idle/backgrounded (transport=%s) - stopping it and relaunching to foreground", transportID)
			c.stopReceiverApp(conn, app.SessionId)
			attach = false // never re-attach to the instance being stopped
			break
		}
	}
	if attach {
		infof("cast session: receiver app gone (transport=%s) - re-attaching/relaunching", transportID)
	}
	newTransport, appID, err := c.launchAndAttach(ctx, attach)
	if err != nil {
		return false, err
	}
	c.mu.Lock()
	c.state.transportID = newTransport
	c.state.appID = appID
	c.mu.Unlock()
	return true, nil
}

// appMediaLive reports whether the app at transportID has a live (non-IDLE)
// media session - the signal that the receiver is actively casting and
// therefore on screen. Errors count as not-live (the caller then relaunches,
// which is the safe direction for "the TV shows nothing").
func (c *Client) appMediaLive(ctx context.Context, conn conn, transportID string) bool {
	if transportID == "" {
		return false
	}
	// The probe needs a virtual connection to the transport (idempotent).
	if err := c.sendRaw(conn, &cast.PayloadHeader{Type: "CONNECT"}, c.opts.senderID, transportID, nsConnection); err != nil {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	resp, err := c.sendAndWait(probeCtx, conn, &cast.PayloadHeader{Type: "GET_STATUS"}, transportID, nsMedia)
	if err != nil {
		return false
	}
	var ms struct {
		Status []struct {
			PlayerState string `json:"playerState"`
		} `json:"status"`
	}
	if json.Unmarshal([]byte(resp.GetPayloadUtf8()), &ms) != nil {
		return false
	}
	for _, s := range ms.Status {
		if s.PlayerState != "" && s.PlayerState != "IDLE" {
			return true
		}
	}
	return false
}

// stopAppRequest is the receiver-level STOP (ends the app session on the
// device - distinct from the media-namespace STOP, which only unloads media).
type stopAppRequest struct {
	cast.PayloadHeader
	SessionId string `json:"sessionId"`
}

// stopReceiverApp ends a receiver app session so a follow-up LAUNCH starts a
// fresh, foreground instance. Fire-and-forget: the device processes the STOP
// before the subsequent LAUNCH request.
func (c *Client) stopReceiverApp(conn conn, sessionID string) {
	if sessionID == "" {
		return
	}
	req := &stopAppRequest{PayloadHeader: cast.PayloadHeader{Type: "STOP"}, SessionId: sessionID}
	// sendRaw stamps the requestId.
	if err := c.sendRaw(conn, req, c.opts.senderID, c.opts.receiverID, nsReceiver); err != nil {
		debugf("stop receiver app %s: %v", sessionID, err)
	}
}

func parseReceiverStatus(msg *pb.CastMessage) (*cast.ReceiverStatusResponse, error) {
	var rs cast.ReceiverStatusResponse
	if err := json.Unmarshal([]byte(msg.GetPayloadUtf8()), &rs); err != nil {
		return nil, err
	}
	return &rs, nil
}

// applyReceiverStatus applies receiver volume from a RECEIVER_STATUS and
// emits a Volume event on change. The raw payload is inspected so a status
// without a volume section (e.g. app-only updates) does not clobber the
// cached volume.
func (c *Client) applyReceiverStatus(raw string, rs *cast.ReceiverStatusResponse) {
	if !bytes.Contains([]byte(raw), []byte(`"volume"`)) {
		return
	}
	v := rs.Status.Volume
	level := round3(float64(v.Level))
	c.mu.Lock()
	changed := c.state.volumeLevel != level || c.state.muted != v.Muted
	c.state.volumeLevel, c.state.muted = level, v.Muted
	c.mu.Unlock()
	if changed {
		c.emit(Volume{Level: level, Muted: v.Muted})
	}
}

// isStaleReceiverStatus reports whether a RECEIVER_STATUS is a response to
// an OLDER volume command than the most recent one. Cast devices can answer
// slowly (T3: the Streamer answered in 2-13s), so a late response to an
// earlier command can arrive after the response to a newer one - carrying a
// snapshot from before the newer command was processed. Applying it would
// clobber fresher state; unsolicited pushes (no requestId) are always fresh.
func (c *Client) isStaleReceiverStatus(msg *pb.CastMessage) bool {
	var hdr struct {
		RequestID int `json:"requestId"`
	}
	if err := json.Unmarshal([]byte(msg.GetPayloadUtf8()), &hdr); err != nil {
		return false
	}
	if hdr.RequestID == 0 {
		return false // unsolicited push
	}
	c.mu.Lock()
	last := c.lastVolumeReqID
	c.mu.Unlock()
	return hdr.RequestID < last
}

// startPolling launches the GET_STATUS poll loop once per client.
func (c *Client) startPolling() {
	c.once.Do(func() {
		c.wg.Add(1)
		go c.pollLoop()
	})
}

// pollLoop sends GET_STATUS on the media namespace every statusInterval
// while a media session is active.
func (c *Client) pollLoop() {
	defer c.wg.Done()
	ticker := time.NewTicker(c.opts.statusInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-ticker.C:
		}
		c.pollStatus()
	}
}

func (c *Client) pollStatus() {
	c.mu.Lock()
	conn, transportID, connected, sessionID := c.conn, c.state.transportID, c.state.connected, c.state.mediaSessionID
	c.mu.Unlock()
	if !connected || conn == nil || transportID == "" || sessionID == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.opts.requestTimeout)
	defer cancel()
	resp, err := c.sendAndWait(ctx, conn, &cast.PayloadHeader{Type: "GET_STATUS"}, transportID, nsMedia)
	if err != nil {
		debugf("GET_STATUS poll failed: %v", err)
		return
	}
	// The poll's player STATE is deliberately NOT applied to the cache: a
	// device may answer a poll with a snapshot generated BEFORE a command we
	// sent later was processed, and applying the state would clobber fresher
	// pushed state (T3: the real Streamer answered a stale GET_STATUS during
	// Play/Stop, reverting the cache to PAUSED after the PLAYING push). But the
	// poll's POSITION is folded in (applyPolledProgress, position-only): a
	// slightly stale position advances monotonically and self-corrects on the
	// next 1s poll, and folding it is what keeps /status's currentTime - and so
	// the mobile seek bar - moving during steady playback, when the receiver
	// pushes no unsolicited MEDIA_STATUS (issue #106/#14). Pushed MEDIA_STATUS
	// stays authoritative for state.
	c.applyPolledProgress(resp)
}

// runLoop is the client's single message loop. It reads the current
// connection's message channel (swapped on reconnect), routes responses to
// pending waiters and handles pushed messages.
func (c *Client) runLoop() {
	defer c.wg.Done()
	for {
		c.mu.Lock()
		ch := c.msgCh
		c.mu.Unlock()
		if ch == nil {
			select {
			case <-c.done:
				return
			case <-time.After(100 * time.Millisecond):
			}
			continue
		}
		select {
		case <-c.done:
			return
		case msg, ok := <-ch:
			if !ok {
				// The connection's channel closed. Drop it so the loop
				// idles (instead of spinning on the closed channel) until
				// a reconnect swaps in a fresh one.
				c.mu.Lock()
				if c.msgCh == ch {
					c.msgCh = nil
				}
				c.mu.Unlock()
				c.onConnectionLost()
				continue
			}
			c.lastHeardNanos.Store(time.Now().UnixNano())
			c.dispatch(msg)
		}
	}
}

// dispatch routes a message: requestId-bearing responses go to pending
// waiters; everything else is handled as a push.
func (c *Client) dispatch(msg *pb.CastMessage) {
	var hdr struct {
		Type      string `json:"type"`
		RequestID int    `json:"requestId"`
	}
	if err := json.Unmarshal([]byte(msg.GetPayloadUtf8()), &hdr); err != nil {
		return
	}
	if hdr.RequestID > 0 && c.deliverPending(hdr.RequestID, msg) {
		return
	}
	c.handlePush(msg, hdr.Type)
}

// deliverPending hands a response to its waiter, if any. Returns true if the
// message was consumed by a waiter.
func (c *Client) deliverPending(reqID int, msg *pb.CastMessage) bool {
	c.pendingMu.Lock()
	ch, ok := c.pending[reqID]
	c.pendingMu.Unlock()
	if !ok {
		return false
	}
	select {
	case ch <- msg:
	default:
	}
	return true
}

// handlePush handles unsolicited messages from the device.
func (c *Client) handlePush(msg *pb.CastMessage, typ string) {
	ns := msg.GetNamespace()
	switch {
	case ns == nsHeartbeat && typ == "PING":
		c.respondToPing(msg)
	case ns == nsReceiver && typ == "RECEIVER_STATUS":
		if c.isStaleReceiverStatus(msg) {
			debugf("dropping stale RECEIVER_STATUS (older than the last volume command)")
			break
		}
		if rs, err := parseReceiverStatus(msg); err == nil {
			c.applyReceiverStatus(msg.GetPayloadUtf8(), rs)
		}
	case ns == nsMedia && typ == "MEDIA_STATUS":
		c.applyMediaStatus(msg)
	case ns == nsVideostream:
		// Custom receiver (0A11BFA7) message-bus broadcast: loading,
		// trackAdded/trackSelected, remoteSeek/remoteStop, etc. Playback state
		// flows through MEDIA_STATUS; these are surfaced for observability.
		c.handleVideostream(msg)
	case ns == nsConnection && typ == "CLOSE":
		debugf("receiver closed the session")
		c.onSessionLost("receiver closed the session")
	}
}

// noteSendFailure reacts to a failed write: with go-chromecast, a broken
// pipe / reset surfaces here long before the message channel closes. If a
// session is established and we are not already reconnecting, declare the
// connection lost (async, so callers may hold sendMu).
func (c *Client) noteSendFailure(err error) {
	c.mu.Lock()
	live := !c.closed && c.state.connected && !c.reconnecting
	c.mu.Unlock()
	if !live {
		return
	}
	debugf("send failed: %v - treating connection as lost", err)
	go c.onConnectionLost()
}

// startLivenessMonitor launches the no-inbound-traffic watchdog. It runs for
// the lifetime of the client and only acts while a session is established.
func (c *Client) startLivenessMonitor() {
	c.mu.Lock()
	if c.livenessStarted {
		c.mu.Unlock()
		return
	}
	c.livenessStarted = true
	c.mu.Unlock()

	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		t := time.NewTicker(c.opts.livenessInterval)
		defer t.Stop()
		for {
			select {
			case <-c.done:
				return
			case <-t.C:
				c.mu.Lock()
				live := !c.closed && c.state.connected && !c.reconnecting
				c.mu.Unlock()
				if !live {
					continue
				}
				last := c.lastHeardNanos.Load()
				if last == 0 {
					continue // fresh connection; no traffic observed yet
				}
				if elapsed := time.Since(time.Unix(0, last)); elapsed > c.opts.livenessTimeout {
					debugf("no inbound traffic for %s - treating connection as lost", elapsed.Round(time.Second))
					c.onConnectionLost()
				}
			}
		}
	}()
}

// startHeartbeat sends sender-side heartbeat PINGs while a session is
// established. The receiver does not ping an idle sender (observed on a
// Google TV Streamer: zero inbound frames on an idle connection), so the
// sender must; the device's PONG replies also feed the liveness monitor's
// last-heard timestamp, keeping idle sessions alive.
func (c *Client) startHeartbeat() {
	c.mu.Lock()
	if c.heartbeatStarted {
		c.mu.Unlock()
		return
	}
	c.heartbeatStarted = true
	c.mu.Unlock()

	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		t := time.NewTicker(c.opts.heartbeatInterval)
		defer t.Stop()
		for {
			select {
			case <-c.done:
				return
			case <-t.C:
				c.mu.Lock()
				conn := c.conn
				live := !c.closed && c.state.connected && !c.reconnecting
				c.mu.Unlock()
				if !live || conn == nil {
					continue
				}
				if err := c.sendRaw(conn, &cast.PayloadHeader{Type: "PING"}, c.opts.senderID, c.opts.receiverID, nsHeartbeat); err != nil {
					debugf("heartbeat ping failed: %v", err)
					c.noteSendFailure(err)
				}
			}
		}
	}()
}

// onConnectionLost is called when the connection's message channel closes
// (device went away, network dropped).
func (c *Client) onConnectionLost() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	c.emitDisconnect("connection lost")
	c.startReconnect()
}

// onSessionLost is the CLOSE-received path (the connection may still be
// alive, so the socket is dropped). No auto-reconnect: a receiver-issued
// CLOSE means the app was REPLACED or stopped - usually the mobile app
// taking over the TV (its GMS launch closes our session; an auto-reconnect
// then relaunches and the two fight, which wedged the Streamer's cast
// service). The next openSession/join creates a fresh session. Transient
// NETWORK losses still reconnect (onConnectionLost).
func (c *Client) onSessionLost(reason string) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	c.emitDisconnect(reason)
	c.dropConn()
}

func (c *Client) emitDisconnect(reason string) {
	c.mu.Lock()
	if c.discEmitted {
		c.mu.Unlock()
		return
	}
	c.discEmitted = true
	c.state.connected = false
	// The session is gone: clear the media state so Status()/isPlaying do
	// not report stale playback after a disconnect (UI regression: /status
	// kept isPlaying:true after a receiver-issued CLOSE).
	c.state.mediaSessionID = 0
	c.state.playerState = ""
	c.state.idleReason = ""
	c.state.currentTime = 0
	c.state.duration = 0
	c.state.contentID = ""
	c.state.contentType = ""
	c.state.title = ""
	c.mu.Unlock()
	c.emit(SessionDisconnected{Reason: reason})
}

func (c *Client) startReconnect() {
	c.mu.Lock()
	if c.closed || c.reconnecting {
		c.mu.Unlock()
		return
	}
	c.reconnecting = true
	c.mu.Unlock()
	c.wg.Add(1)
	go c.reconnectLoop()
}

// reconnectLoop retries session establishment with exponential backoff until
// success, the retry limit, or Close.
func (c *Client) reconnectLoop() {
	defer c.wg.Done()
	defer func() {
		c.mu.Lock()
		c.reconnecting = false
		c.mu.Unlock()
	}()

	backoff := c.opts.reconnectBase
	for attempt := 1; ; attempt++ {
		if c.isClosed() {
			return
		}
		if c.opts.maxReconnects > 0 && attempt > c.opts.maxReconnects {
			c.emit(Error{Message: fmt.Sprintf("cast: reconnection failed after %d attempt(s)", c.opts.maxReconnects)})
			return
		}
		if !sleepCtx(c.done, backoff) {
			return
		}
		if c.isClosed() {
			return
		}
		if err := c.reconnectOnce(); err != nil {
			debugf("reconnect attempt %d failed: %v", attempt, err)
			backoff *= 2
			if backoff > c.opts.reconnectMax {
				backoff = c.opts.reconnectMax
			}
			continue
		}
		return
	}
}

// reconnectOnce re-establishes the session after a connection loss.
func (c *Client) reconnectOnce() error {
	c.dropConn()

	ctx, cancel := context.WithTimeout(context.Background(), c.opts.launchTimeout)
	defer cancel()

	if err := c.dial(ctx); err != nil {
		return err
	}
	transportID, appID, err := c.launchAndAttach(ctx, true)
	if err != nil {
		c.dropConn()
		return err
	}

	c.mu.Lock()
	c.state.connected = true
	c.state.transportID = transportID
	c.state.appID = appID
	c.discEmitted = false
	dev := c.dev
	c.mu.Unlock()

	c.emit(SessionConnected{
		TransportID:  transportID,
		FriendlyName: dev.FriendlyName(),
		AppID:        appID,
		Capabilities: dev.Capabilities(),
		Reconnected:  true,
	})
	return nil
}

func (c *Client) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func sleepCtx(done <-chan struct{}, d time.Duration) bool {
	select {
	case <-done:
		return false
	case <-time.After(d):
		return true
	}
}
