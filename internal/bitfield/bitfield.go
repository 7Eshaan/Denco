// Package bitfield is a fixed-size set of piece indexes, stored the way the
// BitTorrent wire protocol sends it: one bit per piece, high bit first, so
// piece 0 is the 0x80 bit of byte 0.
//
// It is used for our own completed pieces, each peer's advertised pieces,
// and resume data. A Bitfield is not safe for concurrent use; its owner
// (the torrent session) serialises access.
package bitfield

import (
	"encoding/binary"
	"errors"
	"math/bits"
)

// Bitfield holds n bits.
type Bitfield struct {
	bits  []byte
	n     int
	count int
}

// ErrInvalid means a received bitfield has the wrong length or has spare bits set.
var ErrInvalid = errors.New("bitfield: invalid")

// New returns an empty bitfield of n bits.
func New(n int) *Bitfield {
	return &Bitfield{bits: make([]byte, (n+7)/8), n: n}
}

// FromBytes validates and copies a wire-format bitfield of n bits. Per BEP 3
// the length must be exactly ceil(n/8) bytes and the spare trailing bits zero.
func FromBytes(b []byte, n int) (*Bitfield, error) {
	if len(b) != (n+7)/8 {
		return nil, ErrInvalid
	}
	if rem := n % 8; rem != 0 && b[len(b)-1]&(0xff>>rem) != 0 {
		return nil, ErrInvalid
	}
	cp := append([]byte(nil), b...)
	return &Bitfield{bits: cp, n: n, count: popcount(cp)}, nil
}

// Len returns the number of bits.
func (b *Bitfield) Len() int { return b.n }

// Has reports whether bit i is set. Out-of-range indexes report false.
func (b *Bitfield) Has(i int) bool {
	if uint(i) >= uint(b.n) {
		return false
	}
	return b.bits[uint(i)>>3]&(0x80>>(uint(i)&7)) != 0
}

// Set sets bit i. Out-of-range indexes are ignored.
func (b *Bitfield) Set(i int) {
	if uint(i) < uint(b.n) {
		idx := uint(i) >> 3
		mask := byte(0x80 >> (uint(i) & 7))
		if b.bits[idx]&mask == 0 {
			b.bits[idx] |= mask
			b.count++
		}
	}
}

// Clear clears bit i. Out-of-range indexes are ignored.
func (b *Bitfield) Clear(i int) {
	if uint(i) < uint(b.n) {
		idx := uint(i) >> 3
		mask := byte(0x80 >> (uint(i) & 7))
		if b.bits[idx]&mask != 0 {
			b.bits[idx] &^= mask
			b.count--
		}
	}
}

// SetAll sets every bit (used for seeders / "have all").
func (b *Bitfield) SetAll() {
	for i := range b.bits {
		b.bits[i] = 0xff
	}
	if rem := b.n % 8; rem != 0 {
		b.bits[len(b.bits)-1] = 0xff << (8 - rem)
	}
	b.count = b.n
}

// Count returns the number of set bits.
func (b *Bitfield) Count() int { return b.count }

// Full reports whether every bit is set.
func (b *Bitfield) Full() bool { return b.count == b.n }

// Covers reports whether every bit set in other is also set in b (b ⊇
// other). Both must have the same length; a nil other counts as "all bits".
func (b *Bitfield) Covers(other *Bitfield) bool {
	if other == nil {
		return b.count == b.n
	}
	if other.n != b.n {
		return false
	}
	if b.count < other.count {
		return false
	}
	if b.count == b.n || other.count == 0 {
		return true
	}
	bb, ob := b.bits, other.bits
	i := 0
	for ; i+8 <= len(ob); i += 8 {
		bw := binary.NativeEndian.Uint64(bb[i:])
		ow := binary.NativeEndian.Uint64(ob[i:])
		if ow&^bw != 0 {
			return false
		}
	}
	for ; i < len(ob); i++ {
		if ob[i]&^bb[i] != 0 {
			return false
		}
	}
	return true
}

