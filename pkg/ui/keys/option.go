package keys

import (
	"slices"
	"sync"
	"sync/atomic"

	tea "charm.land/bubbletea/v2"
)

// optionBase lists US keyboard base keys corresponding to the macOS Option rows below.
const optionBase = "1234567890-=qwertyuiop[]\\asdfghjkl;'zxcvbnm,./"

// optionRow lists characters produced by macOS Option with optionBase keys.
const optionRow = "¡™£¢∞§¶•ªº–≠œ∑´®†¥¨ˆøπ“‘«åß∂ƒ©˙∆˚¬\u2026æΩ≈ç√∫˜µ≤≥÷"

// optionShiftRow lists characters produced by macOS Option+Shift with optionBase keys.
const optionShiftRow = "⁄€‹›ﬁﬂ‡°·‚—±Œ„´‰ˇÁ¨ˆØ∏”'»ÅÍÎÏ˝ÓÔÒÚÆ¸˛Ç◊ı˜Â¯˘¿"

// option maps macOS Option characters to candidate alt chords, unshifted first, built on first use.
var option = sync.OnceValue(func() map[rune][]string {
	base, plain, shift := []rune(optionBase), []rune(optionRow), []rune(optionShiftRow)
	if len(plain) != len(base) || len(shift) != len(base) {
		panic("keys: Option character tables do not match optionBase length")
	}
	out := map[rune][]string{' ': {canon(tea.ModAlt, "space", 0), canon(tea.ModAlt|tea.ModShift, "space", 0)}}
	for i, r := range plain {
		out[r] = append(out[r], canon(tea.ModAlt, "", base[i]))
	}
	for i, r := range shift {
		c := canon(tea.ModAlt|tea.ModShift, "", base[i])
		if !slices.Contains(out[r], c) {
			out[r] = append(out[r], c)
		}
	}
	return out
})

// optionOn enables mapping macOS Option-typed symbols to alt chords.
var optionOn atomic.Bool

// SetOption enables or disables macOS Option-to-alt chord mapping.
func SetOption(on bool) { optionOn.Store(on) }

// OptionOn reports whether macOS Option-to-alt mapping is enabled.
func OptionOn() bool { return optionOn.Load() }

// optionChords returns alt chords for an Option-typed key when enabled.
func optionChords(msg tea.KeyPressMsg) []string {
	if !optionOn.Load() || msg.Mod&^(tea.ModShift|tea.ModCapsLock|tea.ModNumLock|tea.ModScrollLock) != 0 {
		return nil
	}
	chords := option()
	if typed, ok := chords[msg.ShiftedCode]; ok {
		return typed
	}
	return chords[msg.Code]
}

// OptionAlt reports whether msg is an Option-typed symbol mapped to an alt chord.
func OptionAlt(msg tea.KeyPressMsg) bool { return len(optionChords(msg)) > 0 }
