package dht

import (
	"bytes"
	"net/netip"
	"testing"
	"time"
)

func BenchmarkTableClosest(b *testing.B) {
	self := NewID()
	tbl := newTable(self)
	now := time.Now()
	for i := 0; i < 200; i++ {
		id := NewID()
		addr := netip.AddrPortFrom(netip.AddrFrom4([4]byte{10, byte(i >> 8), byte(i), 1}), uint16(6881+i))
		tbl.seen(NodeInfo{ID: id, Addr: addr}, now)
	}
	target := NewID()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = tbl.closest(target, K)
	}
}

func BenchmarkDecodeNodes(b *testing.B) {
	raw := string(bytes.Repeat([]byte("01234567890123456789\xc6\x33\x64\x01\x1a\xe1"), 16))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = decodeNodes(raw, false)
	}
}
