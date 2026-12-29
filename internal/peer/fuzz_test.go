package peer

import (
	"bytes"
	"testing"
)

func FuzzWireParsers(f *testing.F) {
	f.Add(Choke().Marshal())
	f.Add(Have(42).Marshal())
	f.Add(Request(Block{Index: 1, Begin: 0, Length: BlockSize}).Marshal())
	f.Add(Piece(1, 0, []byte("blockdata")).Marshal())
	f.Add([]byte("d5:added6:\x7f\x00\x00\x01\x1a\xe17:added.f1:\x017:dropped0:e"))
	f.Add([]byte("d1:md11:ut_metadatai1e6:ut_pexi2ee13:metadata_sizei1234e1:v11:Denco 0.3.4e"))

	f.Fuzz(func(t *testing.T, data []byte) {
		if m, err := ReadMessage(bytes.NewReader(data)); err == nil && m != nil {
			_, _ = ParseHave(m)
			_, _ = ParseBlock(m)
			_, _, _, _ = ParsePiece(m)
			_, _ = ParsePort(m)
			if _, body, err := ParseExtended(m); err == nil {
				_, _ = ParseExtHandshake(body)
				_, _ = ParsePEX(body)
			}
		}
		_, _ = ParsePEX(data)
		_, _ = ParseExtHandshake(data)
	})
}
