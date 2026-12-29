package metainfo

import "testing"

func FuzzParse(f *testing.F) {
	f.Add([]byte("d8:announce15:http://t/a.php4:infod6:lengthi1024e4:name4:test12:piece lengthi16384e6:pieces20:01234567890123456789ee"))
	f.Add([]byte("d4:infod5:filesld6:lengthi512e4:pathl1:a1:beee4:name3:dir12:piece lengthi16384e6:pieces20:01234567890123456789ee"))
	f.Add([]byte("de"))

	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = Parse(data)
	})
}
