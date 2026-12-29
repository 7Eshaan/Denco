package dht

import "testing"

func FuzzDecode(f *testing.F) {
	f.Add([]byte("d1:ad2:id20:01234567890123456789e1:q4:ping1:t2:aa1:y1:qe"))
	f.Add([]byte("d1:rd2:id20:012345678901234567895:nodes26:01234567890123456789\x7f\x00\x00\x01\x1a\xe1e1:t2:aa1:y1:re"))
	f.Add([]byte("d1:eli201e9:some erre1:t2:aa1:y1:ee"))

	f.Fuzz(func(t *testing.T, data []byte) {
		m, err := decode(data)
		if err != nil {
			return
		}
		_ = decodeValues(m.body)
	})
}
