package agentsock

import (
	"bytes"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/gobwas/ws"

	"github.com/shridarpatil/tring/internal/agentsock/wire"
)

// A peer that stops reading (half-open TCP, or a client that never reads)
// fills its send buffer. A write with no deadline froze its writer until TCP
// gave up. A send must time out, and the socket then closes so every later
// send to it fails at once instead of stalling again.
func TestSendToNonReadingPeerTimesOut(t *testing.T) {
	t.Parallel()
	server, client := net.Pipe() // synchronous: a write blocks until the client reads
	defer client.Close()
	c := &Conn{Conn: server, WriteTimeout: 50 * time.Millisecond}

	done := make(chan error, 1)
	go func() { done <- c.Send(wire.Msg{Type: wire.MsgIncoming, Room: "r1"}) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("send to a non-reading peer succeeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("send blocked on a peer that never reads")
	}

	start := time.Now()
	if err := c.Send(wire.Msg{Type: wire.MsgCancelRing, Room: "r1"}); err == nil {
		t.Fatal("send after a timed-out write succeeded; want the socket closed")
	}
	if d := time.Since(start); d > 20*time.Millisecond {
		t.Fatalf("second send took %v; want an immediate failure on the closed socket", d)
	}
}

// clientFrame encodes one masked client→server frame.
func clientFrame(t *testing.T, op ws.OpCode, fin bool, payload []byte) []byte {
	t.Helper()
	f := ws.NewFrame(op, fin, payload)
	f = ws.MaskFrameInPlace(f)
	var buf bytes.Buffer
	if err := ws.WriteFrame(&buf, f); err != nil {
		t.Fatalf("write frame: %v", err)
	}
	return buf.Bytes()
}

// rw adapts a byte stream into the io.ReadWriter ReadClientText expects.
type rw struct {
	*bytes.Reader
	out bytes.Buffer
}

func (r *rw) Write(p []byte) (int, error) { return r.out.Write(p) }

func TestReadClientTextCapsSize(t *testing.T) {
	t.Parallel()
	ok := clientFrame(t, ws.OpText, true, []byte(`{"type":"ping"}`))
	got, err := ReadClientText(&rw{Reader: bytes.NewReader(ok)}, 64)
	if err != nil || string(got) != `{"type":"ping"}` {
		t.Fatalf("small frame: %q, %v", got, err)
	}

	big := clientFrame(t, ws.OpText, true, bytes.Repeat([]byte("a"), 65))
	if _, err := ReadClientText(&rw{Reader: bytes.NewReader(big)}, 64); err == nil {
		t.Fatal("oversize single frame accepted")
	}

	// Fragments each under the frame cap must not add up past the message cap.
	var frag []byte
	frag = append(frag, clientFrame(t, ws.OpText, false, bytes.Repeat([]byte("a"), 40))...)
	frag = append(frag, clientFrame(t, ws.OpContinuation, true, bytes.Repeat([]byte("a"), 40))...)
	if _, err := ReadClientText(&rw{Reader: bytes.NewReader(frag)}, 64); !errors.Is(err, ErrMessageTooLarge) {
		t.Fatalf("oversize fragmented message: err = %v, want ErrMessageTooLarge", err)
	}
}
