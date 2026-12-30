package h264

// The ways a macroblock is predicted from those beside it, by their numbers for the luma (Table 8-4).
const (
	fromAbove = 0
	fromLeft  = 1
	fromMean  = 2
)

// lumaMode finds the way that differs least, and leaves none written.
func (s *slice) lumaMode(p place) (mode, cost int) {
	mode, cost = fromMean, 1<<30
	stride, _ := s.e.strides()
	source, made := s.e.source.y[p.luma:], s.e.made.y
	above, left := p.y > s.from, p.x > 0
	try := func(m int, predicted func(x, y int) int) {
		sum := 0
		for y := range block {
			for x := range block {
				d := int(source[y*stride+x]) - predicted(x, y)
				if d < 0 {
					d = -d
				}
				sum += d
			}
			if sum >= cost {
				return
			}
		}
		mode, cost = m, sum
	}
	mean := s.mean(p)
	try(fromMean, func(int, int) int { return mean })
	if above {
		row := made[p.luma-stride:][:block]
		try(fromAbove, func(x, _ int) int { return int(row[x]) })
	}
	if left {
		try(fromLeft, func(_, y int) int { return int(made[p.luma+y*stride-1]) })
	}
	return mode, cost
}

// mean is what fromMean predicts of the luma.
func (s *slice) mean(p place) int {
	stride, _ := s.e.strides()
	return meanOf(s.e.made.y, p.luma, stride, block, p.y > s.from, p.x > 0)
}

// meanOf is the mean of the samples above and left of a square, of those that are there.
func meanOf(made []byte, at, stride, side int, above, left bool) int {
	sum, n := 0, 0
	if above {
		for x := range side {
			sum += int(made[at-stride+x])
		}
		n += side
	}
	if left {
		for y := range side {
			sum += int(made[at+y*stride-1])
		}
		n += side
	}
	if n == 0 {
		return 128
	}
	return (sum + n/2) / n
}

// predict writes the prediction of a square to made.
func predict(made []byte, at, stride, side, mode, mean int) {
	for y := range side {
		row := made[at+y*stride:][:side]
		switch mode {
		case fromAbove:
			copy(row, made[at-stride:])
		case fromLeft:
			fill(row, made[at+y*stride-1])
		default:
			fill(row, byte(mean))
		}
	}
}

func fill(row []byte, with byte) {
	for i := range row {
		row[i] = with
	}
}

// intra writes a macroblock that is predicted from this picture alone.
func (s *slice) intra(p place) {
	e := s.e
	stride, half := e.strides()
	mode, _ := s.lumaMode(p)
	predict(e.made.y, p.luma, stride, block, mode, s.mean(p))
	coded := s.luma(p, 1)

	above, left := p.y > s.from, p.x > 0
	chroma := s.chromaMode(p, above, left)
	for _, plane := range [2][]byte{e.made.u, e.made.v} {
		if chroma != fromMean {
			predict(plane, p.chroma, half, block/2, chroma, 0)
			continue
		}
		for b := range 4 {
			// Each of the four has its own mean, of the one side alone where it is away from the other.
			x, y := b%2, b/2
			at := p.chroma + y*4*half + x*4
			useAbove, useLeft := above, left
			if x != y {
				useAbove, useLeft = above && (x == 1 || !left), left && (y == 1 || !above)
			}
			mean := chromaMean(plane, p.chroma, half, x, y, useAbove, useLeft)
			predict(plane, at, half, 4, fromMean, mean)
		}
	}
	chromaCoded := s.chroma(p)

	w := &s.w
	began := *w
	kind := uint32(1 + mode + 4*chromaCoded)
	if coded != 0 {
		kind += 12
	}
	if !s.whole {
		w.ue(s.skipped)
		kind += 5
	}
	w.ue(kind)
	w.ue(uint32([3]int{fromAbove: 2, fromLeft: 1, fromMean: 0}[chroma])) // intra_chroma_pred_mode
	w.se(0)                                                              // mb_qp_delta
	s.blocks(p, coded|chromaCoded<<4, 1)
	s.over(p, began)
}

// chromaMean is the mean for one of the four squares of a chroma plane, from the edges of the
// macroblock.
func chromaMean(plane []byte, corner, stride, x, y int, above, left bool) int {
	sum, n := 0, 0
	if above {
		for i := range 4 {
			sum += int(plane[corner-stride+x*4+i])
		}
		n += 4
	}
	if left {
		for i := range 4 {
			sum += int(plane[corner+(y*4+i)*stride-1])
		}
		n += 4
	}
	if n == 0 {
		return 128
	}
	return (sum + n/2) / n
}

// chromaMode finds the way that differs least for both planes.
func (s *slice) chromaMode(p place, above, left bool) int {
	_, half := s.e.strides()
	cost := func(predicted func(plane []byte, x, y int) int) int {
		sum := 0
		for _, of := range [2][2][]byte{{s.e.source.u, s.e.made.u}, {s.e.source.v, s.e.made.v}} {
			for y := range block / 2 {
				for x := range block / 2 {
					d := int(of[0][p.chroma+y*half+x]) - predicted(of[1], x, y)
					sum += max(d, -d)
				}
			}
		}
		return sum
	}
	means := [2]int{
		meanOf(s.e.made.u, p.chroma, half, block/2, above, left), meanOf(s.e.made.v, p.chroma, half, block/2, above, left),
	}
	mode, least := fromMean, cost(func(plane []byte, _, _ int) int {
		if &plane[0] == &s.e.made.u[0] {
			return means[0]
		}
		return means[1]
	})
	if above {
		if c := cost(func(plane []byte, x, _ int) int { return int(plane[p.chroma-half+x]) }); c < least {
			mode, least = fromAbove, c
		}
	}
	if left {
		if c := cost(func(plane []byte, _, y int) int { return int(plane[p.chroma+y*half-1]) }); c < least {
			mode = fromLeft
		}
	}
	return mode
}
