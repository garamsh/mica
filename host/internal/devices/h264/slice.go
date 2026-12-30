package h264

// slice is some rows of macroblocks of a picture, written by themselves.
type slice struct {
	e        *Encoder
	from, to int
	// out is the body of its NAL unit.
	out []byte

	w     writer
	whole bool
	// q and chromaQ are the quantizers.
	q, chromaQ int
	scrolled   motion
	// skipped counts the macroblocks since the last that was written.
	skipped uint32
	// levels are those of the macroblock being written.
	levels levels16
}

// info is what the macroblocks after one need of it.
type info struct {
	// intra says that it was not predicted from the picture before.
	intra bool
	at    motion
	// y, u and v are how many coefficients each block has.
	y    [16]uint8
	u, v [4]uint8
}

// levels16 are the coefficients of a macroblock in the order they are written. dc are those of an intra
// one apart, and of each chroma plane.
type levels16 struct {
	dc       [16]int32
	y        [16][16]int32
	chromaDC [2][4]int32
	chroma   [2][4][16]int32
}

func (s *slice) write(whole bool, scrolled motion, q int) {
	s.w = writer{out: s.w.out[:0]}
	s.whole, s.scrolled, s.q, s.chromaQ, s.skipped = whole, scrolled, q, chromaQuantizer(q), 0
	w := &s.w
	w.ue(uint32(s.from * s.e.across)) // first_mb_in_slice
	if whole {
		w.ue(7) // slice_type: I, as every slice of the picture
	} else {
		w.ue(5) // P
	}
	w.ue(0)
	w.u(s.e.number, 4) // frame_num
	if whole {
		w.ue(s.e.identity) // idr_pic_id, another than that of the whole picture before
		w.u(0, 2)          // no_output_of_prior_pics_flag, long_term_reference_flag
	} else {
		w.u(0, 3) // num_ref_idx_active_override, ref_pic_list_modification, adaptive_ref_pic_marking_mode
	}
	w.se(q - quantizer)
	w.ue(1) // disable_deblocking_filter_idc
	for y := s.from; y < s.to; y++ {
		for x := range s.e.across {
			s.macroblock(x, y)
		}
	}
	if s.skipped > 0 {
		w.ue(s.skipped)
	}
	w.trail()
	s.out = w.out
}

// place is where a macroblock is.
type place struct {
	x, y int
	// i is its number, and luma and chroma the places of its first samples.
	i, luma, chroma int
	info            *info
}

func (e *Encoder) strides() (luma, chroma int) { return e.across * block, e.across * block / 2 }

func (s *slice) macroblock(x, y int) {
	e := s.e
	stride, half := e.strides()
	p := place{x: x, y: y, i: y*e.across + x, luma: y*block*stride + x*block, chroma: y*block/2*half + x*block/2}
	p.info = &e.infos[p.i]
	*p.info = info{}
	if s.whole {
		p.info.intra = true
		s.intra(p)
		return
	}
	skip, predicted := s.predicted(p)
	if !e.changed[p.i] {
		s.inter(p, motion{}, skip, predicted, false)
		return
	}
	found, cost := s.search(p, skip, predicted)
	// An intra one takes more to write.
	if cost > 4*block*block {
		if _, intra := s.lumaMode(p); intra+2*block*block < cost {
			p.info.intra = true
			s.intra(p)
			return
		}
	}
	s.inter(p, found, skip, predicted, true)
}

// neighbour answers the info of a macroblock of this slice that was written, or nil.
func (s *slice) neighbour(x, y int) *info {
	if x < 0 || x >= s.e.across || y < s.from {
		return nil
	}
	return &s.e.infos[y*s.e.across+x]
}

// predicted answers what a decoder takes a macroblock's motion to be: of one that is skipped, and what
// is added to one that is not (8.4.1.1 and 8.4.1.3).
func (s *slice) predicted(p place) (skip, plain motion) {
	left, above, corner := s.neighbour(p.x-1, p.y), s.neighbour(p.x, p.y-1), s.neighbour(p.x+1, p.y-1)
	if corner == nil {
		corner = s.neighbour(p.x-1, p.y-1)
	}
	if above == nil && corner == nil {
		if left != nil {
			plain = left.at
		}
		return motion{}, plain
	}
	var one *info
	n := 0
	var of [3]motion
	for i, o := range [3]*info{left, above, corner} {
		if o != nil && !o.intra {
			one, of[i] = o, o.at
			n++
		}
	}
	if n == 1 {
		plain = one.at
	} else {
		plain = motion{median(of[0].x, of[1].x, of[2].x), median(of[0].y, of[1].y, of[2].y)}
	}
	still := func(o *info) bool { return o == nil || !o.intra && o.at == motion{} }
	if still(left) || still(above) {
		return motion{}, plain
	}
	return plain, plain
}

