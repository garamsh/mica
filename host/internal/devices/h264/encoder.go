// Package h264 makes H.264 of a computer's screen: a stream of the constrained baseline profile that
// every decoder reads, with no picture held back. It is made for what a screen does. A part that did
// not change costs next to nothing, one that was scrolled is found where it was, and the rest is
// written as pictures are. Every sample is decided by integers, so a decoder has exactly what the
// next picture is predicted from.
package h264

import (
	"runtime"
	"slices"
	"sync"
)

const (
	// block is the side of a macroblock, in samples of the luma.
	block = 16
	// sliceRows is how many rows of macroblocks a slice has. The slices of a picture are written at
	// once, and nothing in one is predicted from another of the same picture.
	sliceRows = 8
	// quantizer is how coarse a picture is written, of 0 to 51. Letters are as readable at it as they
	// were. No macroblock has more bits at it than the 3200 a level allows (A.3.1): of 384 levels, which are
	// 22 in the mean when every sample is as wrong as it can be, each takes 7.
	quantizer    = 24
	maxQuantizer = 51
	// coarser is how much coarser a picture that was too large is written again.
	coarser = 6
)

// Encoder writes the pictures of one size, one after another. Its methods are called one at a time.
type Encoder struct {
	width, height int
	// across and down are the size in macroblocks.
	across, down int
	// maxBytes is the most bytes of a picture.
	maxBytes int

	// source is the picture to write, and before the luma of the one that was written last. made is
	// what a decoder has of the one being written, and last what it has of the one before.
	source, made, last picture
	before             []byte
	// changed says of each macroblock that its pixels were loaded since it was written.
	changed []bool
	infos   []info
	slices  []*slice

	number, identity uint32
	// began says that a picture was written, which the next may be predicted from.
	began bool
}

// picture is the samples of one, in rows with nothing between them, with half as many of the chroma in
// both directions.
type picture struct{ y, u, v []byte }

// New makes the encoder of a screen. A picture that takes more than maxBytes is written coarser, as far
// as that goes.
func New(width, height, maxBytes int) *Encoder {
	e := &Encoder{width: width, height: height, across: (width + block - 1) / block, down: (height + block - 1) / block, maxBytes: maxBytes}
	n := e.across * e.down
	planes := func() picture {
		p := make([]byte, n*block*block*3/2)
		y := n * block * block
		return picture{y: p[:y], u: p[y : y+y/4], v: p[y+y/4:]}
	}
	e.source, e.made, e.last = planes(), planes(), planes()
	e.before = make([]byte, len(e.source.y))
	e.changed, e.infos = make([]bool, n), make([]info, n)
	for row := 0; row < e.down; row += sliceRows {
		e.slices = append(e.slices, &slice{e: e, from: row, to: min(row+sliceRows, e.down)})
	}
	return e
}

// Load takes the pixels of a part of the screen, in FORMAT_XRGB8888 and in rows of the whole screen with
// nothing between them.
func (e *Encoder) Load(pixels []byte, x, y, width, height int) {
	left, top := x/block, y/block
	right, bottom := min((x+width+block-1)/block, e.across), min((y+height+block-1)/block, e.down)
	rows := make(chan int, bottom-top)
	for row := top; row < bottom; row++ {
		rows <- row
	}
	close(rows)
	var all sync.WaitGroup
	for range min(runtime.GOMAXPROCS(0), bottom-top) {
		all.Go(func() {
			for row := range rows {
				for column := left; column < right; column++ {
					e.load(pixels, column, row)
				}
			}
		})
	}
	all.Wait()
}

// load takes one macroblock. What is beyond the screen's edge is as the edge.
func (e *Encoder) load(pixels []byte, column, row int) {
	e.changed[row*e.across+column] = true
	stride := e.across * block
	for y := row * block; y < (row+1)*block; y += 2 {
		for x := column * block; x < (column+1)*block; x += 2 {
			var r, g, b int
			for _, at := range [4][2]int{{x, y}, {x + 1, y}, {x, y + 1}, {x + 1, y + 1}} {
				i := (min(at[1], e.height-1)*e.width + min(at[0], e.width-1)) * 4
				p := pixels[i : i+3 : i+3]
				pb, pg, pr := int(p[0]), int(p[1]), int(p[2])
				// BT.709, of 16 to 235.
				e.source.y[at[1]*stride+at[0]] = byte((47*pr+157*pg+16*pb+128)>>8 + 16)
				r, g, b = r+pr, g+pg, b+pb
			}
			i := y/2*(stride/2) + x/2
			e.source.u[i] = byte((-26*r-86*g+112*b+512)>>10 + 128)
			e.source.v[i] = byte((112*r-102*g-10*b+512)>>10 + 128)
		}
	}
}

