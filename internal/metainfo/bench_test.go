package metainfo

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/7Eshaan/Denco/internal/bencode"
)

func BenchmarkParseLargeTorrent(b *testing.B) {
	const numFiles = 500
	const fileSize = 1024 * 1024
	const pieceLen = 262144
	files := make([]any, numFiles)
	for i := range files {
		files[i] = map[string]any{
			"length": int64(fileSize),
			"path":   []any{"dir", fmt.Sprintf("file-%04d.bin", i)},
		}
	}
	numPieces := (numFiles*fileSize + pieceLen - 1) / pieceLen
	raw, err := bencode.Encode(map[string]any{
		"announce": "http://tracker.example.com/announce",
		"info": map[string]any{
			"name":         "large-torrent",
			"piece length": int64(pieceLen),
			"pieces":       string(bytes.Repeat([]byte("01234567890123456789"), numPieces)),
			"files":        files,
		},
	})
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Parse(raw); err != nil {
			b.Fatal(err)
		}
	}
}
