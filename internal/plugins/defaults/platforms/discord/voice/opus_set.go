//go:build !(darwin && arm64)

package voice

// opus_encoder_ctl with one whole number, which takes any number of arguments in C and gets this one where a fixed one goes
type setter func(state uintptr, request, value int32) int32

func configure(set setter, state uintptr, request, value int32) int32 {
	return set(state, request, value)
}
