package memorycache

import "testing"

// TestSketchNibbleIsolation pins the packed 4-bit cell arithmetic:
// incrementing an even cell must ignore the odd nibble sharing its
// byte, and incrementing an odd cell must ignore the even nibble.
func TestSketchNibbleIsolation(t *testing.T) {
	const key = "k"
	idx := hash64(key) & (1<<4 - 1)
	if idx&1 != 0 {
		t.Fatal("test key must map to an even cell in row 0")
	}
	for _, even := range []byte{0, 1, 7, 14, 15} {
		for _, odd := range []byte{0, 1, 7, 14, 15} {
			for _, inc := range []uint8{1, 3, 15} {
				s := newCountMinSketch(4, 0)
				b := &s.rows[0][idx>>1]
				*b = even | (odd << 4)

				s.add(key, inc)

				gotEven := *b & 0x0F
				gotOdd := (*b >> 4) & 0x0F
				wantEven := even + inc
				if wantEven > 0x0F {
					wantEven = 0x0F
				}
				if gotEven != wantEven || gotOdd != odd {
					t.Fatalf("even=%d odd=%d inc=%d: got even=%d odd=%d, want even=%d odd=%d",
						even, odd, inc, gotEven, gotOdd, wantEven, odd)
				}
			}
		}
	}
}

// TestSketchOddCellIncrement checks the odd-nibble path likewise does
// not disturb the even neighbor.
func TestSketchOddCellIncrement(t *testing.T) {
	// Pick a key whose first-row cell is odd, or drive add until we
	// find one; the sketch has 16 cells so a few keys suffice.
	for i := 0; i < 64; i++ {
		key := string(rune('a' + i))
		idx := hash64(key) & 0x0F
		if idx&1 == 0 {
			continue
		}
		s := newCountMinSketch(4, 0)
		b := &s.rows[0][idx>>1]
		*b = 6 | (2 << 4) // even=6, odd=2 -> increment odd
		s.add(key, 4)
		gotEven := *b & 0x0F
		gotOdd := (*b >> 4) & 0x0F
		if gotEven != 6 || gotOdd != 6 {
			t.Fatalf("odd cell inc: got even=%d odd=%d, want even=6 odd=6", gotEven, gotOdd)
		}
		return
	}
	t.Fatal("no odd-cell key found")
}
