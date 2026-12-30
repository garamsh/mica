package h264

// square is 4 by 4 samples or coefficients, in rows.
type square [16]int32

// forward is the transform of what differs (the inverse is 8.5.12.2).
func (c *square) forward() {
	for i := 0; i < 16; i += 4 {
		a, b, x, y := c[i]+c[i+3], c[i+1]+c[i+2], c[i+1]-c[i+2], c[i]-c[i+3]
		c[i], c[i+1], c[i+2], c[i+3] = a+b, 2*y+x, a-b, y-2*x
	}
	for i := range 4 {
		a, b, x, y := c[i]+c[i+12], c[i+4]+c[i+8], c[i+4]-c[i+8], c[i]-c[i+12]
		c[i], c[i+4], c[i+8], c[i+12] = a+b, 2*y+x, a-b, y-2*x
	}
}

func (c *square) inverse() {
	for i := 0; i < 16; i += 4 {
		a, b, x, y := c[i]+c[i+2], c[i]-c[i+2], c[i+1]>>1-c[i+3], c[i+1]+c[i+3]>>1
		c[i], c[i+1], c[i+2], c[i+3] = a+y, b+x, b-x, a-y
	}
	for i := range 4 {
		a, b, x, y := c[i]+c[i+8], c[i]-c[i+8], c[i+4]>>1-c[i+12], c[i+4]+c[i+12]>>1
		c[i], c[i+4], c[i+8], c[i+12] = (a+y+32)>>6, (b+x+32)>>6, (b-x+32)>>6, (a-y+32)>>6
	}
}

// hadamard is the transform of the 16 DC coefficients of an intra macroblock, both ways.
func (c *square) hadamard() {
	for i := 0; i < 16; i += 4 {
		a, b, x, y := c[i]+c[i+3], c[i+1]+c[i+2], c[i+1]-c[i+2], c[i]-c[i+3]
		c[i], c[i+1], c[i+2], c[i+3] = a+b, y+x, a-b, y-x
	}
	for i := range 4 {
		a, b, x, y := c[i]+c[i+12], c[i+4]+c[i+8], c[i+4]-c[i+8], c[i]-c[i+12]
		c[i], c[i+4], c[i+8], c[i+12] = a+b, y+x, a-b, y-x
	}
}

// quantize divides a coefficient, and rounds it down more than up, since a zero costs nothing.
func quantize(c, factor, round int32, shift int) int32 {
	if c < 0 {
		return -((-c*factor + round) >> shift)
	}
	return (c*factor + round) >> shift
}

// difference reads what a square of the source differs from what is predicted of it.
func (c *square) difference(source, made []byte, stride int) {
	for y := range 4 {
		p, q := source[y*stride:][:4], made[y*stride:][:4]
		for x := range 4 {
			c[y*4+x] = int32(p[x]) - int32(q[x])
		}
	}
}

func (c *square) add(made []byte, stride int) {
	for y := range 4 {
		q := made[y*stride:][:4]
		for x := range 4 {
			q[x] = byte(min(max(int32(q[x])+c[y*4+x], 0), 255))
		}
	}
}

// code quantizes a square but for those before first, writes its levels in their order, and makes of it
// what a decoder does. It answers whether any is left.
func (c *square) code(levels *[16]int32, q, first int, intra bool) bool {
	factors, by, shift := &quantizers[q%6], &scales[q%6], 15+q/6
	round := int32(1<<shift) / 6
	if intra {
		round *= 2
	}
	any := int32(0)
	for i := first; i < 16; i++ {
		at := zigzag[i]
		l := quantize(c[at], factors[kind[at]], round, shift)
		levels[i] = l
		any |= l
		c[at] = l * by[kind[at]] << (q / 6)
	}
	return any != 0
}

