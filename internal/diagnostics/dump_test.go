package diagnostics

import (
	"math"
	"testing"
	"time"
)

func TestGrowthRates(t *testing.T) {
	t0 := time.Date(2026, 12, 7, 3, 0, 0, 0, time.UTC)
	const mib = 1 << 20

	t.Run("insufficient post-warmup span", func(t *testing.T) {
		samples := []memSample{
			{at: t0, heap: 180 * mib, resident: 500 * mib},
			{at: t0.Add(4 * time.Minute), heap: 200 * mib, resident: 540 * mib},
		}
		resBPS, heapBPS, sustained := growthRates(samples, memSample{at: t0.Add(9 * time.Minute), heap: 220 * mib, resident: 580 * mib})
		if resBPS != 0 || heapBPS != 0 || sustained {
			t.Fatalf("expected 0, 0, false for < growthBase; got res=%v heap=%v sustained=%v", resBPS, heapBPS, sustained)
		}
	})

	t.Run("steady or falling post-warmup RSS", func(t *testing.T) {
		var samples []memSample
		for i := range 20 {
			at := t0.Add(time.Duration(i) * time.Minute)
			// Steady heap, slightly falling RSS after warmup
			samples = append(samples, memSample{at: at, heap: 180 * mib, resident: (560 - int64(i)) * mib})
		}
		resBPS, _, sustained := growthRates(samples, memSample{at: t0.Add(20 * time.Minute), heap: 180 * mib, resident: 540 * mib})
		if sustained || resBPS > 0 {
			t.Fatalf("expected non-positive non-sustained rate, got resBPS=%v sustained=%v", resBPS, sustained)
		}
	})

	t.Run("sustained Go heap leak", func(t *testing.T) {
		// +200 MiB/hr = 50 MiB over 15 minutes
		var samples []memSample
		for i := range 15 {
			at := t0.Add(time.Duration(i) * time.Minute)
			delta := int64(float64(i) * 200.0 / 60.0 * mib)
			samples = append(samples, memSample{at: at, heap: 180*mib + delta, resident: 400*mib + delta})
		}
		deltaNow := int64(15.0 * 200.0 / 60.0 * mib)
		resBPS, _, sustained := growthRates(samples, memSample{at: t0.Add(15 * time.Minute), heap: 180*mib + deltaNow, resident: 400*mib + deltaNow})
		resMBHr := resBPS * 3600 / mib
		if !sustained || math.Abs(resMBHr-200) > 2 {
			t.Fatalf("expected sustained ~200 MiB/hr, got %.2f MiB/hr sustained=%v", resMBHr, sustained)
		}
	})

	t.Run("sustained non-Go RSS leak", func(t *testing.T) {
		var samples []memSample
		for i := range 15 {
			at := t0.Add(time.Duration(i) * time.Minute)
			delta := int64(float64(i) * 180.0 / 60.0 * mib)
			samples = append(samples, memSample{at: at, heap: 150 * mib, resident: 400*mib + delta})
		}
		deltaNow := int64(15.0 * 180.0 / 60.0 * mib)
		resBPS, heapBPS, sustained := growthRates(samples, memSample{at: t0.Add(15 * time.Minute), heap: 150 * mib, resident: 400*mib + deltaNow})
		if !sustained || resBPS <= 0 || heapBPS != 0 {
			t.Fatalf("expected sustained non-Go RSS leak, got resBPS=%v heapBPS=%v sustained=%v", resBPS, heapBPS, sustained)
		}
	})

	t.Run("transient spike that drops back down", func(t *testing.T) {
		var samples []memSample
		for i := range 12 {
			at := t0.Add(time.Duration(i) * time.Minute)
			res := int64(300 * mib)
			if i >= 6 && i <= 10 {
				res = 600 * mib
			}
			if i == 11 {
				res = 420 * mib
			}
			samples = append(samples, memSample{at: at, heap: 150 * mib, resident: res})
		}
		_, _, sustained := growthRates(samples, memSample{at: t0.Add(12 * time.Minute), heap: 150 * mib, resident: 420 * mib})
		if sustained {
			t.Fatal("expected transient spike that dropped >5% below peak with flat heap not to count as sustained")
		}
	})
}

func TestRecordSampleWarmupCadenceAndCap(t *testing.T) {
	t0 := time.Date(2026, 12, 7, 3, 0, 0, 0, time.UTC)
	d := &Diagnostics{started: t0}

	// During warmup: ignored.
	d.recordSample(t0.Add(growthWarmup-time.Second), snapshot{heap: 100, resident: 200})
	if len(d.samples) != 0 {
		t.Fatalf("expected no samples during warmup, got %d", len(d.samples))
	}

	// First post-warmup sample accepted.
	first := t0.Add(growthWarmup)
	d.recordSample(first, snapshot{heap: 100, resident: 200})
	if len(d.samples) != 1 {
		t.Fatalf("expected 1 sample after warmup, got %d", len(d.samples))
	}

	// Within sampleEvery: ignored.
	d.recordSample(first.Add(sampleEvery-time.Second), snapshot{heap: 110, resident: 210})
	if len(d.samples) != 1 {
		t.Fatalf("expected cadence throttling to keep 1 sample, got %d", len(d.samples))
	}

	// Exceeding maxSamples caps length at maxSamples and retains newest.
	for i := 1; i <= maxSamples+10; i++ {
		d.recordSample(first.Add(time.Duration(i)*sampleEvery), snapshot{heap: int64(100 + i), resident: int64(200 + i)})
	}
	if len(d.samples) != maxSamples {
		t.Fatalf("expected %d capped samples, got %d", maxSamples, len(d.samples))
	}
	if d.samples[0].resident != 211 || d.samples[maxSamples-1].resident != 200+maxSamples+10 {
		t.Fatalf("unexpected ring bounds: first=%+v last=%+v", d.samples[0], d.samples[maxSamples-1])
	}
}
