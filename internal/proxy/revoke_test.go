package proxy

import (
	"bytes"
	"net"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type sink struct {
	net.Conn
	written bytes.Buffer
}

func (s *sink) Write(p []byte) (int, error)      { return s.written.Write(p) }
func (s *sink) SetReadDeadline(time.Time) error  { return nil }
func (s *sink) SetWriteDeadline(time.Time) error { return nil }

// The close frame never lands inside a frame of the workload: the client would
// read it as data.
func TestTheCloseFrameComesAfterTheFrameOnItsWay(t *testing.T) {
	answer := []byte("HTTP/1.1 101 Switching Protocols\r\n\r\n")
	long := append([]byte{0x82, 126, 0x01, 0x00}, make([]byte, 256)...)
	short := []byte{0x82, 2, 'h', 'i'}
	closing := append([]byte{0x88, 14}, websocket.FormatCloseMessage(4403, "access ended")...)
	stream := append(append(append([]byte{}, answer...), long...), short...)
	for sent := len(answer); sent <= len(stream); sent++ {
		want := len(stream)
		switch {
		case sent == len(answer):
			want = sent
		case sent <= len(answer)+len(long):
			want = len(answer) + len(long)
		}
		raw := &sink{}
		conn := &revocableConn{Conn: raw, said: make(chan struct{})}
		for _, b := range stream[:sent] {
			if _, err := conn.Write([]byte{b}); err != nil {
				t.Fatal(err)
			}
		}
		conn.revoked.Store(true)
		if conn.frames.between() {
			conn.revoke()
		}
		_, _ = conn.Write(stream[sent:])
		select {
		case <-conn.said:
		default:
			// Nothing was left to send, so revoke says it.
			conn.revoke()
		}
		if _, err := conn.Write(short); err != errAccessEnded {
			t.Fatalf("after %d bytes: a write after the close = %v", sent, err)
		}
		got := raw.written.Bytes()
		if !bytes.Equal(got, append(append([]byte{}, stream[:want]...), closing...)) {
			t.Fatalf("after %d bytes: %d bytes written, want %d and the close frame", sent, len(got), want)
		}
	}
}