// luma codes what the luma of a macroblock differs from its prediction, which made has, and makes made
// what a decoder has. first is 1 for an intra one, whose DC coefficients go apart. It answers which
// quarters have any coefficient: for an intra one all or none.
func (s *slice) luma(p place, first int) (pattern int) {
	stride, _ := s.e.strides()
	source, made := s.e.source.y[p.luma:], s.e.made.y[p.luma:]
	var squares [16]square
	var dc square
	var coded [16]bool
	for i, at := range blockAt {
		c, from := &squares[i], at[1]*4*stride+at[0]*4
		c.difference(source[from:], made[from:], stride)
		c.forward()
		if first == 1 {
			dc[at[1]*4+at[0]] = c[0]
		}
		if coded[i] = c.code(&s.levels.y[i], s.q, first, first == 1); coded[i] {
			pattern |= 1 << (i / 4)
		}
	}
	if first == 1 {
		s.lumaDC(&dc)
		if pattern != 0 {
			pattern = 15
		}
	}
	for i, at := range blockAt {
		c := &squares[i]
		if first == 1 {
			c[0] = dc[at[1]*4+at[0]]
		}
		if coded[i] || first == 1 && c[0] != 0 {
			c.inverse()
			c.add(made[at[1]*4*stride+at[0]*4:], stride)
		}
	}
	return pattern
}

// lumaDC codes the DC coefficients of an intra macroblock, and makes of them what a decoder does
// (8.5.10).
func (s *slice) lumaDC(dc *square) {
	dc.hadamard()
	shift := 16 + s.q/6
	round := int32(1<<shift) / 3
	for i, at := range zigzag {
		l := quantize((dc[at]+1)>>1, quantizers[s.q%6][0], round, shift)
		s.levels.dc[i], dc[at] = l, l
	}
	dc.hadamard()
	by := scales[s.q%6][0]
	for i := range dc {
		// The quantizer is never below 12.
		dc[i] = dc[i] * by << (s.q/6 - 2)
	}
}

// chroma does as luma for both chroma planes. It answers 0 when no coefficient is left, 1 when only DC
// ones are, and 2.
func (s *slice) chroma(p place) (pattern int) {
	_, half := s.e.strides()
	for n, of := range [2][2][]byte{{s.e.source.u, s.e.made.u}, {s.e.source.v, s.e.made.v}} {
		source, made := of[0][p.chroma:], of[1][p.chroma:]
		var squares [4]square
		for b := range 4 {
			c, at := &squares[b], b/2*4*half+b%2*4
			c.difference(source[at:], made[at:], half)
			c.forward()
			if c.code(&s.levels.chroma[n][b], s.chromaQ, 1, p.info.intra) {
				pattern = 2
			}
		}
		// The DC coefficients go apart (8.5.11).
		a, b, c, d := squares[0][0], squares[1][0], squares[2][0], squares[3][0]
		shift := 16 + s.chromaQ/6
		round := int32(1<<shift) / 6
		if p.info.intra {
			round *= 2
		}
		var l [4]int32
		for i, v := range [4]int32{a + b + c + d, a - b + c - d, a + b - c - d, a - b - c + d} {
			l[i] = quantize(v, quantizers[s.chromaQ%6][0], round, shift)
			if l[i] != 0 {
				pattern = max(pattern, 1)
			}
		}
		s.levels.chromaDC[n] = l
		by := scales[s.chromaQ%6][0]
		for i, v := range [4]int32{l[0] + l[1] + l[2] + l[3], l[0] - l[1] + l[2] - l[3], l[0] + l[1] - l[2] - l[3], l[0] - l[1] - l[2] + l[3]} {
			squares[i][0] = v * by << (s.chromaQ / 6) >> 1
		}
		for b := range 4 {
			squares[b].inverse()
			squares[b].add(made[b/2*4*half+b%2*4:], half)
		}
	}
	return pattern
}

