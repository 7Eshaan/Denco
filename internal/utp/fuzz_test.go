package utp

import (
	"bytes"
	"testing"
)

func FuzzParse(f *testing.F) {
	f.Add((&header{typ: stSyn, connID: 1, seq: 1, wnd: 65536}).marshal(nil, nil))
	f.Add((&header{typ: stData, connID: 42, ts: 100, tsDiff: 50, wnd: 1024, seq: 7, ack: 6, sack: []byte{0x05, 0, 0, 0}}).marshal(nil, []byte("hello")))
	f.Add((&header{typ: stState, connID: 42, seq: 8, ack: 7}).marshal(nil, nil))
	f.Add((&header{typ: stFin, connID: 42, seq: 9, ack: 7}).marshal(nil, nil))
	f.Add((&header{typ: stReset, connID: 42, seq: 10, ack: 7}).marshal(nil, nil))

	f.Fuzz(func(t *testing.T, data []byte) {
		h, payload, err := parse(data)
		if err != nil {
			return
		}
		enc := h.marshal(nil, payload)
		h2, payload2, err := parse(enc)
		if err != nil {
			t.Fatalf("re-encoded packet failed parse: %v", err)
		}
		if h.typ != h2.typ || h.connID != h2.connID || h.ts != h2.ts || h.tsDiff != h2.tsDiff ||
			h.wnd != h2.wnd || h.seq != h2.seq || h.ack != h2.ack ||
			!bytes.Equal(h.sack, h2.sack) || !bytes.Equal(payload, payload2) {
			t.Fatalf("round-trip mismatch: %+v vs %+v", h, h2)
		}
	})
}
