package utp

import (
	"context"
	"io"
	"net"
	"testing"
	"time"
)

func BenchmarkUTPTransfer(b *testing.B) {
	pc1, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		b.Fatal(err)
	}
	pc2, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		pc1.Close()
		b.Fatal(err)
	}
	s1 := NewSocket(pc1, Config{})
	s2 := NewSocket(pc2, Config{})
	defer s1.Close()
	defer s2.Close()

	acc := make(chan net.Conn, 1)
	go func() {
		c, _ := s2.Accept()
		acc <- c
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c1, err := s1.Dial(ctx, pc2.LocalAddr().(*net.UDPAddr).AddrPort())
	if err != nil {
		b.Fatal(err)
	}
	c2 := <-acc
	defer c1.Close()
	defer c2.Close()

	const chunk = 64 << 10
	wbuf := make([]byte, chunk)
	rbuf := make([]byte, chunk)
	errCh := make(chan error, 1)
	go func() {
		for range b.N {
			if _, err := io.ReadFull(c2, rbuf); err != nil {
				errCh <- err
				return
			}
		}
		errCh <- nil
	}()

	b.SetBytes(chunk)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := c1.Write(wbuf); err != nil {
			b.Fatal(err)
		}
	}
	if err := <-errCh; err != nil {
		b.Fatal(err)
	}
}
