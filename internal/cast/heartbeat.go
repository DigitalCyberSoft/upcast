package cast

import (
	"github.com/vishen/go-chromecast/cast"
	pb "github.com/vishen/go-chromecast/cast/proto"
)

// respondToPing answers a heartbeat PING with a PONG on the same namespace
// (urn:x-cast:com.google.cast.tp.heartbeat), keeping the TLS connection
// alive.
//
// Note: go-chromecast's connection layer already intercepts PINGs before
// they reach MsgChan() and answers them itself (see Connection.handleMessage
// in cast/connection.go), so in production this responder is effectively a
// no-op. It is kept as defence-in-depth in case the library behaviour ever
// changes, and is unit-tested against a fake message channel to pin the
// expected PONG shape.
func (c *Client) respondToPing(msg *pb.CastMessage) {
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil {
		return
	}
	_ = c.sendRaw(conn, &cast.PayloadHeader{Type: "PONG"}, c.opts.senderID, msg.GetSourceId(), msg.GetNamespace())
}
