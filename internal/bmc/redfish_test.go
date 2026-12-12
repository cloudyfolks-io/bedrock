package bmc_test

import (
	"context"
	"encoding/pem"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/cloudyfolks-io/bedrock/internal/bmc"
	"github.com/cloudyfolks-io/bedrock/internal/bmc/bmctest"
)

func client(t *testing.T, server *bmctest.Server, mutate func(*bmc.Config)) *bmc.Redfish {
	t.Helper()
	cfg := bmc.Config{Address: server.URL, Username: server.Username, Password: server.Password, InsecureSkipVerify: true}
	if mutate != nil {
		mutate(&cfg)
	}
	c, err := bmc.NewRedfish(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestSystemReadsTheOnlySystemWithMACs(t *testing.T) {
	server := bmctest.New(true, &bmctest.System{ID: "1", UUID: "4C4C4544-0042-3510-8051-B4C04F4E3732", MACs: []string{"B4-96-91-00-00-01", "00:00:00:00:00:00"}})
	defer server.Close()
	system, err := client(t, server, nil).System(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	if system.ID != "1" || system.UUID != "4c4c4544-0042-3510-8051-b4c04f4e3732" || system.PowerState != bmc.PowerOn {
		t.Fatalf("system %+v", system)
	}
	if !slices.Equal(system.MACs, []string{"b4:96:91:00:00:01"}) {
		t.Fatalf("macs %v", system.MACs)
	}
}

func TestSystemNeedsSystemIDWhenTheBMCHasSeveral(t *testing.T) {
	server := bmctest.New(false, &bmctest.System{ID: "a"}, &bmctest.System{ID: "b", UUID: "u-b"})
	defer server.Close()
	_, err := client(t, server, nil).System(context.Background(), false)
	if err == nil || !strings.Contains(err.Error(), "set spec.bmc.systemID") {
		t.Fatalf("err %v", err)
	}
	system, err := client(t, server, func(c *bmc.Config) { c.SystemID = "b" }).System(context.Background(), false)
	if err != nil || system.UUID != "u-b" {
		t.Fatalf("system %+v err %v", system, err)
	}
}

func TestForceOffPostsTheResetAction(t *testing.T) {
	server := bmctest.New(true, &bmctest.System{ID: "System.Embedded.1", AllowedResets: []string{"On", "ForceOff", "GracefulShutdown"}})
	defer server.Close()
	c := client(t, server, nil)
	if err := c.ForceOff(context.Background()); err != nil {
		t.Fatal(err)
	}
	state := server.SystemState("System.Embedded.1")
	if !slices.Equal(state.Resets, []string{"ForceOff"}) || state.PowerState != bmc.PowerOff {
		t.Fatalf("state %+v", state)
	}
	if !slices.Contains(server.Requests(), "POST /redfish/v1/Systems/System.Embedded.1/Actions/ComputerSystem.Reset") {
		t.Fatalf("requests %v", server.Requests())
	}
}

func TestForceOffRefusesWhenTheBMCDoesNotOfferIt(t *testing.T) {
	server := bmctest.New(true, &bmctest.System{ID: "1", AllowedResets: []string{"On", "GracefulShutdown"}})
	defer server.Close()
	err := client(t, server, nil).ForceOff(context.Background())
	if err == nil || !strings.Contains(err.Error(), "does not offer the reset type ForceOff") {
		t.Fatalf("err %v", err)
	}
	if len(server.SystemState("1").Resets) != 0 {
		t.Fatal("no reset may be sent")
	}
}

func TestErrorsCarryTheHTTPStatus(t *testing.T) {
	server := bmctest.New(true, &bmctest.System{ID: "1"})
	defer server.Close()
	_, err := client(t, server, func(c *bmc.Config) { c.Password = "wrong" }).System(context.Background(), false)
	if err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Fatalf("err %v", err)
	}
	server.FailNext(http.StatusInternalServerError)
	_, err = client(t, server, nil).System(context.Background(), false)
	if err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("err %v", err)
	}
}

func TestTLSVerifiesTheBMCCertificate(t *testing.T) {
	server := bmctest.New(true, &bmctest.System{ID: "1"})
	defer server.Close()
	_, err := client(t, server, func(c *bmc.Config) { c.InsecureSkipVerify = false }).System(context.Background(), false)
	if err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("an unknown CA must fail: %v", err)
	}
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if _, err := client(t, server, func(c *bmc.Config) { c.InsecureSkipVerify = false; c.CA = ca }).System(context.Background(), false); err != nil {
		t.Fatalf("the CA from ca.crt must verify: %v", err)
	}
}

