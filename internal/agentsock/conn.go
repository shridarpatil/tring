package agentsock

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"github.com/gobwas/ws"
	"github.com/gobwas/ws/wsutil"

	"github.com/shridarpatil/tring/internal/agentsock/wire"
)

// Conn is one /rtc WebSocket, read and written as wire.Msg frames. Sends are
// serialised and each is bounded by a write deadline. Presence sockets and
// the gateway's call sockets both read and write through it.
type Conn struct {
	net.Conn
	// WriteTimeout bounds one send (0 → SendTimeout). Tests shorten it.
	WriteTimeout time.Duration
	writeMu      sync.Mutex
}

// NewConn wraps an upgraded WebSocket.
func NewConn(nc net.Conn) *Conn { return &Conn{Conn: nc} }

// MaxMessageBytes caps one client message. The largest legitimate one is an
// SDP answer (a few KiB, more with screen share); 64 KiB leaves ample room.
const MaxMessageBytes = 64 << 10

// ErrMessageTooLarge is a client message over MaxMessageBytes.
var ErrMessageTooLarge = errors.New("ws message too large")

// SendTimeout bounds a single WebSocket write. One peer that stops reading
// must not hold up whoever writes to it for as long as TCP takes to give up.
const SendTimeout = 5 * time.Second

// ReadMsg reads the next client message.
func (c *Conn) ReadMsg() (wire.Msg, error) {
	data, err := ReadClientText(c.Conn, MaxMessageBytes)
	if err != nil {
		return wire.Msg{}, err
	}
	var m wire.Msg
	if err := json.Unmarshal(data, &m); err != nil {
		return wire.Msg{}, err
	}
	return m, nil
}

// ReadClientText is wsutil.ReadClientText with a size cap: a frame whose header
// declares more than max bytes is refused before reading it, and fragments
// can't add up past max either. Binary messages are discarded; control frames
// (ping/close) are answered as before.
func ReadClientText(rw io.ReadWriter, max int64) ([]byte, error) {
	ctl := wsutil.ControlFrameHandler(rw, ws.StateServerSide)
	rd := wsutil.Reader{
		Source:         rw,
		State:          ws.StateServerSide,
		CheckUTF8:      true,
		MaxFrameSize:   max,
		OnIntermediate: ctl,
	}
	for {
		hdr, err := rd.NextFrame()
		if err != nil {
			return nil, err
		}
		if hdr.OpCode.IsControl() {
			if err := ctl(hdr, &rd); err != nil {
				return nil, err
			}
			continue
		}
		if hdr.OpCode&ws.OpText == 0 {
			if err := rd.Discard(); err != nil {
				return nil, err
			}
			continue
		}
		data, err := io.ReadAll(io.LimitReader(&rd, max+1))
		if err != nil {
			return nil, err
		}
		if int64(len(data)) > max {
			return nil, ErrMessageTooLarge
		}
		return data, nil
	}
}

// Send writes m as one text frame.
func (c *Conn) Send(m wire.Msg) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	timeout := c.WriteTimeout
	if timeout == 0 {
		timeout = SendTimeout
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.SetWriteDeadline(time.Now().Add(timeout))
	err = wsutil.WriteServerMessage(c.Conn, ws.OpText, b)
	_ = c.SetWriteDeadline(time.Time{})
	if err != nil {
		// A frame may be half-written, so the stream is unusable anyway. Closing
		// makes every later send fail at once and ends the read loop, which runs
		// the socket's normal disconnect cleanup.
		_ = c.Conn.Close()
	}
	return err
}
