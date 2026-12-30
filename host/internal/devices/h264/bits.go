package h264

import (
	"bytes"
	"math/bits"
)

// writer writes a bit stream, the highest bit first.
type writer struct {
	out []byte
	// held are the last bits, which fill no byte yet, and n how many they are.
	held uint64
	n    uint
}

// u writes the last n bits of v, 32 at most.
func (w *writer) u(v uint32, n uint) {
	w.held, w.n = w.held<<n|uint64(v), w.n+n
	for w.n >= 8 {
		w.n -= 8
		w.out = append(w.out, byte(w.held>>w.n))
	}
}

func (w *writer) code(c code) { w.u(uint32(c.v), uint(c.n)) }

// ue writes an Exp-Golomb code.
func (w *writer) ue(v uint32) {
	n := uint(bits.Len32(v + 1))
	w.u(0, n-1)
	w.u(v+1, n)
}

// se writes a signed one.
func (w *writer) se(v int) {
	if v > 0 {
		w.ue(uint32(2*v - 1))
	} else {
		w.ue(uint32(-2 * v))
	}
}

// align fills a byte with zeros.
func (w *writer) align() {
	if w.n > 0 {
		w.u(0, 8-w.n)
	}
}

// trail ends the body of a NAL unit.
func (w *writer) trail() {
	w.u(1, 1)
	w.align()
}

func (w *writer) length() int { return len(w.out)*8 + int(w.n) }

// appendNAL appends a NAL unit in Annex B form, with the bytes that keep a start code out of its body.
func appendNAL(out []byte, head byte, body []byte) []byte {
	out = append(out, 0, 0, 0, 1, head)
	for {
		i := bytes.Index(body, []byte{0, 0})
		if i < 0 || i+2 == len(body) {
			return append(out, body...)
		}
		out, body = append(out, body[:i+2]...), body[i+2:]
		if body[0] <= 3 {
			out = append(out, 3)
		}
	}
}
