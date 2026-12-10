package proc

import "golang.org/x/sys/cpu"

// CPUFeatures returns the optional vector and matrix instruction sets supported by the host CPU.
func CPUFeatures() []string {
	sets := []struct {
		has  bool
		name string
	}{
		{cpu.X86.HasSSE42, "SSE4.2"}, {cpu.X86.HasAVX, "AVX"}, {cpu.X86.HasAVX2, "AVX2"}, {cpu.X86.HasFMA, "FMA"}, {cpu.X86.HasF16C, "F16C"},
		{cpu.X86.HasAVXVNNI, "AVX-VNNI"}, {cpu.X86.HasAVX512F, "AVX-512"}, {cpu.X86.HasAVX512VNNI, "AVX-512 VNNI"},
		{cpu.X86.HasAVX512BF16, "AVX-512 BF16"}, {cpu.X86.HasAMXTile && cpu.X86.HasAMXInt8, "AMX"},
		{cpu.ARM64.HasASIMDDP, "dot product"}, {cpu.ARM64.HasFPHP && cpu.ARM64.HasASIMDHP, "FP16"}, {cpu.ARM64.HasI8MM, "int8 matrix"},
		{cpu.ARM64.HasSVE, "SVE"}, {cpu.ARM64.HasSVE2, "SVE2"},
	}
	var out []string
	for _, set := range sets {
		if set.has {
			out = append(out, set.name)
		}
	}
	return out
}
