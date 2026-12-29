package bencode

import (
	"bytes"
	"testing"
)

func makeLargeTorrentBytes() []byte {
	files := make([]any, 500)
	for i := range files {
		files[i] = map[string]any{
			"length": int64(1024 * 1024),
			"path":   []any{"dir", "subdir", "file.bin"},
		}
	}
	pieces := bytes.Repeat([]byte("01234567890123456789"), 20_000) // 400 KB
	root := map[string]any{
		"announce":      "http://tracker.example.com/announce",
		"announce-list": []any{[]any{"http://t1.example.com/announce"}, []any{"udp://t2.example.com:6969"}},
		"comment":       "benchmark torrent",
		"created by":    "denco-bench",
		"creation date": int64(1700000000),
		"info": map[string]any{
			"name":         "big-release",
			"piece length": int64(262144),
			"pieces":       string(pieces),
			"files":        files,
		},
	}
	b, err := Encode(root)
	if err != nil {
		panic(err)
	}
	return b
}

func makeKRPCPacket() []byte {
	b, err := Encode(map[string]any{
		"t": "ab",
		"y": "r",
		"r": map[string]any{
			"id":    "01234567890123456789",
			"token": "tok12345",
			"nodes": string(bytes.Repeat([]byte("01234567890123456789\x7f\x00\x00\x01\x1a\xe1"), 8)),
		},
	})
	if err != nil {
		panic(err)
	}
	return b
}

func BenchmarkDictSpansLarge(b *testing.B) {
	raw := makeLargeTorrentBytes()
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := DictSpans(raw); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeLarge(b *testing.B) {
	raw := makeLargeTorrentBytes()
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Decode(raw); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecodeKRPC(b *testing.B) {
	raw := makeKRPCPacket()
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Decode(raw); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkEncodeKRPC(b *testing.B) {
	nodes := bytes.Repeat([]byte("01234567890123456789\x7f\x00\x00\x01\x1a\xe1"), 8)
	msg := map[string]any{
		"t": "ab",
		"y": "r",
		"r": map[string]any{
			"id":    "01234567890123456789",
			"token": "tok12345",
			"nodes": nodes,
		},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Encode(msg); err != nil {
			b.Fatal(err)
		}
	}
}
