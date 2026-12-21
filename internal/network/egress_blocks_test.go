package network

import (
	"net/netip"
	"testing"
)

func TestEgressBlocks(t *testing.T) {
	a, b := netip.MustParseAddr("91.246.31.10"), netip.MustParseAddr("91.246.31.11")
	blocks := EgressBlocks(netip.MustParsePrefix("100.67.0.0/17"), 26, []netip.Addr{a, b})
	if len(blocks) != 512 {
		t.Fatalf("got %d blocks, want 512", len(blocks))
	}
	cases := []struct {
		index int
		cidr  string
		addr  netip.Addr
	}{
		{0, "100.67.0.0/26", a},
		{1, "100.67.0.64/26", b},
		{2, "100.67.0.128/26", a},
		{511, "100.67.127.192/26", b},
	}
	for _, c := range cases {
		got := blocks[c.index]
		if got.CIDR.String() != c.cidr || got.Address != c.addr {
			t.Errorf("block %d = %s -> %s, want %s -> %s", c.index, got.CIDR, got.Address, c.cidr, c.addr)
		}
	}
}

func TestEgressBlocksInvalid(t *testing.T) {
	a := []netip.Addr{netip.MustParseAddr("91.246.31.10")}
	if got := EgressBlocks(netip.MustParsePrefix("100.67.0.0/17"), 16, a); got != nil {
		t.Errorf("block prefix shorter than range: got %d blocks", len(got))
	}
	if got := EgressBlocks(netip.MustParsePrefix("100.67.0.0/17"), 26, nil); got != nil {
		t.Errorf("no addresses: got %d blocks", len(got))
	}
}

func TestEgressAddressFor(t *testing.T) {
	a, b := netip.MustParseAddr("91.246.31.10"), netip.MustParseAddr("91.246.31.11")
	cfg := Config{
		Services: Services{IdentityRange: "100.67.0.0/17"},
		Egress:   Egress{Addresses: []netip.Addr{a, b}, BlockPrefix: 26},
	}
	cases := []struct {
		identity string
		want     netip.Addr
		ok       bool
	}{
		{"100.67.0.1", a, true},
		{"100.67.0.65", b, true},
		{"100.67.127.254", b, true},
		{"100.67.128.1", netip.Addr{}, false},
	}
	for _, c := range cases {
		got, ok := EgressAddressFor(netip.MustParseAddr(c.identity), cfg)
		if got != c.want || ok != c.ok {
			t.Errorf("EgressAddressFor(%s) = %s, %v; want %s, %v", c.identity, got, ok, c.want, c.ok)
		}
	}
	for _, block := range EgressBlocks(netip.MustParsePrefix("100.67.0.0/17"), 26, cfg.Egress.Addresses) {
		got, _ := EgressAddressFor(block.CIDR.Addr().Next(), cfg)
		if got != block.Address {
			t.Fatalf("identity in %s maps to %s, block says %s", block.CIDR, got, block.Address)
		}
	}
}
