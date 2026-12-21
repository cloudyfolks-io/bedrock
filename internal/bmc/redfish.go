// Package bmc talks to the baseboard management controller of a host over
// Redfish. The operator uses it to power off a dead host (fencing) and to
// check that the BMC belongs to the host it is configured for.
package bmc

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

const (
	PowerOn  = "On"
	PowerOff = "Off"

	resetForceOff  = "ForceOff"
	systemsPath    = "/redfish/v1/Systems"
	requestTimeout = 20 * time.Second
	maxBody        = 1 << 20
)

// ErrUnsupportedProtocol is returned for a BMC address that is not a
// Redfish http or https URL, for example ipmi://.
var ErrUnsupportedProtocol = errors.New("only Redfish (https:// or http://) is supported; use bedrock node fence --confirm-powered-off for this host")

// Config is how to reach one BMC.
type Config struct {
	Address            string
	SystemID           string
	Username           string
	Password           string
	CA                 []byte
	InsecureSkipVerify bool
}

// System is what the operator reads from the Redfish ComputerSystem.
type System struct {
	ID         string
	UUID       string
	Serial     string
	PowerState string
	MACs       []string
	resetPath  string
	resetTypes []string
}

// Client is the BMC as the operator uses it.
type Client interface {
	// System reads the ComputerSystem; withMACs also reads its
	// EthernetInterfaces.
	System(ctx context.Context, withMACs bool) (System, error)
	// ForceOff cuts the power at once, without a guest shutdown.
	ForceOff(ctx context.Context) error
}

// Redfish is a Client for a Redfish service.
type Redfish struct {
	base     *url.URL
	systemID string
	username string
	password string
	http     *http.Client
}

// NewRedfish checks the configuration and builds a client. It does not
// contact the BMC.
func NewRedfish(cfg Config) (*Redfish, error) {
	base, err := url.Parse(strings.TrimRight(strings.TrimSpace(cfg.Address), "/"))
	if err != nil {
		return nil, fmt.Errorf("bmc address: %w", err)
	}
	switch base.Scheme {
	case "https", "http":
	case "redfish":
		base.Scheme = "https"
	default:
		return nil, fmt.Errorf("bmc address %q: %w", cfg.Address, ErrUnsupportedProtocol)
	}
	if base.Host == "" || (base.Path != "" && base.Path != "/redfish/v1") || base.RawQuery != "" || base.User != nil {
		return nil, fmt.Errorf("bmc address %q: want scheme://host[:port]", cfg.Address)
	}
	base.Path = ""
	if cfg.Username == "" || cfg.Password == "" {
		return nil, errors.New("bmc credentials: the Secret needs the keys username and password")
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: cfg.InsecureSkipVerify} //nolint:gosec // an explicit per-host opt-in for self-signed BMC certificates
	if len(cfg.CA) > 0 {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(cfg.CA) {
			return nil, errors.New("bmc ca.crt holds no PEM certificate")
		}
		tlsConfig.RootCAs = pool
	}
	transport := &http.Transport{TLSClientConfig: tlsConfig, Proxy: nil, ResponseHeaderTimeout: requestTimeout, TLSHandshakeTimeout: 10 * time.Second}
	client := &http.Client{Transport: transport, Timeout: requestTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return &Redfish{base: base, systemID: cfg.SystemID, username: cfg.Username, password: cfg.Password, http: client}, nil
}

type odataRef struct {
	ID string `json:"@odata.id"`
}

type redfishSystem struct {
	ID           string   `json:"Id"`
	UUID         string   `json:"UUID"`
	SerialNumber string   `json:"SerialNumber"`
	PowerState   string   `json:"PowerState"`
	Ethernet     odataRef `json:"EthernetInterfaces"`
	Actions      struct {
		Reset struct {
			Target  string   `json:"target"`
			Allowed []string `json:"ResetType@Redfish.AllowableValues"`
		} `json:"#ComputerSystem.Reset"`
	} `json:"Actions"`
}

type redfishCollection struct {
	Members []odataRef `json:"Members"`
}

type redfishInterface struct {
	MACAddress          string `json:"MACAddress"`
	PermanentMACAddress string `json:"PermanentMACAddress"`
}

// resolve accepts only a path on the BMC itself, so a link in a response
// never sends the credentials to another host.
func (r *Redfish) resolve(path string) (string, error) {
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") {
		return "", fmt.Errorf("bmc returned the link %q, want a path on the BMC", path)
	}
	ref, err := url.Parse(path)
	if err != nil {
		return "", err
	}
	return r.base.ResolveReference(ref).String(), nil
}

func (r *Redfish) do(ctx context.Context, method, path string, body any, out any) error {
	target, err := r.resolve(path)
	if err != nil {
		return err
	}
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}
	request, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return err
	}
	request.SetBasicAuth(r.username, r.password)
	request.Header.Set("Accept", "application/json")
	request.Header.Set("OData-Version", "4.0")
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := r.http.Do(request)
	if err != nil {
		return fmt.Errorf("bmc %s %s: %w", method, path, err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxBody))
	if err != nil {
		return fmt.Errorf("bmc %s %s: %w", method, path, err)
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return fmt.Errorf("bmc %s %s: HTTP %d: %s", method, path, response.StatusCode, firstLine(raw))
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("bmc %s %s: %w", method, path, err)
	}
	return nil
}

