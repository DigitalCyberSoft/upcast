package transcode

// azmq.go drives ffmpeg's azmq filter (a ZeroMQ command broker inside a running
// ffmpeg) so filter parameters - the audio volume in particular - can be changed
// in flight WITHOUT restarting the encode. Uses the pure-Go go-zeromq/zmq4
// client, which speaks ZMTP and interoperates with ffmpeg's libzmq without cgo,
// so the server stays a CGO_ENABLED=0 build.

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/go-zeromq/zmq4"
)

// SendFilterCommand sends a runtime command to a labeled filter in a running
// ffmpeg via its azmq endpoint. addr is the azmq bind address (e.g.
// "tcp://127.0.0.1:5555" or "ipc:///path/azmq.sock"); target is the labeled
// filter ("volume@vol"); command/arg are e.g. "volume"/"1.5". Returns an error
// unless azmq replies success ("0 ...").
// azmqTimeout bounds a command: a REQ socket blocks on Recv until a reply, and
// dial to a dead/absent endpoint (a transcode that already exited) can hang, so
// the whole exchange runs in a goroutine raced against this deadline. On timeout
// the socket is closed to unblock+free the goroutine, and the caller falls back
// to a restart. Kept short: a live azmq answers in well under a millisecond.
const azmqTimeout = 1200 * time.Millisecond

func SendFilterCommand(addr, target, command, arg string) error {
	msg := target + " " + command
	if arg != "" {
		msg += " " + arg
	}
	req := zmq4.NewReq(context.Background())
	done := make(chan error, 1)
	go func() {
		if err := req.Dial(addr); err != nil {
			done <- fmt.Errorf("azmq dial %s: %w", addr, err)
			return
		}
		if err := req.Send(zmq4.NewMsgString(msg)); err != nil {
			done <- fmt.Errorf("azmq send %q: %w", msg, err)
			return
		}
		rep, err := req.Recv()
		if err != nil {
			done <- fmt.Errorf("azmq recv: %w", err)
			return
		}
		s := strings.TrimSpace(string(rep.Bytes()))
		if s != "0" && !strings.HasPrefix(s, "0 ") {
			done <- fmt.Errorf("azmq rejected %q: %q", msg, s)
			return
		}
		done <- nil
	}()
	select {
	case err := <-done:
		req.Close()
		return err
	case <-time.After(azmqTimeout):
		req.Close() // unblock the goroutine's Dial/Recv so it cannot leak
		return fmt.Errorf("azmq %s: timeout", addr)
	}
}
