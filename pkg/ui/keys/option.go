package keys

import (
	"slices"
	"sync/atomic"

	tea "charm.land/bubbletea/v2"
)

// optionBase lists the base keys under the Option rows below, in US layout order.
const optionBase = "1234567890-=qwertyuiop[]\\asdfghjkl;'zxcvbnm,./"

// optionRow lists the characters that the Option key types over the base keys on a US Mac keyboard.
const optionRow = "¡™£¢∞§¶•ªº–≠œ∑´®†¥¨ˆøπ“‘«åß∂ƒ©˙∆˚¬\u2026æΩ≈ç√∫˜µ≤≥÷"

// optionShiftRow lists the characters that Option and shift together type over the base keys on a US Mac keyboard.
const optionShiftRow = "⁄€‹›ﬁﬂ‡°·‚—±Œ„´‰ˇÁ¨ˆØ∏”'»ÅÍÎÏ˝ÓÔÒÚÆ¸˛Ç◊ı˜Â¯˘¿"

// option maps each Option typed character to its alt chords, with the unshifted chord first when both rows type the character.
var option = func() map[rune][]string {
	base, plain, shift := []rune(optionBase), []rune(optionRow), []rune(optionShiftRow)
	if len(plain) != len(base) || len(shift) != len(base) {
		panic("keys: the Option rows do not line up with the base keys")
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
}()

// optionOn is true when the keymap reads Option typed characters as alt chords. The setting is for Mac keyboards in a terminal that types
// symbols for Option.
var optionOn atomic.Bool

// SetOption makes the keymap read the characters that Option types on a US Mac keyboard as alt chords when on is true, and stops that
// when on is false.
func SetOption(on bool) { optionOn.Store(on) }

// OptionOn reports whether the keymap reads Option typed characters as alt chords.
func OptionOn() bool { return optionOn.Load() }

// optionChords returns the alt chords for an Option typed character while the setting is on. It returns nil when the setting is off or
// the press is any other key.
func optionChords(msg tea.KeyPressMsg) []string {
	if !optionOn.Load() || msg.Mod&^(tea.ModShift|tea.ModCapsLock|tea.ModNumLock|tea.ModScrollLock) != 0 {
		return nil
	}
	if chords, ok := option[msg.ShiftedCode]; ok {
		return chords
	}
	return option[msg.Code]
}

// OptionAlt reports whether the press is an Option typed character that the keymap reads as an alt chord.
func OptionAlt(msg tea.KeyPressMsg) bool { return len(optionChords(msg)) > 0 }
