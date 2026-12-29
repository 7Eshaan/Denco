package compact

import (
	"net/netip"
	"testing"
)

func BenchmarkAppendIPv4(b *testing.B) {
	a := netip.MustParseAddrPort("198.51.100.12:6881")
	buf := make([]byte, 0, 64)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		buf = Append(buf[:0], a)
	}
	_ = buf
}

func BenchmarkParseIPv4(b *testing.B) {
	var raw []byte
	for i := 0; i < 50; i++ {
		raw = Append(raw, netip.AddrPortFrom(netip.AddrFrom4([4]byte{198, 51, 100, byte(i + 1)}), uint16(6881+i)))
	}
	s := string(raw)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = Parse(s, 4)
	}
}
