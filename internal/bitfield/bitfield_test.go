package bitfield

import (
	"bytes"
	"errors"
	"testing"
)

func TestSetHasClear(t *testing.T) {
	b := New(10)
	if b.Len() != 10 || b.Count() != 0 || len(b.Bytes()) != 2 {
		t.Fatal("new bitfield wrong")
	}
	b.Set(0)
	b.Set(9)
	b.Set(-1) // ignored
	b.Set(10) // ignored
	if !b.Has(0) || !b.Has(9) || b.Has(1) || b.Has(10) || b.Has(-1) {
		t.Fatal("Has wrong")
	}
	// Piece 0 is the high bit of byte 0; piece 9 is 0x40 of byte 1.
	if !bytes.Equal(b.Bytes(), []byte{0x80, 0x40}) {
		t.Fatalf("bytes = %x", b.Bytes())
	}
	if b.Count() != 2 {
		t.Fatalf("Count = %d", b.Count())
	}
	b.Clear(0)
	b.Clear(99)
	if b.Has(0) || b.Count() != 1 {
		t.Fatal("Clear wrong")
	}
}

func TestSetAllAndFull(t *testing.T) {
	for _, n := range []int{1, 7, 8, 9, 16, 17} {
		b := New(n)
		b.SetAll()
		if !b.Full() || b.Count() != n {
			t.Errorf("n=%d: Full=%v Count=%d", n, b.Full(), b.Count())
		}
		// Spare bits must stay zero so the result is valid on the wire.
		if _, err := FromBytes(b.Bytes(), n); err != nil {
			t.Errorf("n=%d: SetAll produced invalid wire bytes %x", n, b.Bytes())
		}
	}
	if New(0).Full() != true {
		t.Error("empty bitfield is trivially full")
	}
}

func TestFromBytes(t *testing.T) {
	b, err := FromBytes([]byte{0xa0, 0x80}, 9)
	if err != nil {
		t.Fatal(err)
	}
	if !b.Has(0) || !b.Has(2) || !b.Has(8) || b.Count() != 3 {
		t.Fatalf("decoded wrong: %x", b.Bytes())
	}
	for name, tc := range map[string]struct {
		b []byte
		n int
	}{
		"too short":     {[]byte{0xff}, 9},
		"too long":      {[]byte{0xff, 0, 0}, 9},
		"spare bit set": {[]byte{0xff, 0xc0}, 9},
	} {
		if _, err := FromBytes(tc.b, tc.n); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestCloneIndependent(t *testing.T) {
	a := New(8)
	a.Set(1)
	c := a.Clone()
	c.Set(2)
	if a.Has(2) || !c.Has(1) {
		t.Fatal("clone not independent")
	}
	// Bytes is a copy too.
	raw := a.Bytes()
	raw[0] = 0xff
	if a.Count() != 1 {
		t.Fatal("Bytes aliased internal storage")
	}
}

func TestCovers(t *testing.T) {
	b := New(10)
	b.Set(1)
	b.Set(9)
	sub := New(10)
	sub.Set(9)
	if !b.Covers(sub) || !b.Covers(New(10)) {
		t.Error("b should cover its subset and the empty set")
	}
	sub.Set(2)
	if b.Covers(sub) {
		t.Error("b covers a set with a bit it lacks")
	}
	if b.Covers(nil) {
		t.Error("nil means every bit; b isn't full")
	}
	b.SetAll()
	if !b.Covers(nil) || b.Covers(New(11)) {
		t.Error("full b must cover nil; different lengths never cover")
	}
}

func TestCountRangeAndIterators(t *testing.T) {
	for _, n := range []int{0, 1, 7, 8, 9, 63, 64, 65, 130, 200} {
		b := New(n)
		want := New(n)
		excl := New(n)
		for i := 0; i < n; i++ {
			if i%3 == 0 || i%7 == 0 {
				b.Set(i)
			}
			if i%2 == 0 {
				want.Set(i)
			}
			if i%5 == 0 {
				excl.Set(i)
			}
		}
		// Verify CountRange on several slices including byte/word boundaries.
		for _, r := range [][2]int{{0, n - 1}, {0, 0}, {n - 1, n - 1}, {1, n - 2}, {7, 65}, {63, 129}, {5, 6}} {
			exp := 0
			for i := max(0, r[0]); i <= min(n-1, r[1]); i++ {
				if b.Has(i) {
					exp++
				}
			}
			if got := b.CountRange(r[0], r[1]); got != exp {
				t.Fatalf("n=%d CountRange(%d,%d)=%d, want %d", n, r[0], r[1], got, exp)
			}
		}
		// Verify ForEachSet matches Has.
		var gotSet []int
		b.ForEachSet(func(i int) bool {
			gotSet = append(gotSet, i)
			return true
		})
		if len(gotSet) != b.Count() {
			t.Fatalf("n=%d ForEachSet len=%d, count=%d", n, len(gotSet), b.Count())
		}
		for _, idx := range gotSet {
			if !b.Has(idx) {
				t.Fatalf("n=%d ForEachSet yielded unset bit %d", n, idx)
			}
		}
		// Verify ForEachAvailable matches (b & want &^ excl).
		var gotAvail, wantAvail []int
		for i := 0; i < n; i++ {
			if b.Has(i) && want.Has(i) && !excl.Has(i) {
				wantAvail = append(wantAvail, i)
			}
		}
		b.ForEachAvailable(want, excl, func(i int) bool {
			gotAvail = append(gotAvail, i)
			return true
		})
		if len(gotAvail) != len(wantAvail) {
			t.Fatalf("n=%d ForEachAvailable len=%d, want %d", n, len(gotAvail), len(wantAvail))
		}
		for i := range wantAvail {
			if gotAvail[i] != wantAvail[i] {
				t.Fatalf("n=%d ForEachAvailable[%d]=%d, want %d", n, i, gotAvail[i], wantAvail[i])
			}
		}
		// Verify Covers across word boundaries.
		sup := b.Clone()
		if !sup.Covers(b) {
			t.Fatalf("n=%d sup should cover b", n)
		}
		if n > 70 {
			sup.Clear(69)
			b.Set(69)
			if sup.Covers(b) {
				t.Fatalf("n=%d sup missing bit 69 should not cover b", n)
			}
		}
	}
}
