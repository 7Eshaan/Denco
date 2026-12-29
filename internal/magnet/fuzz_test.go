package magnet

import "testing"

func FuzzParse(f *testing.F) {
	f.Add("magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=test&tr=http%3A%2F%2Fexample.com%2Fannounce")
	f.Add("magnet:?xt=urn:btih:MFRGGZDFMZTWQ2LKNNWG23TPOBYXE43U&ws=https%3A%2F%2Fmirror.example.com%2Ffile&x.pe=127.0.0.1:6881")
	f.Add("magnet:?")

	f.Fuzz(func(t *testing.T, uri string) {
		m, err := Parse(uri)
		if err != nil {
			return
		}
		m2, err := Parse(m.String())
		if err != nil {
			t.Fatalf("re-encoded magnet %q failed Parse: %v", m.String(), err)
		}
		if m.InfoHash != m2.InfoHash {
			t.Fatalf("info hash changed: %s vs %s", m.InfoHash, m2.InfoHash)
		}
	})
}
