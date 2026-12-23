package relay

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func server(t *testing.T, serve func(net.Conn)) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				serve(conn)
			}()
		}
	}()
	return listener.Addr().String()
}

type session struct {
	in   *io.PipeWriter
	out  *bufio.Reader
	done chan error
}

func dial(t *testing.T, address string) session {
	t.Helper()
	inReader, inWriter := io.Pipe()
	outReader, outWriter := io.Pipe()
	s := session{in: inWriter, out: bufio.NewReader(outReader), done: make(chan error, 1)}
	go func() {
		err := Dial(address, inReader, outWriter, 5*time.Second)
		_ = outWriter.Close()
		s.done <- err
	}()
	t.Cleanup(func() { _ = inWriter.Close(); _ = outReader.Close() })
	return s
}

func (s session) line(t *testing.T) string {
	t.Helper()
	line, err := s.out.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	return line
}

func (s session) ended(t *testing.T) error {
	t.Helper()
	select {
	case err := <-s.done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("the relay goes on")
		return nil
	}
}

func TestDialSaysOKThenCopiesBothWays(t *testing.T) {
	address := server(t, func(conn net.Conn) {
		_, _ = conn.Write([]byte("SSH-2.0-test\n"))
		_, _ = io.Copy(conn, conn)
	})
	s := dial(t, address)
	if got := s.line(t); got != StatusOK {
		t.Fatalf("status %q", got)
	}
	if got := s.line(t); got != "SSH-2.0-test\n" {
		t.Fatalf("banner %q", got)
	}
	if _, err := s.in.Write([]byte("hello\n")); err != nil {
		t.Fatal(err)
	}
	if got := s.line(t); got != "hello\n" {
		t.Fatalf("echo %q", got)
	}
	_ = s.in.Close()
	if err := s.ended(t); err != nil {
		t.Fatalf("the end of the input: %v", err)
	}
}

// Some clients end their half of a connection to say that the request is whole.
func TestDialPassesOnTheEndOfTheInputAndKeepsTheAnswer(t *testing.T) {
	address := server(t, func(conn net.Conn) {
		request, err := io.ReadAll(conn)
		if err != nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
		_, _ = fmt.Fprintf(conn, "got %s\n", request)
	})
	s := dial(t, address)
	if got := s.line(t); got != StatusOK {
		t.Fatalf("status %q", got)
	}
	if _, err := s.in.Write([]byte("request")); err != nil {
		t.Fatal(err)
	}
	_ = s.in.Close()
	if got := s.line(t); got != "got request\n" {
		t.Fatalf("answer %q", got)
	}
	if err := s.ended(t); err != nil {
		t.Fatal(err)
	}
}

func TestDialEndsWhenTheServerCloses(t *testing.T) {
	address := server(t, func(conn net.Conn) { _, _ = conn.Write([]byte("bye\n")) })
	s := dial(t, address)
	if got, rest := s.line(t), s.line(t); got != StatusOK || rest != "bye\n" {
		t.Fatalf("read %q %q", got, rest)
	}
	if err := s.ended(t); err != nil {
		t.Fatal(err)
	}
}

func TestDialReportsWhyItCannotConnect(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	s := dial(t, address)
	if got := s.line(t); !strings.HasPrefix(got, StatusFailed) || !strings.Contains(got, "refused") {
		t.Fatalf("status %q", got)
	}
	if err := s.ended(t); err == nil {
		t.Fatal("a refused connection is an error")
	}
}

func TestDialTellsATimeoutApart(t *testing.T) {
	var out strings.Builder
	// 192.0.2.0/24 is for documentation: nothing answers there.
	err := Dial("192.0.2.1:22", strings.NewReader(""), &out, 50*time.Millisecond)
	if err == nil || !strings.HasPrefix(out.String(), StatusTimeout) {
		if strings.HasPrefix(out.String(), StatusFailed) && strings.Contains(out.String(), "unreachable") {
			t.Skip("this machine has no route to the documentation range")
		}
		t.Fatalf("status %q %v", out.String(), err)
	}
}