// Encode appends the picture that was loaded to out, as one access unit in Annex B form. One that is
// whole can be read without those before it; the first always is.
func (e *Encoder) Encode(out []byte, whole bool) []byte {
	whole = whole || !e.began
	if whole {
		e.number = 0
		e.identity ^= 1
	}
	var scrolled motion
	if !whole {
		scrolled = e.scrolled()
	}
	var written []byte
	for q := quantizer; ; q = min(q+coarser, maxQuantizer) {
		written = e.write(whole, scrolled, q)
		if len(written) <= e.maxBytes || q == maxQuantizer {
			break
		}
	}
	e.began = true
	e.number = (e.number + 1) % 16
	e.made, e.last = e.last, e.made
	for i, changed := range e.changed {
		if !changed {
			continue
		}
		e.changed[i] = false
		stride := e.across * block
		at := i/e.across*block*stride + i%e.across*block
		for range block {
			copy(e.before[at:at+block], e.source.y[at:])
			at += stride
		}
	}
	return append(out, written...)
}

func (e *Encoder) write(whole bool, scrolled motion, q int) []byte {
	var all sync.WaitGroup
	next := make(chan *slice, len(e.slices))
	for _, s := range e.slices {
		next <- s
	}
	close(next)
	for range min(runtime.GOMAXPROCS(0), len(e.slices)) {
		all.Go(func() {
			for s := range next {
				s.write(whole, scrolled, q)
			}
		})
	}
	all.Wait()
	var out []byte
	head := byte(0x61) // A slice of a picture that others are predicted from.
	if whole {
		head = 0x65
		out = appendNAL(appendNAL(out, 0x67, e.sequence()), 0x68, parameters())
	}
	for _, s := range e.slices {
		out = appendNAL(out, head, s.out)
	}
	return out
}

// levels are how many macroblocks a second and how many of a picture each level allows (Table A-1),
// those only that let a part be predicted from 512 rows away.
var levels = []struct{ number, second, picture int }{
	{31, 108000, 3600}, {32, 216000, 5120}, {40, 245760, 8192}, {42, 522240, 8704}, {50, 589824, 22080},
	{51, 983040, 36864}, {52, 2073600, 36864}, {60, 4177920, 139264}, {61, 8355840, 139264}, {62, 16711680, 139264},
}

// rate is how many pictures there are in a second at most, for the level.
const rate = 60

func (e *Encoder) level() uint32 {
	n := e.across * e.down
	i := slices.IndexFunc(levels, func(l struct{ number, second, picture int }) bool {
		return n*rate <= l.second && n <= l.picture && max(e.across, e.down)*max(e.across, e.down) <= 8*l.picture
	})
	if i < 0 {
		i = len(levels) - 1
	}
	return uint32(levels[i].number)
}

// sequence is the sequence parameter set.
func (e *Encoder) sequence() []byte {
	var w writer
	w.u(66, 8)   // profile_idc: baseline
	w.u(0xc0, 8) // constraint_set0 and 1: constrained baseline
	w.u(e.level(), 8)
	w.ue(0) // seq_parameter_set_id
	w.ue(0) // log2_max_frame_num_minus4
	w.ue(2) // pic_order_cnt_type: as they are written
	w.ue(1) // max_num_ref_frames
	w.u(0, 1)
	w.ue(uint32(e.across - 1))
	w.ue(uint32(e.down - 1))
	w.u(1, 1) // frame_mbs_only_flag
	w.u(1, 1) // direct_8x8_inference_flag
	// Cropped to even numbers: the chroma of an odd one would be half a sample.
	right, bottom := (e.across*block-e.width)/2, (e.down*block-e.height)/2
	if right+bottom > 0 {
		w.u(1, 1)
		w.ue(0)
		w.ue(uint32(right))
		w.ue(0)
		w.ue(uint32(bottom))
	} else {
		w.u(0, 1)
	}
	w.u(1, 1) // vui_parameters_present_flag
	w.u(0, 2) // aspect_ratio_info_present_flag, overscan_info_present_flag
	w.u(1, 1) // video_signal_type_present_flag
	w.u(5, 3) // video_format: unspecified
	w.u(0, 1) // video_full_range_flag
	w.u(1, 1) // colour_description_present_flag
	w.u(1, 8) // BT.709, three times
	w.u(1, 8)
	w.u(1, 8)
	w.u(0, 5) // chroma_loc_info, timing_info, nal_hrd, vcl_hrd, pic_struct
	w.u(1, 1) // bitstream_restriction_flag: a decoder need not wait for another picture
	w.u(1, 1) // motion_vectors_over_pic_boundaries_flag
	w.ue(0)
	w.ue(0)
	w.ue(16)
	w.ue(16)
	w.ue(0) // max_num_reorder_frames
	w.ue(1) // max_dec_frame_buffering
	w.trail()
	return w.out
}

// parameters is the picture parameter set.
func parameters() []byte {
	var w writer
	w.ue(0)
	w.ue(0)
	w.u(0, 2) // entropy_coding_mode_flag: CAVLC, bottom_field_pic_order_in_frame_present_flag
	w.ue(0)
	w.ue(0)
	w.ue(0)
	w.u(0, 3)
	w.se(quantizer - 26)
	w.se(0)
	w.se(0)
	w.u(1, 1) // deblocking_filter_control_present_flag
	w.u(0, 2)
	w.trail()
	return w.out
}
