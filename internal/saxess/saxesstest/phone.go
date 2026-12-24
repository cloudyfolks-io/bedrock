// Package saxesstest is a sAxess Pro phone with a software card key, and the
// flow that proves the add-on with it: against the processes in a test, and
// against an installation in the end-to-end suite.
package saxesstest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"golang.org/x/crypto/sha3"
)

// The paths, field names and header of the app are written out here and not
// taken from the add-on, so that a change on that side fails the flow.
const (
	PathRegister = "/api/employees/devices/register"
	PathDetails  = "/api/employees/get-details"
	PathRequests = "/api/employees/get-requests"
	PathConsent  = "/api/auth/send_consent"

	deviceTokenHeader = "X-SAxess-Device-Token"
)

// MobilePaths are the only paths of the add-on that are public.
func MobilePaths() []string {
	return []string{PathRegister, PathDetails, PathRequests, PathConsent}
}

// Card is a software card: a secp256k1 key with an Ethereum address.
type Card struct{ key *secp256k1.PrivateKey }

func NewCard(t *testing.T) Card {
	t.Helper()
	key, err := secp256k1.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	return Card{key}
}

func (c Card) Address() string {
	hash := sha3.NewLegacyKeccak256()
	hash.Write(c.key.PubKey().SerializeUncompressed()[1:])
	return "0x" + hex.EncodeToString(hash.Sum(nil)[12:])
}

// sign returns R, S and V of the SHA-256 of the payload.
func (c Card) sign(payload string) string {
	digest := sha256.Sum256([]byte(payload))
	compact := ecdsa.SignCompact(c.key, digest[:], false)
	return "0x" + hex.EncodeToString(append(compact[1:], compact[0]-27))
}

// Phone is one registered device of the app.
type Phone struct {
	DeviceID string

	server, email, token string
	card                 Card
	http                 *http.Client
	answered             func(*testing.T, *http.Response)
}

type Request struct {
	ID          string
	SignPayload string
	Title       string
	Body        string
}

func (p *Phone) post(t *testing.T, path, token, body string) (int, http.Header, []byte) {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, p.server+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := p.http.Do(request)
	if err != nil {
		t.Fatalf("phone %s: %v", path, err)
	}
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("phone %s: %v", path, err)
	}
	if p.answered != nil {
		p.answered(t, response)
	}
	return response.StatusCode, response.Header, data
}

// redeem sends the registration of this phone, with the payload signed by the
// given card.
func (p *Phone) redeem(t *testing.T, inviteToken, invitePayload string, signer Card) (int, http.Header, []byte) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{
		"invite_token": invitePayload, "public_key": p.card.Address(), "signed_msg": signer.sign(invitePayload),
		// One phone, one user: the add-on refuses a fingerprint it has.
		"device_type": "android", "fingerprint": "software-card " + p.card.Address(),
	})
	return p.post(t, PathRegister, inviteToken, string(body))
}

// register redeems what the account page shows with the card.
func (p *Phone) register(t *testing.T, inviteToken, invitePayload string) {
	t.Helper()
	// Whoever does not hold the card cannot register its address, and the
	// invite stays.
	if status, _, data := p.redeem(t, inviteToken, invitePayload, NewCard(t)); status != http.StatusForbidden {
		t.Fatalf("register with the signature of another card: %d %s", status, data)
	}
	status, header, data := p.redeem(t, inviteToken, invitePayload, p.card)
	var registered struct {
		ID     int64  `json:"ID"`
		Status string `json:"Status"`
	}
	if status != http.StatusOK || json.Unmarshal(data, &registered) != nil || registered.Status != "pending" {
		t.Fatalf("register: %d %s", status, data)
	}
	p.DeviceID, p.token = strconv.FormatInt(registered.ID, 10), header.Get(deviceTokenHeader)
	if p.token == "" {
		t.Fatalf("register: no %s", deviceTokenHeader)
	}
}

// Details returns the status of get-details and whether it lists this device.
func (p *Phone) Details(t *testing.T) (int, bool) {
	t.Helper()
	status, _, data := p.post(t, PathDetails, p.token, "")
	if status != http.StatusOK {
		return status, false
	}
	var details struct {
		Devices []struct {
			ID int64 `json:"id"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(data, &details); err != nil {
		t.Fatalf("get-details: %v: %s", err, data)
	}
	for _, device := range details.Devices {
		if strconv.FormatInt(device.ID, 10) == p.DeviceID {
			return status, true
		}
	}
	return status, false
}

// waiting are the requests that wait on the phone.
func (p *Phone) waiting(t *testing.T) []Request {
	t.Helper()
	status, _, data := p.post(t, PathRequests, p.token, "")
	var list []struct {
		ID     string `json:"auth_req_id"`
		Status string `json:"status"`
		Notify struct {
			Data struct {
				SignPayload string `json:"sign_payload"`
			} `json:"data"`
			Notification struct {
				Title string `json:"title"`
				Body  string `json:"body"`
			} `json:"notification"`
		} `json:"notify"`
	}
	if status != http.StatusOK || json.Unmarshal(data, &list) != nil {
		t.Fatalf("get-requests: %d %s", status, data)
	}
	var waiting []Request
	for _, r := range list {
		if r.Status == "pending" {
			waiting = append(waiting, Request{ID: r.ID, SignPayload: r.Notify.Data.SignPayload, Title: r.Notify.Notification.Title, Body: r.Notify.Notification.Body})
		}
	}
	return waiting
}

// pending is the newest request that waits on the phone.
func (p *Phone) pending(t *testing.T) Request {
	t.Helper()
	// A request that nobody answered stays until it expires, so the newest is
	// the last.
	waiting := p.waiting(t)
	if len(waiting) == 0 {
		t.Fatal("no request waits on the phone")
	}
	return waiting[len(waiting)-1]
}

// consent approves a request with a card, and returns the status.
func (p *Phone) consent(t *testing.T, r Request, card Card) int {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"auth_req_id": r.ID, "email": p.email, "device_id": p.DeviceID, "signed_msg": card.sign(r.SignPayload)})
	status, _, _ := p.post(t, PathConsent, p.token, string(body))
	return status
}
