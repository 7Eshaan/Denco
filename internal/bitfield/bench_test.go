package bitfield

import "testing"

func BenchmarkCount50k(b *testing.B) {
	bf := New(50_000)
	for i := 0; i < 50_000; i += 2 {
		bf.Set(i)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = bf.Count()
	}
}

func BenchmarkFull50k(b *testing.B) {
	bf := New(50_000)
	bf.SetAll()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = bf.Full()
	}
}

func BenchmarkCovers50k(b *testing.B) {
	have := New(50_000)
	want := New(50_000)
	have.SetAll()
	for i := 0; i < 50_000; i += 3 {
		want.Set(i)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = have.Covers(want)
	}
}
