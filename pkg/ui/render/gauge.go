package render

import (
	"image/color"
	"regexp"
	"strings"
	"sync"

	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

// gaugeBar matches a usage gauge exactly as the provider usage lines draw it: ten cells of "|" then spaces inside brackets, so an
// unrelated "[]" or "[ ]" in text is never painted. It is compiled on first use.
var gaugeBar = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`\[[| ]{10}\]`) })

// Gauges paints every usage gauge in text by how much it shows used: the alarm color above 80%, the accent color above 50%, and
// the healthy color otherwise. Text without a gauge comes back unchanged.
func Gauges(text string, t theme.Theme) string {
	return gaugeBar().ReplaceAllStringFunc(text, func(bar string) string {
		inner := bar[1 : len(bar)-1]
		// The cells must be the fill run followed by the empty run, as the provider draws them.
		if strings.Contains(strings.TrimLeft(inner, "|"), "|") {
			return bar
		}
		return tinted(bar, GaugeColor(float64(strings.Count(inner, "|"))/float64(len(inner)), t), false)
	})
}

// GaugeColor returns the color of a gauge that shows fraction used, from 0 to 1.
func GaugeColor(used float64, t theme.Theme) color.Color {
	switch {
	case used > 0.8:
		return t.Alarm
	case used > 0.5:
		return t.Accent
	}
	return t.Alive
}
