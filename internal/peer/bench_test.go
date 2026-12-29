package peer

import (
	"context"
	"net"
	"net/netip"
	"testing"

	"github.com/7Eshaan/Denco/internal/metainfo"
	"github.com/7Eshaan/Denco/internal/peerid"
)

func benchPair(b *testing.B, opts Options) (*Conn, *Conn) {
	b.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	defer ln.Close()

	accOpts := opts
	accOpts.PeerID = peerid.New()
	opts.PeerID = peerid.New()

	type res struct {
		c   *Conn
		err error
	}
	ch := make(chan res, 1)
	go func() {
		nc, err := ln.Accept()
		if err != nil {
			ch <- res{nil, err}
			return
		}
		c, err := Accept(nc, func(h metainfo.Hash) bool { return h == testInfoHash }, accOpts)
		ch <- res{c, err}
	}()
	d, err := Dial(context.Background(), netip.MustParseAddrPort(ln.Addr().String()), testInfoHash, opts)
	if err != nil {
		b.Fatal(err)
	}
	r := <-ch
	if r.err != nil {
		d.Close()
		b.Fatal(r.err)
	}
	b.Cleanup(func() { d.Close(); r.c.Close() })
	return d, r.c
}

func BenchmarkConnPieceBlocks(b *testing.B) {
	d, acc := benchPair(b, Options{})
	payload := make([]byte, BlockSize)
	for i := range payload {
		payload[i] = byte(i)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range b.N {
			m := <-acc.Incoming()
			if m == nil {
				return
			}
		}
	}()
	b.SetBytes(BlockSize)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := d.Send(Piece(uint32(i), 0, payload)); err != nil {
			b.Fatal(err)
		}
	}
	<-done
}
