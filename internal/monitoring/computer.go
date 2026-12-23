package monitoring

import (
	"context"
	"strconv"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// makers lists supported GPU vendor label values.
var makers = []string{proc.NVIDIA, proc.AMD, proc.Intel, proc.Apple, proc.Qualcomm}

// computerMetrics returns host battery and per-GPU metrics from pkg/proc.
func computerMetrics() []Metric {
	battery := func(read func(proc.Battery) (float64, bool)) func(ctx context.Context) []Point {
		return func(ctx context.Context) []Point {
			b, has := proc.ReadBattery()
			if !has {
				return nil
			}
			if value, ok := read(b); ok {
				return []Point{{Value: value}}
			}
			return nil
		}
	}
	flag := func(on bool) float64 {
		if on {
			return 1
		}
		return 0
	}
	gpu := []Label{{Name: "gpu"}, {Name: "maker", Values: makers}}
	graphics := func(read func(proc.GPU) (float64, bool)) func(ctx context.Context) []Point {
		return func(ctx context.Context) []Point {
			var out []Point
			for i, g := range Shared(ctx, "computer.gpus", proc.ReadGPUs) {
				if value, ok := read(g); ok {
					out = append(out, Point{Labels: map[string]string{"gpu": strconv.Itoa(i), "maker": g.Vendor}, Value: value})
				}
			}
			return out
		}
	}
	return []Metric{
		{Name: "icebath.computer.battery.charge", About: "Current battery charge fraction", Unit: "1", Kind: Gauge,
			Read: battery(func(b proc.Battery) (float64, bool) { return float64(b.Percent) / 100, b.Percent >= 0 })},
		{Name: "icebath.computer.battery.draining", About: "Whether the computer is running on battery", Unit: "1", Kind: Gauge,
			Read: battery(func(b proc.Battery) (float64, bool) { return flag(b.Draining), b.Draining || b.Plugged })},
		{Name: "icebath.computer.battery.saver", About: "Whether power saving mode is enabled", Unit: "1", Kind: Gauge,
			Read: battery(func(b proc.Battery) (float64, bool) { return flag(b.Saver), true })},
		{Name: "icebath.computer.battery.left", About: "Estimated remaining battery runtime", Unit: "s", Kind: Gauge,
			Read: battery(func(b proc.Battery) (float64, bool) { return b.Left.Seconds(), b.Left > 0 })},
		{Name: "icebath.computer.gpu.memory", About: "Total memory for each GPU, or system memory for an integrated GPU", Unit: "By",
			Kind: Gauge, Labels: gpu, Read: graphics(func(g proc.GPU) (float64, bool) { return float64(g.Memory), g.Memory > 0 })},
		{Name: "icebath.computer.gpu.memory.free", About: "Free memory for each GPU", Unit: "By", Kind: Gauge,
			Labels: gpu, Read: graphics(func(g proc.GPU) (float64, bool) { return float64(g.Free), g.Memory > 0 })},
		{Name: "icebath.computer.gpu.busy", About: "Recent GPU busy utilization fraction", Unit: "1", Kind: Gauge,
			Labels: gpu, Read: graphics(func(g proc.GPU) (float64, bool) { return float64(g.Busy) / 100, g.Busy >= 0 })},
	}
}
