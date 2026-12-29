package torrent

import (
	"bytes"
	"context"
	"crypto/sha1"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/7Eshaan/Denco/internal/bencode"
	"github.com/7Eshaan/Denco/internal/bitfield"
	"github.com/7Eshaan/Denco/internal/metainfo"
	"github.com/7Eshaan/Denco/internal/peer"
	"github.com/7Eshaan/Denco/internal/peerid"
	"github.com/7Eshaan/Denco/internal/storage"
)

func makeBenchTorrent(b *testing.B, pieceLen int64, totalSize int) (*metainfo.MetaInfo, []byte) {
	b.Helper()
	data := make([]byte, totalSize)
	for i := range data {
		data[i] = byte(i*31 + i/257)
	}
	var hashes bytes.Buffer
	for off := 0; off < len(data); off += int(pieceLen) {
		end := min(off+int(pieceLen), len(data))
		h := sha1.Sum(data[off:end])
		hashes.Write(h[:])
	}
	raw, err := bencode.Encode(map[string]any{
		"info": map[string]any{
			"name":         "bench.bin",
			"piece length": pieceLen,
			"length":       int64(len(data)),
			"pieces":       hashes.String(),
		},
	})
	if err != nil {
		b.Fatal(err)
	}
	mi, err := metainfo.Parse(raw)
	if err != nil {
		b.Fatal(err)
	}
	return mi, data
}

func BenchmarkDencoToDencoTransfer(b *testing.B) {
	const pieceLen = 256 << 10
	const totalSize = 4 << 20 // 4 MiB per iteration
	mi, data := makeBenchTorrent(b, pieceLen, totalSize)

	seedDir := b.TempDir()
	if err := os.WriteFile(filepath.Join(seedDir, mi.Info.Name), data, 0o644); err != nil {
		b.Fatal(err)
	}
	seedLayout, err := storage.NewLayout(seedDir, &mi.Info)
	if err != nil {
		b.Fatal(err)
	}
	seedSt, err := storage.Open(seedLayout, storage.Options{AllowExisting: true})
	if err != nil {
		b.Fatal(err)
	}
	defer seedSt.Close()

	seedHave := bitfield.New(mi.Info.NumPieces())
	seedHave.SetAll()
	seedID := peerid.New()
	ln, err := Listen("127.0.0.1:0", peer.Options{PeerID: seedID}, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer ln.Close()

	seedCfg := Config{
		PeerID:        seedID,
		Port:          ln.Port(),
		Tick:          50 * time.Millisecond,
		ChokeInterval: 100 * time.Millisecond,
	}
	seedSess := New(mi, seedSt, seedHave, seedCfg)
	ln.Add(seedSess)
	seedCtx, seedCancel := context.WithCancel(context.Background())
	seedDone := make(chan error, 1)
	go func() { seedDone <- seedSess.Run(seedCtx) }()
	defer func() {
		seedCancel()
		<-seedDone
	}()

	b.SetBytes(totalSize)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		leechDir := b.TempDir()
		leechLayout, err := storage.NewLayout(leechDir, &mi.Info)
		if err != nil {
			b.Fatal(err)
		}
		leechSt, err := storage.Open(leechLayout, storage.Options{})
		if err != nil {
			b.Fatal(err)
		}
		leechCfg := Config{
			PeerID: peerid.New(),
			NoSeed: true,
			Tick:   50 * time.Millisecond,
		}
		leechSess := New(mi, leechSt, nil, leechCfg)
		leechSess.AddPeers([]netip.AddrPort{ln.Addr()})
		if err := leechSess.Run(context.Background()); err != nil {
			leechSt.Close()
			b.Fatal(err)
		}
		leechSt.Close()
	}
}
