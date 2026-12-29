package udpmux

import (
	"net"
	"testing"
)

func BenchmarkMuxDispatch(b *testing.B) {
	m, err := Listen("udp4", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	defer m.Close()
	ep := m.Endpoint(IsUTP, 4096)

	sender, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(m.Addr()))
	if err != nil {
		b.Fatal(err)
	}
	defer sender.Close()

	pkt := make([]byte, 1200)
	pkt[0] = 0x01 // uTP stData, version 1
	recvBuf := make([]byte, 2048)

	b.SetBytes(int64(len(pkt)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := sender.Write(pkt); err != nil {
			b.Fatal(err)
		}
		if _, _, err := ep.ReadFromUDPAddrPort(recvBuf); err != nil {
			b.Fatal(err)
		}
	}
}
