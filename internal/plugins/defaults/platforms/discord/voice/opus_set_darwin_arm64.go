package voice

// opus_encoder_ctl with one whole number: on a Mac with Apple's own chips, what C takes after its fixed arguments is read from the
// stack, so the value goes past the eight that travel in registers
type setter func(state uintptr, request int32, r2, r3, r4, r5, r6, r7, value uintptr) int32

func configure(set setter, state uintptr, request, value int32) int32 {
	return set(state, request, 0, 0, 0, 0, 0, 0, uintptr(int64(value)))
}
