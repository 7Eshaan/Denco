package ipc

import (
	"context"
	"net"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/7Eshaan/Denco/internal/engine"
)

func BenchmarkClientPollKeepAlive(b *testing.B) {
	e, err := engine.Open(engine.Config{
		StateDir:    b.TempDir(),
		DownloadDir: b.TempDir(),
		ListenAddr:  "127.0.0.1:0",
	})
	if err != nil {
		b.Fatal(err)
	}
	defer e.Close()

	tok := NewToken()
	srv, addr, err := Serve(NewHandler(e, tok, func() {}, nil), nil)
	if err != nil {
		b.Fatal(err)
	}
	var conns atomic.Int64
	srv.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			conns.Add(1)
		}
	}
	defer srv.Close()

	c := NewClient(Info{Addr: addr.String(), Token: tok})
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := c.Status(ctx); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(conns.Load()), "tcp-conns")
}
