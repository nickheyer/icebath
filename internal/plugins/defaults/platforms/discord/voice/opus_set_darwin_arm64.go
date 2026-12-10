package voice

// setter calls variadic C opus_encoder_ctl on darwin/arm64, where variadic arguments are passed on the stack past the 8 register slots.
type setter func(state uintptr, request int32, r2, r3, r4, r5, r6, r7, value uintptr) int32

func configure(set setter, state uintptr, request, value int32) int32 {
	return set(state, request, 0, 0, 0, 0, 0, 0, uintptr(int64(value)))
}
