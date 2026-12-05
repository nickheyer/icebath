package engine

import (
	"testing"
)

func TestArchRateFromOneLoad(t *testing.T) {
	a := Arch{Compute: []Measure{{Window: 1000, Ubatch: 10, Contexts: 1, Bytes: 600_000, Logits: 100_000}}}
	rate, ok := a.Rate()
	if !ok || rate != 50 {
		t.Fatalf("one load measures %d, %v", rate, ok)
	}
	if _, ok := (Arch{}).Rate(); ok {
		t.Fatal("an architecture no load measured has a rate")
	}
}

func TestArchRateFromTwoWindows(t *testing.T) {
	a := Arch{Compute: []Measure{{Window: 1000, Ubatch: 10, Contexts: 1, Bytes: 1_000_000}, {Window: 3000, Ubatch: 10, Contexts: 1,
		Bytes: 1_400_000}}}
	if rate, ok := a.Rate(); !ok || rate != 20 {
		t.Fatalf("two windows measure %d, %v", rate, ok)
	}
}

func TestArchNeeds(t *testing.T) {
	a := Arch{Refused: 100}
	if got := a.Needs(100); got != "b101" {
		t.Fatalf("the refusing build needs %q", got)
	}
	if got := a.Needs(101); got != "" {
		t.Fatalf("a newer build needs %q", got)
	}
	if got := (Arch{}).Needs(5); got != "" {
		t.Fatalf("an architecture no build refused needs %q", got)
	}
}

// profileFixture returns a profile of four attending layers, the file stating a sliding window but not which layers keep it.
func profileFixture() Profile {
	layers := make([]Layer, 4)
	for i := range layers {
		layers[i] = Layer{Kind: Full, PerToken: 100, Other: 50}
	}
	return Profile{Architecture: "arch-a", Layers: append(layers, Layer{Kind: Recurrent}), SlidingWindow: 512, SlidingUnstated: true,
		Scale: 1}
}

func TestWithArchSetsTheSlidingLayersTheLogShowed(t *testing.T) {
	p := withArch(profileFixture(), map[string]Arch{"arch-a": {Sliding: 3, Attending: 4}})
	if p.sliding() != 3 || p.SlidingUnstated {
		t.Fatalf("the profile has %d sliding layers, unstated %v", p.sliding(), p.SlidingUnstated)
	}
	if p.Layers[0].Kind != Sliding || p.Layers[0].PerToken != 50 || p.Layers[3].Kind != Full || p.Layers[3].PerToken != 100 {
		t.Fatalf("the layers are %+v", p.Layers)
	}
	if p := withArch(profileFixture(), map[string]Arch{"arch-a": {Sliding: 4, Attending: 8}}); p.sliding() != 2 {
		t.Fatalf("a share of a larger model gives %d sliding layers", p.sliding())
	}
	if p := withArch(profileFixture(), nil); p.sliding() != 0 || !p.SlidingUnstated || p.ComputeMeasured {
		t.Fatalf("an architecture no load measured gives %+v", p)
	}
}

func TestWithArchSetsTheComputeRate(t *testing.T) {
	p := withArch(profileFixture(), map[string]Arch{"arch-a": {Compute: []Measure{{Window: 100, Ubatch: 1, Contexts: 1, Bytes: 4600}}}})
	if !p.ComputeMeasured || p.ComputeRate != 46 {
		t.Fatalf("the compute rate is %d, measured %v", p.ComputeRate, p.ComputeMeasured)
	}
	if at := posture(p, false, false); at.ComputePerToken != 46*prefillUbatch {
		t.Fatalf("the posture prices %d bytes a window token", at.ComputePerToken)
	}
}

func TestLoadLinesReadTheCachesAndBuffers(t *testing.T) {
	text := `print_info: arch             = arch-a
llama_kv_cache_iswa: creating non-SWA KV cache, size = 65536 cells
llama_kv_cache:      CUDA0 KV buffer size =   512.00 MiB
llama_kv_cache: size =  512.00 MiB ( 65536 cells,   8 layers,  1/1 seqs), K (q8_0):  256.00 MiB, V (q8_0):  256.00 MiB
llama_kv_cache_iswa: creating     SWA KV cache, size = 1536 cells
llama_kv_cache: size =   60.00 MiB (  1536 cells,  40 layers,  1/1 seqs), K (q8_0):   30.00 MiB, V (q8_0):   30.00 MiB
sched_reserve:      CUDA0 compute buffer size =  1200.50 MiB
sched_reserve:  CUDA_Host compute buffer size =    40.00 MiB
`
	sliding, attending, compute := loadLines(text, 65536)
	if sliding != 40 || attending != 48 || compute != 1240.5 {
		t.Fatalf("the lines read as %d sliding of %d attending, %.2f MiB of compute", sliding, attending, compute)
	}
	if m := unknownArch.FindStringSubmatch("llama_model_load: error loading model architecture: unknown model architecture: 'arch-b'"); m == nil || m[1] != "arch-b" {
		t.Fatalf("the refused architecture reads as %v", m)
	}
}
