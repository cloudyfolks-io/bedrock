package proxy

import (
	"bufio"
	"encoding/binary"
	"errors"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

const (
	accessEndedText = "access ended"
	// revokeWait is what a client gets to take the close frame.
	revokeWait = time.Second
)

var errAccessEnded = errors.New(accessEndedText)

// revocableWriter hands out a connection that can tell a WebSocket client why
// it closes. The proxy does not write the frames of a console or an exec, so it
// follows them to put its close frame between two of them.
type revocableWriter struct {
	http.ResponseWriter
	mu    sync.Mutex
	conn  *revocableConn
	ended bool
}

func (w *revocableWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *revocableWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ended {
		return nil, nil, errAccessEnded
	}
	conn, buffered, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err != nil {
		return nil, nil, err
	}
	w.conn = &revocableConn{Conn: conn, said: make(chan struct{})}
	return w.conn, buffered, nil
}

func (w *revocableWriter) revoke() {
	w.mu.Lock()
	w.ended = true
	conn := w.conn
	w.mu.Unlock()
	if conn != nil {
		conn.revoke()
	}
}

type revocableConn struct {
	net.Conn
	revoked atomic.Bool
	// said closes when the close frame is written.
	said   chan struct{}
	mu     sync.Mutex
	frames frameTracker
	closed bool
}

func (c *revocableConn) revoke() {
	c.revoked.Store(true)
	_ = c.Conn.SetWriteDeadline(time.Now().Add(revokeWait))
	c.mu.Lock()
	if c.frames.between() {
		c.sayWhy()
	}
	c.mu.Unlock()
	c.awaitSaid()
	_ = c.Conn.SetReadDeadline(time.Now().Add(revokeWait))
}

func (c *revocableConn) awaitSaid() {
	select {
	case <-c.said:
	case <-time.After(revokeWait):
	}
}

// sayWhy needs c.mu.
func (c *revocableConn) sayWhy() {
	if c.closed {
		return
	}
	c.closed = true
	payload := websocket.FormatCloseMessage(CloseAccessEnded, accessEndedText)
	// A final close frame of a server is not masked.
	_, _ = c.Conn.Write(append([]byte{0x80 | websocket.CloseMessage, byte(len(payload))}, payload...))
	close(c.said)
}

// Read gives nothing of a revoked client to the workload. It takes what the
// client still sends: unread input would reset the connection and lose the
// close frame.
func (c *revocableConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if !c.revoked.Load() {
		return n, err
	}
	c.awaitSaid()
	for err == nil {
		_, err = c.Conn.Read(p)
	}
	return 0, errAccessEnded
}

func (c *revocableConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, errAccessEnded
	}
	if !c.revoked.Load() {
		n, err := c.Conn.Write(p)
		for rest := p[:n]; len(rest) > 0; {
			rest = rest[c.frames.consume(rest):]
		}
		return n, err
	}
	// Only the frame that is on its way is finished.
	end := 0
	if !c.frames.between() {
		end = c.frames.consume(p)
	}
	n, err := c.Conn.Write(p[:end])
	if err == nil && c.frames.between() {
		c.sayWhy()
	}
	if err == nil && n < len(p) {
		err = errAccessEnded
	}
	return n, err
}

func (c *revocableConn) CloseWrite() error {
	if half, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return half.CloseWrite()
	}
	return nil
}

// frameTracker follows the bytes that a WebSocket server sends: an HTTP answer,
// when it goes through the same writer, and then frames.
type frameTracker struct {
	started bool
	answer  bool
	tail    uint32
	header  []byte
	payload uint64
}

func (t *frameTracker) between() bool {
	return !t.answer && len(t.header) == 0 && t.payload == 0
}

// consume takes the bytes of p up to the next point between two frames, or all
// of p, and returns how many those are.
func (t *frameTracker) consume(p []byte) int {
	for i := 0; i < len(p); {
		if !t.started {
			// No frame starts with H: that byte has reserved bits set.
			t.started, t.answer = true, p[i] == 'H'
		}
		switch {
		case t.answer:
			t.tail = t.tail<<8 | uint32(p[i])
			i++
			if t.tail == 0x0d0a0d0a {
				t.answer = false
				return i
			}
		case t.payload > 0:
			step := min(t.payload, uint64(len(p)-i))
			t.payload -= step
			i += int(step)
			if t.payload == 0 {
				return i
			}
		default:
			t.header = append(t.header, p[i])
			i++
			if length, complete := payloadLength(t.header); complete {
				t.header, t.payload = t.header[:0], length
				if length == 0 {
					return i
				}
			}
		}
	}
	return len(p)
}

// payloadLength reads a frame header (RFC 6455, 5.2) and says whether it is
// complete.
func payloadLength(header []byte) (uint64, bool) {
	if len(header) < 2 {
		return 0, false
	}
	size, length := 2, uint64(header[1]&0x7f)
	switch length {
	case 126:
		size = 4
	case 127:
		size = 10
	}
	if header[1]&0x80 != 0 {
		size += 4
	}
	if len(header) < size {
		return 0, false
	}
	switch length {
	case 126:
		length = uint64(binary.BigEndian.Uint16(header[2:4]))
	case 127:
		length = binary.BigEndian.Uint64(header[2:10])
	}
	return length, true
}
