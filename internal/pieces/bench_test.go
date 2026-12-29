package pieces

import (
	"net/netip"
	"testing"

	"github.com/7Eshaan/Denco/internal/bitfield"
	"github.com/7Eshaan/Denco/internal/metainfo"
	"github.com/7Eshaan/Denco/internal/peer"
)

func benchInfo(n int, pieceLen int64) *metainfo.Info {
	return &metainfo.Info{
		Name:        "bench",
		PieceLength: pieceLen,
		Pieces:      make([]metainfo.Hash, n),
		Files:       []metainfo.File{{Length: int64(n) * pieceLen}},
		TotalLength: int64(n) * pieceLen,
	}
}

func BenchmarkManagerInteresting20k(b *testing.B) {
	info := benchInfo(20_000, 256<<10)
	have := bitfield.New(20_000)
	for i := 0; i < 19_000; i++ {
		have.Set(i)
	}
	m := NewManager(info, have, Config{})
	peerHas := bitfield.New(20_000)
	for i := 0; i < 19_000; i++ {
		peerHas.Set(i)
	}
	peerHas.Set(19_999)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !m.Interesting(peerHas) {
			b.Fatal("expected interesting")
		}
	}
}

func BenchmarkManagerBytesLeft20k(b *testing.B) {
	info := benchInfo(20_000, 256<<10)
	have := bitfield.New(20_000)
	for i := 0; i < 10_000; i++ {
		have.Set(i)
	}
	m := NewManager(info, have, Config{})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = m.BytesLeft()
	}
}

func BenchmarkManagerNextRequestsAndReceive(b *testing.B) {
	const numPieces = 10_000
	const pieceLen = 256 << 10 // 16 blocks per piece
	info := benchInfo(numPieces, pieceLen)
	peerHas := bitfield.New(numPieces)
	peerHas.SetAll()
	block := make([]byte, peer.BlockSize)
	peers := make([]PeerKey, 20)
	for i := range peers {
		peers[i] = netip.AddrPortFrom(netip.AddrFrom4([4]byte{10, 0, 0, byte(i + 1)}), 6881)
	}

	b.ReportAllocs()
	b.ResetTimer()
	m := NewManager(info, nil, Config{})
	for _, p := range peers {
		m.PeerBitfield(peerHas)
		_ = p
	}
	var queue []peer.Block
	for i := 0; i < b.N; i++ {
		p := peers[i%len(peers)]
		if len(queue) < 16 {
			reqs := m.NextRequests(p, peerHas, 32-len(queue))
			if len(reqs) == 0 {
				m = NewManager(info, nil, Config{})
				m.PeerBitfield(peerHas)
				reqs = m.NextRequests(p, peerHas, 32)
			}
			queue = append(queue, reqs...)
		}
		blk := queue[0]
		queue = queue[1:]
		res := m.BlockReceived(p, blk.Index, blk.Begin, block)
		if res.Complete {
			m.PieceVerified(int(blk.Index), true)
		}
	}
}
