// Package compact reads and writes the "compact" peer address format
// shared by trackers (BEP 23, BEP 7), peer exchange (BEP 11) and the DHT
// (BEP 5): an IPv4 peer is 4 address bytes + 2 port bytes (big-endian),
// an IPv6 peer 16 + 2.
package compact

import (
	"encoding/binary"
	"net/netip"
)

// Sizes of one entry.
const (
	IPv4Len = 4 + 2
	IPv6Len = 16 + 2
)

// Append adds a in compact form: 6 bytes if it is IPv4 (or IPv4-mapped
// IPv6), else 18.
func Append(b []byte, a netip.AddrPort) []byte {
	ip := a.Addr().Unmap()
	if ip.Is4() {
		arr := ip.As4()
		b = append(b, arr[:]...)
	} else {
		arr := ip.As16()
		b = append(b, arr[:]...)
	}
	return binary.BigEndian.AppendUint16(b, a.Port())
}

// ParseOne decodes a single compact peer entry of ipLen+2 bytes (ipLen 4 or 16)
// without heap allocations.
func ParseOne(s string, ipLen int) (netip.AddrPort, bool) {
	if len(s) != ipLen+2 {
		return netip.AddrPort{}, false
	}
	switch ipLen {
	case 4:
		ip := netip.AddrFrom4([4]byte{s[0], s[1], s[2], s[3]})
		port := uint16(s[4])<<8 | uint16(s[5])
		return netip.AddrPortFrom(ip, port), true
	case 16:
		var a16 [16]byte
		copy(a16[:], s[:16])
		ip := netip.AddrFrom16(a16).Unmap()
		port := uint16(s[16])<<8 | uint16(s[17])
		return netip.AddrPortFrom(ip, port), true
	default:
		return netip.AddrPort{}, false
	}
}

// Parse decodes every whole entry of s, where each address is ipLen bytes
// (4 or 16), in order and unfiltered (IPv4-mapped addresses are unmapped).
// A trailing partial entry is ignored. Callers drop what they can't use,
// usually with Usable.
func Parse(s string, ipLen int) []netip.AddrPort {
	entry := ipLen + 2
	out := make([]netip.AddrPort, 0, len(s)/entry)
	switch ipLen {
	case 4:
		for i := 0; i+IPv4Len <= len(s); i += IPv4Len {
			ip := netip.AddrFrom4([4]byte{s[i], s[i+1], s[i+2], s[i+3]})
			port := uint16(s[i+4])<<8 | uint16(s[i+5])
			out = append(out, netip.AddrPortFrom(ip, port))
		}
	case 16:
		var a16 [16]byte
		for i := 0; i+IPv6Len <= len(s); i += IPv6Len {
			copy(a16[:], s[i:i+16])
			ip := netip.AddrFrom16(a16).Unmap()
			port := uint16(s[i+16])<<8 | uint16(s[i+17])
			out = append(out, netip.AddrPortFrom(ip, port))
		}
	}
	return out
}

// Usable reports whether a could be a peer: a real unicast address with a
// non-zero port.
func Usable(a netip.AddrPort) bool {
	ip := a.Addr()
	return a.IsValid() && a.Port() != 0 && !ip.IsUnspecified() && !ip.IsMulticast()
}
