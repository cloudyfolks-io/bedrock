package saxesstest_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cloudyfolks-io/bedrock/internal/saxess/saxesstest"
)

// As Traefik does once the route is gone, the server shows a certificate that
// does not name the address.
func TestUnrouted(t *testing.T) {
	status := http.StatusNotFound
	gateway := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	defer gateway.Close()
	roots := x509.NewCertPool()
	roots.AddCert(gateway.Certificate())
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, gateway.Listener.Addr().String())
		},
	}
	const address = "saxess.platform.test"
	if !saxesstest.Unrouted(transport, address) {
		t.Fatal("a 404 under the default certificate is not seen as unrouted")
	}
	status = http.StatusUnauthorized
	if saxesstest.Unrouted(transport, address) {
		t.Fatal("an address that the add-on answers is seen as unrouted")
	}
	gateway.Close()
	if saxesstest.Unrouted(transport, address) {
		t.Fatal("a refused connection is seen as unrouted")
	}
}
