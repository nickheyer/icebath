package images

import (
	"errors"
	"fmt"
	"math"

	"github.com/lotekrelay/icebath/v2/internal/heic/heif"
)

const obuSequenceHeader = 1

var errMalformedAV1 = errors.New("The AVIF image has a malformed AV1 bitstream and cannot be read. Convert it to PNG or JPEG and try again.")

// validateAVIF inspects an AVIF container and every AV1 Sequence Header OBU it carries
// (primary item, grid tiles, overlay layers, alpha items, and av01 sequence tracks) before
// avif.Decode runs, rejecting any coded dimensions that disagree with the container header
// or exceed MaxPixels.
func validateAVIF(data []byte, codedW, codedH int) error {
	info, err := heif.InspectAVIF(data)
	if err != nil {
		return errMalformedAVIF
	}
	if info.PrimaryWidth > 0 && (info.PrimaryWidth != codedW || info.PrimaryHeight != codedH) {
		return fmt.Errorf("The AVIF image declares %dx%d in its header but %dx%d in its primary item. Re-encode it and try again.",
			codedW, codedH, info.PrimaryWidth, info.PrimaryHeight)
	}
	if info.TrackWidth > 0 && (info.TrackWidth != codedW || info.TrackHeight != codedH) {
		return fmt.Errorf("The AVIF image declares %dx%d in its header but %dx%d in its image sequence. Re-encode it and try again.",
			codedW, codedH, info.TrackWidth, info.TrackHeight)
	}
	for _, stream := range info.Streams {
		if err := bounded(stream.Width, stream.Height); err != nil {
			return err
		}
		if err := validateAV1Stream(stream); err != nil {
			return err
		}
	}
	return nil
}

// validateAV1Stream walks every OBU in the optional av1C configOBUs and every sample of stream.
// At least one Sequence Header OBU must appear in av1C or the first sample, and every Sequence
// Header OBU must declare max frame dimensions matching stream.Width x stream.Height.
func validateAV1Stream(stream heif.AVIFStream) error {
	foundSeq := false
	check := func(data []byte) error {
		return eachAV1OBU(data, func(obuType byte, payload []byte) error {
			if obuType != obuSequenceHeader {
				return nil
			}
			w, h, err := parseAV1SequenceHeader(payload)
			if err != nil {
				return err
			}
			if err := bounded(w, h); err != nil {
				return err
			}
			if w != stream.Width || h != stream.Height {
				return fmt.Errorf("The AVIF image decodes at %dx%d but its header declares %dx%d. Re-encode it and try again.",
					w, h, stream.Width, stream.Height)
			}
			foundSeq = true
			return nil
		})
	}
	if len(stream.Config) > 0 {
		if len(stream.Config) < 4 || stream.Config[0] != 0x81 {
			return errMalformedAV1
		}
		if err := check(stream.Config[4:]); err != nil {
			return err
		}
	}
	for i, sample := range stream.Samples {
		if len(sample) == 0 {
			return errMalformedAV1
		}
		if err := check(sample); err != nil {
			return err
		}
		if i == 0 && !foundSeq {
			return errMalformedAV1
		}
	}
	if !foundSeq {
		return errMalformedAV1
	}
	return nil
}

// readLEB128 decodes an AV1 unsigned LEB128 integer per AV1 spec §4.10.5 (at most 8 bytes, value <= 2^32-1).
func readLEB128(b []byte) (uint64, int, bool) {
	var val uint64
	for i := range 8 {
		if i >= len(b) {
			return 0, 0, false
		}
		c := b[i]
		val |= uint64(c&0x7f) << (i * 7)
		if c&0x80 == 0 {
			if val > math.MaxUint32 {
				return 0, 0, false
			}
			return val, i + 1, true
		}
	}
	return 0, 0, false
}