func firstLine(raw []byte) string {
	text := strings.TrimSpace(string(raw))
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		text = text[:i]
	}
	if len(text) > 200 {
		text = text[:200]
	}
	return text
}

func (r *Redfish) systemPath(ctx context.Context) (string, error) {
	if r.systemID != "" {
		return systemsPath + "/" + url.PathEscape(r.systemID), nil
	}
	var systems redfishCollection
	if err := r.do(ctx, http.MethodGet, systemsPath, nil, &systems); err != nil {
		return "", err
	}
	if len(systems.Members) != 1 {
		return "", fmt.Errorf("bmc lists %d systems; set spec.bmc.systemID", len(systems.Members))
	}
	return systems.Members[0].ID, nil
}

// System reads the ComputerSystem of the host.
func (r *Redfish) System(ctx context.Context, withMACs bool) (System, error) {
	path, err := r.systemPath(ctx)
	if err != nil {
		return System{}, err
	}
	var raw redfishSystem
	if err := r.do(ctx, http.MethodGet, path, nil, &raw); err != nil {
		return System{}, err
	}
	system := System{ID: raw.ID, UUID: strings.ToLower(strings.TrimSpace(raw.UUID)), Serial: strings.TrimSpace(raw.SerialNumber), PowerState: raw.PowerState, resetPath: raw.Actions.Reset.Target, resetTypes: raw.Actions.Reset.Allowed}
	if system.resetPath == "" {
		system.resetPath = path + "/Actions/ComputerSystem.Reset"
	}
	if !withMACs || raw.Ethernet.ID == "" {
		return system, nil
	}
	var interfaces redfishCollection
	if err := r.do(ctx, http.MethodGet, raw.Ethernet.ID, nil, &interfaces); err != nil {
		return System{}, err
	}
	for _, member := range interfaces.Members {
		var nic redfishInterface
		if err := r.do(ctx, http.MethodGet, member.ID, nil, &nic); err != nil {
			return System{}, err
		}
		for _, mac := range []string{nic.MACAddress, nic.PermanentMACAddress} {
			if mac = NormalizeMAC(mac); mac != "" && !slices.Contains(system.MACs, mac) {
				system.MACs = append(system.MACs, mac)
			}
		}
	}
	return system, nil
}

// ForceOff asks the BMC to cut the power of the host.
func (r *Redfish) ForceOff(ctx context.Context) error {
	system, err := r.System(ctx, false)
	if err != nil {
		return err
	}
	if len(system.resetTypes) > 0 && !slices.Contains(system.resetTypes, resetForceOff) {
		return fmt.Errorf("bmc system %s does not offer the reset type ForceOff (offers %s)", system.ID, strings.Join(system.resetTypes, ", "))
	}
	return r.do(ctx, http.MethodPost, system.resetPath, map[string]string{"ResetType": resetForceOff}, nil)
}

// NormalizeMAC returns a MAC address in lower case with colons, or "" for
// an empty or all-zero address.
func NormalizeMAC(mac string) string {
	mac = strings.ToLower(strings.TrimSpace(strings.ReplaceAll(mac, "-", ":")))
	if mac == "" || strings.Trim(mac, "0:") == "" {
		return ""
	}
	return mac
}

// Identity tells whether the BMC system is the host: the SMBIOS UUID
// matches, or one MAC address of the BMC is a NIC of the host. The second
// value says why.
func Identity(system System, hostUUID string, hostMACs []string) (bool, string) {
	hostUUID = strings.ToLower(strings.TrimSpace(hostUUID))
	if system.UUID != "" && hostUUID != "" {
		if system.UUID == hostUUID || system.UUID == swapUUID(hostUUID) {
			return true, "the system UUID " + hostUUID + " matches"
		}
		return false, fmt.Sprintf("the BMC system UUID %s is not the host UUID %s", system.UUID, hostUUID)
	}
	for _, mac := range hostMACs {
		if mac = NormalizeMAC(mac); mac != "" && slices.Contains(system.MACs, mac) {
			return true, "the MAC address " + mac + " matches"
		}
	}
	if len(system.MACs) == 0 && (system.UUID == "" || hostUUID == "") {
		return false, "neither a system UUID nor MAC addresses to compare: the BMC or the host agent reports none"
	}
	return false, "no MAC address of the BMC system is a NIC of the host"
}

// swapUUID swaps the byte order of the first three groups. Some firmware
// encodes them little-endian, as SMBIOS 2.6 does, and the BMC does not.
func swapUUID(uuid string) string {
	groups := strings.Split(uuid, "-")
	if len(groups) != 5 {
		return uuid
	}
	for i := range 3 {
		group := groups[i]
		if len(group)%2 != 0 {
			return uuid
		}
		var swapped strings.Builder
		for j := len(group) - 2; j >= 0; j -= 2 {
			swapped.WriteString(group[j : j+2])
		}
		groups[i] = swapped.String()
	}
	return strings.Join(groups, "-")
}