func median(a, b, c int) int { return max(min(a, b), min(max(a, b), c)) }

// within answers whether a macroblock that moved is in the picture before, whole.
func (s *slice) within(p place, m motion) bool {
	x, y := p.x*block+m.x, p.y*block+m.y
	return x >= 0 && y >= 0 && x+block <= s.e.across*block && y+block <= s.e.down*block && m.y <= farthest && m.y >= -farthest
}

// steps is how often a better place is looked for one sample further on.
const steps = 16

// search finds where in the picture before a macroblock is.
func (s *slice) search(p place, tries ...motion) (motion, int) {
	stride, _ := s.e.strides()
	source := s.e.source.y[p.luma:]
	cost := func(m motion, most int) int {
		return difference(source, s.e.last.y[p.luma+m.y*stride+m.x:], stride, most)
	}
	best := motion{}
	least := cost(best, 1<<30)
	try := func(m motion) bool {
		if m == best || !s.within(p, m) {
			return false
		}
		c := cost(m, least)
		if c >= least {
			return false
		}
		best, least = m, c
		return true
	}
	try(s.scrolled)
	for _, m := range tries {
		try(m)
	}
	for range steps {
		// What differs so little is only how coarse the picture before was written.
		if least <= 2*block*block {
			break
		}
		from := best
		better := false
		for _, m := range [4]motion{{from.x - 1, from.y}, {from.x + 1, from.y}, {from.x, from.y - 1}, {from.x, from.y + 1}} {
			better = try(m) || better
		}
		if !better {
			break
		}
	}
	return best, least
}

// inter writes a macroblock as one of the picture before that moved, and what differs from it when it
// is told to.
func (s *slice) inter(p place, m, skip, predicted motion, differs bool) {
	e := s.e
	stride, half := e.strides()
	p.info.at = m
	from := e.last.y[p.luma+m.y*stride+m.x:]
	made := e.made.y[p.luma:]
	for y := range block {
		copy(made[y*stride:y*stride+block], from[y*stride:])
	}
	moved(e.made.u[p.chroma:], e.last.u, p.chroma, half, m)
	moved(e.made.v[p.chroma:], e.last.v, p.chroma, half, m)
	pattern := 0
	if differs {
		pattern = s.luma(p, 0) | s.chroma(p)<<4
	}
	if pattern == 0 && m == skip {
		s.skipped++
		return
	}
	w := &s.w
	began := *w
	w.ue(s.skipped)
	w.ue(0) // mb_type: P_L0_16x16
	w.se(4 * (m.x - predicted.x))
	w.se(4 * (m.y - predicted.y))
	w.ue(uint32(interCodes[pattern]))
	if pattern != 0 {
		w.se(0) // mb_qp_delta
		s.blocks(p, pattern, 0)
	}
	s.over(p, began)
}

// moved copies the chroma of a macroblock from where it was, which may be between two samples
// (8.4.2.2.2).
func moved(to, last []byte, at, stride int, m motion) {
	from := last[at+(m.y>>1)*stride+m.x>>1:]
	right, below := m.x&1, (m.y&1)*stride
	for y := range block / 2 {
		for x := range block / 2 {
			i := y*stride + x
			if right == 0 && below == 0 {
				to[i] = from[i]
				continue
			}
			to[i] = byte((int(from[i]) + int(from[i+right]) + int(from[i+below]) + int(from[i+below+right]) + 2) >> 2)
		}
	}
}

// mostBits is the most bits a macroblock may have (A.3.1).
const mostBits = 3200

// over writes a macroblock as plain samples when it took more bits than it may, in place of what was
// written since began.
func (s *slice) over(p place, began writer) {
	w := &s.w
	if w.length()-began.length() <= mostBits {
		s.skipped = 0
		return
	}
	w.out, w.held, w.n = w.out[:len(began.out)], began.held, began.n
	if s.whole {
		w.ue(25) // mb_type: I_PCM
	} else {
		w.ue(s.skipped)
		w.ue(30)
	}
	s.skipped = 0
	w.align()
	e := s.e
	stride, half := e.strides()
	copied := func(to, from []byte, at, stride, side int) {
		for range side {
			copy(to[at:at+side], from[at:])
			w.out = append(w.out, from[at:at+side]...)
			at += stride
		}
	}
	copied(e.made.y, e.source.y, p.luma, stride, block)
	copied(e.made.u, e.source.u, p.chroma, half, block/2)
	copied(e.made.v, e.source.v, p.chroma, half, block/2)
	*p.info = info{intra: true, y: [16]uint8{16, 16, 16, 16, 16, 16, 16, 16, 16, 16, 16, 16, 16, 16, 16, 16}, u: [4]uint8{16, 16, 16, 16}, v: [4]uint8{16, 16, 16, 16}}
}
