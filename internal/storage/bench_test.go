package storage

import (
	"bytes"
	"testing"
)

func openBenchLayout(b *testing.B, root string, opts Options, files ...any) *Storage {
	b.Helper()
	l, err := NewLayout(root, mkInfo("t", files...))
	if err != nil {
		b.Fatal(err)
	}
	s, err := Open(l, opts)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { s.Close() })
	return s
}

func BenchmarkStorageConcurrentRead(b *testing.B) {
	const pieceLen = 256 << 10
	const numPieces = 64
	s := openBenchLayout(b, b.TempDir(), Options{}, "data.bin", pieceLen*numPieces)
	data := bytes.Repeat([]byte{0xab}, pieceLen)
	for i := 0; i < numPieces; i++ {
		if _, err := s.WriteAt(data, int64(i)*pieceLen); err != nil {
			b.Fatal(err)
		}
	}
	b.SetBytes(pieceLen)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		buf := make([]byte, pieceLen)
		i := 0
		for pb.Next() {
			if _, err := s.ReadAt(buf, int64(i%numPieces)*pieceLen); err != nil {
				b.Error(err)
				return
			}
			i++
		}
	})
}

func BenchmarkStorageSyncClean(b *testing.B) {
	var files []any
	for i := 0; i < 16; i++ {
		files = append(files, string(rune('a'+i))+".bin", 4096)
	}
	s := openBenchLayout(b, b.TempDir(), Options{}, files...)
	if _, err := s.WriteAt(make([]byte, 16*4096), 0); err != nil {
		b.Fatal(err)
	}
	if err := s.Sync(); err != nil {
		b.Fatal(err)
	}
	buf := make([]byte, 16*4096)
	if _, err := s.ReadAt(buf, 0); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := s.Sync(); err != nil {
			b.Fatal(err)
		}
	}
}
