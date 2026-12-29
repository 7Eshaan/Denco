package engine

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/7Eshaan/Denco/internal/bencode"
	"github.com/7Eshaan/Denco/internal/bitfield"
	"github.com/7Eshaan/Denco/internal/metainfo"
	"github.com/7Eshaan/Denco/internal/ratelimit"
	"github.com/7Eshaan/Denco/internal/resume"
	"github.com/7Eshaan/Denco/internal/storage"
)

func makeEngineBenchTorrent(b *testing.B, name string, numFiles int) *metainfo.MetaInfo {
	b.Helper()
	const fileSize = 512 * 1024
	const pieceLen = 262144
	files := make([]any, numFiles)
	for i := range files {
		files[i] = map[string]any{
			"length": int64(fileSize),
			"path":   []any{"dir", fmt.Sprintf("f%04d.bin", i)},
		}
	}
	numPieces := (numFiles*fileSize + pieceLen - 1) / pieceLen
	raw, err := bencode.Encode(map[string]any{
		"info": map[string]any{
			"name":         name,
			"piece length": int64(pieceLen),
			"pieces":       string(bytes.Repeat([]byte("01234567890123456789"), numPieces)),
			"files":        files,
		},
	})
	if err != nil {
		b.Fatal(err)
	}
	mi, err := metainfo.Parse(raw)
	if err != nil {
		b.Fatal(err)
	}
	return mi
}

func BenchmarkViewListAndOverview(b *testing.B) {
	e, err := Open(Config{
		StateDir:    b.TempDir(),
		DownloadDir: b.TempDir(),
		ListenAddr:  "127.0.0.1:0",
	})
	if err != nil {
		b.Fatal(err)
	}
	defer e.Close()

	// Add 10 paused multi-file torrents (500 files, 1000 pieces each) directly into e.
	e.mu.Lock()
	for i := 0; i < 10; i++ {
		mi := makeEngineBenchTorrent(b, fmt.Sprintf("t%d", i), 500)
		layout, err := storage.NewLayout(e.cfg.DownloadDir, &mi.Info)
		if err != nil {
			b.Fatal(err)
		}
		have := bitfield.New(mi.Info.NumPieces())
		for p := 0; p < mi.Info.NumPieces()/2; p++ {
			have.Set(p)
		}
		var skip []int
		if i%2 == 1 {
			skip = []int{0, 1, 2}
		}
		t := &entry{
			id: i + 1, hash: mi.InfoHash, mi: mi, layout: layout, paused: true,
			have: have, queue: i + 1,
			downLim: ratelimit.New(0), upLim: ratelimit.New(0),
			state: resume.State{ID: i + 1, InfoHash: mi.InfoHash.String(), Name: mi.Info.Name, Skip: skip},
		}
		e.byID[t.id] = t
		e.byHash[t.hash] = t
	}
	e.mu.Unlock()

	b.Run("List", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = e.List()
		}
	})
	b.Run("Overview", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_ = e.Overview()
		}
	})
}
