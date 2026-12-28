package cast

import (
	"sync/atomic"

	"github.com/vishen/go-chromecast/cast"
)

// SetVolume sets the receiver volume; level must be in [0.0, 1.0]. The
// command goes to the platform receiver (volume is receiver-level, not
// media-level). Confirmation arrives as a pushed RECEIVER_STATUS and is
// surfaced as a Volume event.
func (c *Client) SetVolume(level float64) error {
	if level < 0 || level > 1 {
		return ErrVolumeOutOfRange
	}
	return c.sendReceiver(&cast.SetVolume{
		PayloadHeader: cast.VolumeHeader,
		Volume:        cast.Volume{Level: float32(level)},
	})
}

// SetMuted mutes or unmutes the receiver (same channel as SetVolume).
func (c *Client) SetMuted(muted bool) error {
	return c.sendReceiver(&cast.SetVolume{
		PayloadHeader: cast.VolumeHeader,
		Volume:        cast.Volume{Muted: muted},
	})
}

// sendReceiver sends a payload to the platform receiver, recording its
// requestId so late responses to OLDER volume commands can be recognized
// and dropped (see isStaleReceiverStatus).
func (c *Client) sendReceiver(payload cast.Payload) error {
	c.mu.Lock()
	conn, connected := c.conn, c.state.connected
	c.mu.Unlock()
	if !connected || conn == nil {
		return ErrNoSession
	}
	id := int(atomic.AddInt32(&c.nextID, 1))
	payload.SetRequestId(id)
	c.mu.Lock()
	c.lastVolumeReqID = id
	c.mu.Unlock()
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	err := conn.Send(id, payload, c.opts.senderID, c.opts.receiverID, nsReceiver)
	if err != nil {
		c.noteSendFailure(err)
	}
	return err
}
