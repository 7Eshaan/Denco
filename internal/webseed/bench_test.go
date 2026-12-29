package webseed

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/7Eshaan/Denco/internal/metainfo"
)

func BenchmarkWebSeedFetchKeepAlive(b *testing.B) {
	data := bytes.Repeat([]byte("abcdefgh"), 64<<10) // 512 KiB
	info := &metainfo.Info{
		Name:        "file.bin",
		PieceLength: 64 << 10,
		Pieces:      make([]metainfo.Hash, 8),
		Files:       []metainfo.File{{Length: int64(len(data))}},
		TotalLength: int64(len(data)),
	}
	var conns atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "file.bin", time.Time{}, bytes.NewReader(data))
	}))
	srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			conns.Add(1)
		}
	}
	srv.Start()
	defer srv.Close()

	c := NewClient(true)
	buf := make([]byte, 64<<10)
	ctx := context.Background()

	b.SetBytes(int64(len(buf)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		off := int64(i%8) * (64 << 10)
		if err := c.Fetch(ctx, srv.URL, info, off, buf, nil); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(conns.Load()), "tcp-conns")
}
