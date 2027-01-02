package computerfake

// encodeH264 writes a picture as one H.264 access unit that every decoder reads: a baseline key
// frame whose macroblocks hold their samples uncompressed (I_PCM), with its parameter sets.
func encodeH264(pixels []byte, width, height int) []byte {
	mbw, mbh := (width+15)/16, (height+15)/16

	var sps bits
	sps.u(8, 66)   // profile_idc: baseline
	sps.u(8, 0xc0) // constraint_set0 and 1
	sps.u(8, 40)   // level_idc 4.0
	sps.ue(0)      // seq_parameter_set_id
	sps.ue(0)      // log2_max_frame_num_minus4
	sps.ue(2)      // pic_order_cnt_type
	sps.ue(0)      // max_num_ref_frames
	sps.u(1, 0)    // gaps_in_frame_num_value_allowed_flag
	sps.ue(uint32(mbw - 1))
	sps.ue(uint32(mbh - 1))
	sps.u(1, 1) // frame_mbs_only_flag
	sps.u(1, 1) // direct_8x8_inference_flag
	sps.u(1, 1) // frame_cropping_flag, in units of two pixels
	sps.ue(0)
	sps.ue(uint32((mbw*16 - width) / 2))
	sps.ue(0)
	sps.ue(uint32((mbh*16 - height) / 2))
	sps.u(1, 1) // vui_parameters_present_flag
	sps.u(2, 0) // aspect_ratio_info_present_flag, overscan_info_present_flag
	sps.u(1, 1) // video_signal_type_present_flag
	sps.u(3, 5) // video_format: unspecified
	sps.u(1, 0) // video_full_range_flag
	sps.u(1, 1) // colour_description_present_flag
	sps.u(8, 6) // BT.601, three times
	sps.u(8, 6)
	sps.u(8, 6)
	sps.u(6, 0) // no chroma location, timing, HRDs, picture structure or restriction
	sps.trail()

	var pps bits
	pps.ue(0)   // pic_parameter_set_id
	pps.ue(0)   // seq_parameter_set_id
	pps.u(1, 0) // entropy_coding_mode_flag: CAVLC
	pps.u(1, 0) // bottom_field_pic_order_in_frame_present_flag
	pps.ue(0)   // num_slice_groups_minus1
	pps.ue(0)   // num_ref_idx_l0_default_active_minus1
	pps.ue(0)   // num_ref_idx_l1_default_active_minus1
	pps.u(3, 0) // weighted_pred_flag, weighted_bipred_idc
	pps.ue(0)   // pic_init_qp_minus26
	pps.ue(0)   // pic_init_qs_minus26
	pps.ue(0)   // chroma_qp_index_offset
	pps.u(1, 1) // deblocking_filter_control_present_flag
	pps.u(2, 0) // constrained_intra_pred_flag, redundant_pic_cnt_present_flag
	pps.trail()

	var slice bits
	slice.ue(0)   // first_mb_in_slice
	slice.ue(7)   // slice_type: I, the whole picture
	slice.ue(0)   // pic_parameter_set_id
	slice.u(4, 0) // frame_num
	slice.ue(0)   // idr_pic_id
	slice.u(2, 0) // no_output_of_prior_pics_flag, long_term_reference_flag
	slice.ue(0)   // slice_qp_delta
	slice.ue(1)   // disable_deblocking_filter_idc
	at := func(x, y int) (int, int, int) {
		i := (min(y, height-1)*width + min(x, width-1)) * 4
		return int(pixels[i]), int(pixels[i+1]), int(pixels[i+2])
	}
	for my := range mbh {
		for mx := range mbw {
			slice.ue(25) // mb_type: I_PCM
			slice.align()
			var chroma [2][64]byte
			for y := range 16 {
				for x := range 16 {
					b, g, r := at(mx*16+x, my*16+y)
					slice.out = append(slice.out, byte((66*r+129*g+25*b+128)>>8+16))
					if x%2 == 0 && y%2 == 0 {
						chroma[0][y/2*8+x/2] = byte((-38*r-74*g+112*b+128)>>8 + 128)
						chroma[1][y/2*8+x/2] = byte((112*r-94*g-18*b+128)>>8 + 128)
					}
				}
			}
			slice.out = append(append(slice.out, chroma[0][:]...), chroma[1][:]...)
		}
	}
	slice.trail()

	out := nal(nil, 0x67, sps.out)
	out = nal(out, 0x68, pps.out)
	return nal(out, 0x65, slice.out)
}

// nal appends a NAL unit in Annex B form, with the bytes that keep a start code out of it.
func nal(out []byte, head byte, body []byte) []byte {
	out = append(out, 0, 0, 0, 1, head)
	zeros := 0
	for _, b := range body {
		if zeros >= 2 && b <= 3 {
			out = append(out, 3)
			zeros = 0
		}
		out = append(out, b)
		if b == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return out
}

// bits writes a bit stream, the highest bit first.
type bits struct {
	out  []byte
	free int
}

func (b *bits) u(n int, v uint32) {
	for i := n - 1; i >= 0; i-- {
		if b.free == 0 {
			b.out, b.free = append(b.out, 0), 8
		}
		b.free--
		b.out[len(b.out)-1] |= byte(v>>i&1) << b.free
	}
}

// ue writes v as an unsigned Exp-Golomb code.
func (b *bits) ue(v uint32) {
	n := 0
	for (v+1)>>(n+1) != 0 {
		n++
	}
	b.u(n, 0)
	b.u(n+1, v+1)
}

func (b *bits) align() { b.free = 0 }

// trail ends a NAL unit's body.
func (b *bits) trail() {
	b.u(1, 1)
	b.align()
}