// blocks writes the levels of a macroblock, those of its parts that pattern names, and notes how many
// there are.
func (s *slice) blocks(p place, pattern, first int) {
	left, above := s.neighbour(p.x-1, p.y), s.neighbour(p.x, p.y-1)
	near := func(of func(*info) []uint8, side, x, y int) int {
		a, b := -1, -1
		if x > 0 {
			a = int(of(p.info)[y*side+x-1])
		} else if left != nil {
			a = int(of(left)[y*side+side-1])
		}
		if y > 0 {
			b = int(of(p.info)[(y-1)*side+x])
		} else if above != nil {
			b = int(of(above)[(side-1)*side+x])
		}
		switch {
		case a >= 0 && b >= 0:
			return (a + b + 1) >> 1
		case a >= 0:
			return a
		default:
			return max(b, 0)
		}
	}
	luma := func(i *info) []uint8 { return i.y[:] }
	if first == 1 {
		s.w.block(s.levels.dc[:], near(luma, 4, 0, 0))
	}
	for i, at := range blockAt {
		if pattern>>(i/4)&1 != 0 {
			p.info.y[at[1]*4+at[0]] = s.w.block(s.levels.y[i][first:], near(luma, 4, at[0], at[1]))
		}
	}
	if pattern>>4 == 0 {
		return
	}
	for n := range 2 {
		s.w.block(s.levels.chromaDC[n][:], ofChromaDC)
	}
	if pattern>>4 == 1 {
		return
	}
	for n, of := range [2]func(*info) []uint8{func(i *info) []uint8 { return i.u[:] }, func(i *info) []uint8 { return i.v[:] }} {
		for b := range 4 {
			of(p.info)[b] = s.w.block(s.levels.chroma[n][b][1:], near(of, 2, b%2, b/2))
		}
	}
}

// ofChromaDC says of a block that it is the DC coefficients of a chroma plane.
const ofChromaDC = -1

// block writes the levels of a block, and answers how many are not zero (9.2). near is how many the
// blocks beside it have.
func (w *writer) block(levels []int32, near int) uint8 {
	// The levels that are not zero from the last to the first, and the zeros before each.
	var found [16]int32
	var before [16]uint8
	n, zeros, run := 0, 0, 0
	for i := len(levels) - 1; i >= 0; i-- {
		if levels[i] != 0 {
			found[n] = levels[i]
			n++
		} else if n > 0 {
			before[n-1]++
			zeros++
		}
	}
	ones := 0
	for ones < min(n, 3) && (found[ones] == 1 || found[ones] == -1) {
		ones++
	}
	switch {
	case near == ofChromaDC:
		w.code(chromaTokens[n][ones])
	case near < 2:
		w.code(coeffTokens[0][n][ones])
	case near < 4:
		w.code(coeffTokens[1][n][ones])
	case near < 8:
		w.code(coeffTokens[2][n][ones])
	case n == 0:
		w.u(3, 6)
	default:
		w.u(uint32((n-1)<<2|ones), 6)
	}
	if n == 0 {
		return 0
	}
	for _, l := range found[:ones] {
		w.u(uint32(l>>31&1), 1)
	}
	length := uint(0)
	if n > 10 && ones < 3 {
		length = 1
	}
	for i, l := range found[ones:n] {
		c := uint32(2*l - 2)
		if l < 0 {
			c, l = uint32(-2*l-1), -l
		}
		if i == 0 && ones < 3 {
			c -= 2 // It is no trailing one.
		}
		w.level(c, length)
		if length == 0 {
			length = 1
		}
		if l > 3<<(length-1) && length < 6 {
			length++
		}
	}
	if n < len(levels) {
		if near == ofChromaDC {
			w.code(chromaZeros[n-1][zeros])
		} else {
			w.code(totalZeros[n-1][zeros])
		}
	}
	for i := range n - 1 {
		if zeros == run {
			break
		}
		w.code(runs[min(zeros-run, 7)-1][before[i]])
		run += int(before[i])
	}
	return uint8(n)
}

// level writes one, with a suffix of so many bits.
func (w *writer) level(c uint32, length uint) {
	switch {
	case length == 0 && c < 14:
		w.u(1, uint(c)+1)
	case length == 0 && c < 30:
		w.u(1, 15)
		w.u(c-14, 4)
	case length == 0:
		w.u(1, 16)
		w.u(c-30, 12)
	case c < 15<<length:
		w.u(1, uint(c>>length)+1)
		w.u(c&(1<<length-1), length)
	default:
		w.u(1, 16)
		w.u(c-15<<length, 12)
	}
}