// eachAV1OBU iterates over AV1 Open Bitstream Units in data per AV1 spec §5.3.1 and §5.3.2.
func eachAV1OBU(data []byte, fn func(obuType byte, payload []byte) error) error {
	for off := 0; off < len(data); {
		hdr := data[off]
		off++
		if hdr&0x80 != 0 {
			return errMalformedAV1
		}
		obuType := (hdr >> 3) & 0x0f
		hasExt := (hdr>>2)&1 != 0
		hasSize := (hdr>>1)&1 != 0
		if hasExt {
			if off >= len(data) {
				return errMalformedAV1
			}
			off++
		}
		var payload []byte
		if hasSize {
			size, n, ok := readLEB128(data[off:])
			if !ok {
				return errMalformedAV1
			}
			off += n
			if size > uint64(len(data)-off) {
				return errMalformedAV1
			}
			payload = data[off : off+int(size)]
			off += int(size)
		} else {
			payload = data[off:]
			off = len(data)
		}
		if err := fn(obuType, payload); err != nil {
			return err
		}
	}
	return nil
}

// av1Bits reads big-endian bit fields from an AV1 OBU payload.
type av1Bits struct {
	b   []byte
	pos uint64
	err bool
}

func (r *av1Bits) read(n int) uint64 {
	total := uint64(len(r.b)) * 8
	if r.err || n < 0 || n > 64 || r.pos > total || uint64(n) > total-r.pos {
		r.err = true
		return 0
	}
	var v uint64
	for range n {
		v = v<<1 | uint64((r.b[r.pos>>3]>>(7-(r.pos&7)))&1)
		r.pos++
	}
	return v
}

func (r *av1Bits) bit() bool {
	return r.read(1) != 0
}

// uvlc reads an AV1 variable-length unsigned integer per AV1 spec §4.10.3.
func (r *av1Bits) uvlc() uint64 {
	zeros := 0
	for !r.bit() {
		if r.err {
			return 0
		}
		zeros++
	}
	if zeros >= 32 {
		return (1 << 32) - 1
	}
	if zeros == 0 {
		return 0
	}
	return r.read(zeros) + (1 << zeros) - 1
}

// parseAV1SequenceHeader parses max_frame_width and max_frame_height from an AV1 Sequence Header OBU
// payload per AV1 spec §5.5.1.
func parseAV1SequenceHeader(payload []byte) (int, int, error) {
	r := &av1Bits{b: payload}
	seqProfile := r.read(3)
	if seqProfile > 2 {
		return 0, 0, errMalformedAV1
	}
	stillPicture := r.bit()
	reduced := r.bit()
	if reduced && !stillPicture {
		return 0, 0, errMalformedAV1
	}
	if reduced {
		r.read(5) // seq_level_idx[0]
	} else {
		timingInfoPresent := r.bit()
		decoderModelInfoPresent := false
		var bufferDelayLen int
		if timingInfoPresent {
			r.read(32) // num_units_in_display_tick
			r.read(32) // time_scale
			if r.bit() {
				r.uvlc() // num_ticks_per_picture_minus_1
			}
			decoderModelInfoPresent = r.bit()
			if decoderModelInfoPresent {
				bufferDelayLen = int(r.read(5)) + 1 // buffer_delay_length_minus_1 + 1
				r.read(32)                          // num_units_in_decoding_tick
				r.read(5)                           // buffer_removal_time_length_minus_1
				r.read(5)                           // frame_presentation_time_length_minus_1
			}
		}
		initialDisplayDelayPresent := r.bit()
		operatingPointsCnt := int(r.read(5)) + 1
		for range operatingPointsCnt {
			r.read(12)               // operating_point_idc[i]
			seqLevelIdx := r.read(5) // seq_level_idx[i]
			if seqLevelIdx > 7 {
				r.read(1) // seq_tier[i]
			}
			if decoderModelInfoPresent {
				if r.bit() {
					r.read(bufferDelayLen) // decoder_buffer_delay[i]
					r.read(bufferDelayLen) // encoder_buffer_delay[i]
					r.read(1)              // low_delay_mode_flag[i]
				}
			}
			if initialDisplayDelayPresent {
				if r.bit() {
					r.read(4) // initial_display_delay_minus_1[i]
				}
			}
		}
	}
	widthBits := int(r.read(4)) + 1
	heightBits := int(r.read(4)) + 1
	width := int(r.read(widthBits)) + 1
	height := int(r.read(heightBits)) + 1
	if r.err {
		return 0, 0, errMalformedAV1
	}
	return width, height, nil
}
