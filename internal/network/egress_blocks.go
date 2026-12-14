package network

import (
	"encoding/binary"
	"net/netip"
)

const maxEgressBlockBits = 12

type EgressBlock struct {
	CIDR    netip.Prefix
	Address netip.Addr
}

func EgressBlocks(identityRange netip.Prefix, blockPrefix int, addresses []netip.Addr) []EgressBlock {
	identityRange = identityRange.Masked()
	if !identityRange.Addr().Is4() || len(addresses) == 0 || blockPrefix < identityRange.Bits() || blockPrefix > 32 || blockPrefix-identityRange.Bits() > maxEgressBlockBits {
		return nil
	}
	count := uint32(1) << (blockPrefix - identityRange.Bits())
	size := uint32(1) << (32 - blockPrefix)
	base := addrUint32(identityRange.Addr())
	blocks := make([]EgressBlock, count)
	for i := range count {
		blocks[i] = EgressBlock{
			CIDR:    netip.PrefixFrom(uint32Addr(base+i*size), blockPrefix),
			Address: addresses[int(i)%len(addresses)],
		}
	}
	return blocks
}

func EgressAddressFor(identity netip.Addr, cfg Config) (netip.Addr, bool) {
	egress := cfg.Egress
	identityRange, err := netip.ParsePrefix(cfg.Services.IdentityRange)
	if err != nil || !egress.Enabled() || !identity.Is4() || !identityRange.Contains(identity) || egress.BlockPrefix < identityRange.Bits() || egress.BlockPrefix > 32 {
		return netip.Addr{}, false
	}
	offset := addrUint32(identity) - addrUint32(identityRange.Masked().Addr())
	index := offset >> (32 - egress.BlockPrefix)
	return egress.Addresses[int(index)%len(egress.Addresses)], true
}

func addrUint32(a netip.Addr) uint32 {
	b := a.As4()
	return binary.BigEndian.Uint32(b[:])
}

func uint32Addr(v uint32) netip.Addr {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], v)
	return netip.AddrFrom4(b)
}
