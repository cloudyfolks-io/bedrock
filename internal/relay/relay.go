// Package relay carries one TCP connection over the input and output of a
// command. The proxy runs it in a pod in the Subnet of a VM.
package relay

import (
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

// PodEnv is set to "true" in the relay pod.
const PodEnv = "BEDROCK_RELAY_POD"

// The first line of the output of Dial says how the connection went.
const (
	StatusOK      = "ok\n"
	StatusFailed  = "failed "
	StatusTimeout = "timeout "
)

// Dial copies between a TCP connection to address and in and out. Either side
// that ends closes the connection: the caller has no way to close one half.
func Dial(address string, in io.Reader, out io.Writer, timeout time.Duration) error {
	conn, err := net.DialTimeout("tcp", address, timeout)
	if err != nil {
		status := StatusFailed
		var network net.Error
		if errors.As(err, &network) && network.Timeout() {
			status = StatusTimeout
		}
		fmt.Fprintf(out, "%s%v\n", status, err)
		return err
	}
	defer conn.Close()
	if _, err := io.WriteString(out, StatusOK); err != nil {
		return err
	}
	ended := make(chan error, 2)
	go func() {
		_, err := io.Copy(conn, in)
		ended <- err
	}()
	go func() {
		_, err := io.Copy(out, conn)
		ended <- err
	}()
	return <-ended
}
