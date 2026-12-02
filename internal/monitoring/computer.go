package monitoring

import (
	"context"
	"strconv"

	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Makers of graphics processors, as a label of their measures
var makers = []string{proc.NVIDIA, proc.AMD, proc.Intel, proc.Apple, proc.Qualcomm}

// Measures of this computer the host takes beside those of the process, as the one reading of them in pkg/proc has them: its battery,
// where it has one, and each graphics processor by its place among them and its maker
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
		{Name: "icebath.computer.battery.charge", About: "Charge of the battery of this computer", Unit: "1", Kind: Gauge,
			Read: battery(func(b proc.Battery) (float64, bool) { return float64(b.Percent) / 100, b.Percent >= 0 })},
		{Name: "icebath.computer.battery.draining", About: "Whether this computer runs on its battery", Unit: "1", Kind: Gauge,
			Read: battery(func(b proc.Battery) (float64, bool) { return flag(b.Draining), b.Draining || b.Plugged })},
		{Name: "icebath.computer.battery.saver", About: "Whether the system of this computer saves power", Unit: "1", Kind: Gauge,
			Read: battery(func(b proc.Battery) (float64, bool) { return flag(b.Saver), true })},
		{Name: "icebath.computer.battery.left", About: "How long the battery lasts at the rate it drains now", Unit: "s", Kind: Gauge,
			Read: battery(func(b proc.Battery) (float64, bool) { return b.Left.Seconds(), b.Left > 0 })},
		{Name: "icebath.computer.gpu.memory", About: "Memory of each graphics processor, or of the computer it works in", Unit: "By",
			Kind: Gauge, Labels: gpu, Read: graphics(func(g proc.GPU) (float64, bool) { return float64(g.Memory), g.Memory > 0 })},
		{Name: "icebath.computer.gpu.memory.free", About: "Memory of each graphics processor free now", Unit: "By", Kind: Gauge,
			Labels: gpu, Read: graphics(func(g proc.GPU) (float64, bool) { return float64(g.Free), g.Memory > 0 })},
		{Name: "icebath.computer.gpu.busy", About: "Share of the last moment each graphics processor was busy", Unit: "1", Kind: Gauge,
			Labels: gpu, Read: graphics(func(g proc.GPU) (float64, bool) { return float64(g.Busy) / 100, g.Busy >= 0 })},
	}
}