func TestNewRedfishChecksTheConfiguration(t *testing.T) {
	for address, want := range map[string]error{
		"ipmi://10.1.0.11":        bmc.ErrUnsupportedProtocol,
		"ipmi+lanplus://10.1.0.1": bmc.ErrUnsupportedProtocol,
		"10.1.0.11":               bmc.ErrUnsupportedProtocol,
	} {
		if _, err := bmc.NewRedfish(bmc.Config{Address: address, Username: "u", Password: "p"}); !errors.Is(err, want) {
			t.Errorf("%s: err %v", address, err)
		}
	}
	for _, address := range []string{"https://", "https://u:p@bmc", "https://bmc/other", "https://bmc?x=1"} {
		if _, err := bmc.NewRedfish(bmc.Config{Address: address, Username: "u", Password: "p"}); err == nil {
			t.Errorf("%s must be refused", address)
		}
	}
	for _, address := range []string{"https://bmc", "https://bmc/", "https://bmc:8443/redfish/v1", "redfish://bmc", "http://10.0.0.11:8000"} {
		if _, err := bmc.NewRedfish(bmc.Config{Address: address, Username: "u", Password: "p"}); err != nil {
			t.Errorf("%s: %v", address, err)
		}
	}
	if _, err := bmc.NewRedfish(bmc.Config{Address: "https://bmc", Username: "u"}); err == nil {
		t.Error("a missing password must be refused")
	}
	if _, err := bmc.NewRedfish(bmc.Config{Address: "https://bmc", Username: "u", Password: "p", CA: []byte("junk")}); err == nil {
		t.Error("a ca.crt without PEM must be refused")
	}
}

func TestLinksToOtherHostsAreRefused(t *testing.T) {
	evil := bmctest.New(false, &bmctest.System{ID: "x"})
	defer evil.Close()
	server := bmctest.New(false, &bmctest.System{ID: "1", EthernetLink: evil.URL + "/redfish/v1/Systems/x/EthernetInterfaces"})
	defer server.Close()
	_, err := client(t, server, nil).System(context.Background(), true)
	if err == nil || !strings.Contains(err.Error(), "want a path on the BMC") {
		t.Fatalf("err %v", err)
	}
	if _, err := client(t, server, func(c *bmc.Config) { c.SystemID = "../../.." }).System(context.Background(), false); err == nil {
		t.Fatal("a missing system must fail")
	}
	if len(evil.Requests()) != 0 {
		t.Fatal("no request may reach another host")
	}
}

func TestIdentity(t *testing.T) {
	cases := []struct {
		name   string
		system bmc.System
		uuid   string
		macs   []string
		want   bool
	}{
		{"uuid", bmc.System{UUID: "4c4c4544-0042-3510-8051-b4c04f4e3732"}, "4C4C4544-0042-3510-8051-B4C04F4E3732", nil, true},
		{"uuid byte order", bmc.System{UUID: "44454c4c-4200-1035-8051-b4c04f4e3732"}, "4c4c4544-0042-3510-8051-b4c04f4e3732", nil, true},
		{"uuid differs, mac matches", bmc.System{UUID: "11111111-0042-3510-8051-b4c04f4e3732", MACs: []string{"aa:bb:cc:dd:ee:ff"}}, "4c4c4544-0042-3510-8051-b4c04f4e3732", []string{"AA:BB:CC:DD:EE:FF"}, false},
		{"mac", bmc.System{MACs: []string{"aa:bb:cc:dd:ee:ff"}}, "", []string{"AA:BB:CC:DD:EE:FF"}, true},
		{"mac only on bmc side uuid", bmc.System{UUID: "x", MACs: []string{"aa:bb:cc:dd:ee:ff"}}, "", []string{"aa:bb:cc:dd:ee:01"}, false},
		{"nothing", bmc.System{}, "", []string{"aa:bb:cc:dd:ee:ff"}, false},
	}
	for _, tc := range cases {
		if got, why := bmc.Identity(tc.system, tc.uuid, tc.macs); got != tc.want {
			t.Errorf("%s: got %v (%s)", tc.name, got, why)
		}
	}
}
