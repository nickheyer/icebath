//go:build !(darwin && arm64)

package voice

// setter calls variadic C opus_encoder_ctl with a single integer argument.
type setter func(state uintptr, request, value int32) int32

func configure(set setter, state uintptr, request, value int32) int32 {
	return set(state, request, value)
}
