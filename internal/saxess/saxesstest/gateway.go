package saxesstest

import (
	"crypto/tls"
	"net/http"
	"time"
)

// Unrouted reports that the gateway answers a mobile path of address with 404.
// Without its route the address has no certificate of its own, and the gateway
// shows the default one of the platform, which does not name it. The request
// holds nothing, so the certificate is not checked.
func Unrouted(transport *http.Transport, address string) bool {
	probe := transport.Clone()
	probe.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	// A connection from before would still show the certificate of the route.
	probe.DisableKeepAlives = true
	response, err := (&http.Client{Transport: probe, Timeout: 10 * time.Second}).Post("https://"+address+PathRequests, "", nil)
	if err != nil {
		return false
	}
	_ = response.Body.Close()
	return response.StatusCode == http.StatusNotFound
}