// CountRange returns the number of set bits in the inclusive range [first, last].
func (b *Bitfield) CountRange(first, last int) int {
	if first < 0 {
		first = 0
	}
	if last >= b.n {
		last = b.n - 1
	}
	if first > last || b.count == 0 {
		return 0
	}
	if b.count == b.n {
		return last - first + 1
	}
	firstByte := first >> 3
	lastByte := last >> 3
	firstMask := byte(0xff >> (uint(first) & 7))
	lastMask := byte(0xff << (7 - (uint(last) & 7)))
	if firstByte == lastByte {
		return bits.OnesCount8(b.bits[firstByte] & firstMask & lastMask)
	}
	c := bits.OnesCount8(b.bits[firstByte] & firstMask)
	if firstByte+1 < lastByte {
		c += popcount(b.bits[firstByte+1 : lastByte])
	}
	c += bits.OnesCount8(b.bits[lastByte] & lastMask)
	return c
}

// ForEachSet invokes fn for each set bit index in ascending order, stopping
// early if fn returns false.
func (b *Bitfield) ForEachSet(fn func(int) bool) {
	if b.count == 0 {
		return
	}
	bb := b.bits
	i := 0
	for ; i+8 <= len(bb); i += 8 {
		w := binary.BigEndian.Uint64(bb[i:])
		base := i * 8
		for w != 0 {
			lz := bits.LeadingZeros64(w)
			if !fn(base + lz) {
				return
			}
			w ^= uint64(1) << (63 - uint(lz))
		}
	}
	for ; i < len(bb); i++ {
		x := bb[i]
		base := i * 8
		for x != 0 {
			lz := bits.LeadingZeros8(x)
			if !fn(base + lz) {
				return
			}
			x ^= byte(0x80) >> uint(lz)
		}
	}
}

// ForEachAvailable invokes fn for each bit index i in ascending order that
// is set in b, set in want (if non-nil), and clear in exclude (if non-nil).
// Stops early if fn returns false. All non-nil bitfields must have length b.n.
func (b *Bitfield) ForEachAvailable(want, exclude *Bitfield, fn func(int) bool) {
	if b.count == 0 {
		return
	}
	if want != nil && want.count == 0 {
		return
	}
	if exclude != nil && exclude.count == b.n {
		return
	}
	bb := b.bits
	var wb, eb []byte
	if want != nil {
		wb = want.bits
	}
	if exclude != nil {
		eb = exclude.bits
	}
	i := 0
	for ; i+8 <= len(bb); i += 8 {
		w := binary.BigEndian.Uint64(bb[i:])
		if wb != nil {
			w &= binary.BigEndian.Uint64(wb[i:])
		}
		if eb != nil {
			w &^= binary.BigEndian.Uint64(eb[i:])
		}
		if w == 0 {
			continue
		}
		base := i * 8
		for w != 0 {
			lz := bits.LeadingZeros64(w)
			if !fn(base + lz) {
				return
			}
			w ^= uint64(1) << (63 - uint(lz))
		}
	}
	for ; i < len(bb); i++ {
		x := bb[i]
		if wb != nil {
			x &= wb[i]
		}
		if eb != nil {
			x &^= eb[i]
		}
		if x == 0 {
			continue
		}
		base := i * 8
		for x != 0 {
			lz := bits.LeadingZeros8(x)
			if !fn(base + lz) {
				return
			}
			x ^= byte(0x80) >> uint(lz)
		}
	}
}

// Bytes returns a copy in wire format.
func (b *Bitfield) Bytes() []byte { return append([]byte(nil), b.bits...) }

// Clone returns an independent copy.
func (b *Bitfield) Clone() *Bitfield {
	return &Bitfield{bits: b.Bytes(), n: b.n, count: b.count}
}

func popcount(b []byte) int {
	c := 0
	i := 0
	for ; i+8 <= len(b); i += 8 {
		c += bits.OnesCount64(binary.NativeEndian.Uint64(b[i:]))
	}
	for ; i < len(b); i++ {
		c += bits.OnesCount8(b[i])
	}
	return c
}
