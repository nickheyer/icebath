package gateway

import (
	"cmp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// Text the connection says, such as why it fell, what it waits on the person for or what it logs, with the value each setting of the app's
// own sections reads for use put back as the settings write it where that holds a reference to a variable, item by item in a list, and the
// value of each of its secrets masked: what a person reads of the connection never shows the value of a variable its settings name, nor a
// secret
func (l *Link) said(text string) string {
	if text == "" || l.Config == nil {
		return text
	}
	base := gatewayconfig.Platform(l.Platform.Name)
	var swaps []swap
	for _, section := range l.Config.Sections() {
		if section.Key != base && !strings.HasPrefix(section.Key, base+".") {
			continue
		}
		for _, setting := range section.Settings {
			swaps = append(swaps, swapsOf(setting, l.Config.Get(setting.Key), l.Config.Written(setting.Key))...)
		}
	}
	// The longest value first, so one that holds another is put back whole
	slices.SortStableFunc(swaps, func(a, b swap) int { return cmp.Compare(len(b.used), len(a.used)) })
	for _, s := range swaps {
		text = swapWhole(text, s.used, s.shown)
	}
	return text
}

// A value read for use, and what is said in its place
type swap struct{ used, shown string }

// What is said in place of the value of the setting read for use: the value as written where that holds a reference, the mask for a
// secret that is not one reference to a variable, nothing else; a list item by item where the list read for use holds as many as written
func swapsOf(setting config.Setting, used, written any) []swap {
	if items, ok := texts(used); ok {
		shown, ok := texts(written)
		if !ok || len(shown) != len(items) {
			return nil
		}
		var out []swap
		for i := range items {
			out = append(out, swapsOf(setting, items[i], shown[i])...)
		}
		return out
	}
	text, isText := used.(string)
	if text = strings.TrimSpace(text); !isText || text == "" {
		return nil
	}
	shown := strings.TrimSpace(cast.ToString(written))
	switch {
	case setting.Secret && !config.Reference(shown):
		return []swap{{text, config.Hidden}}
	case text != shown && config.Referencing(shown):
		return []swap{{text, shown}}
	}
	return nil
}

// Items of a list of text, false for a value that is no list
func texts(value any) ([]any, bool) {
	switch items := value.(type) {
	case []any:
		return items, true
	case []string:
		out := make([]any, len(items))
		for i, item := range items {
			out[i] = item
		}
		return out, true
	}
	return nil, false
}

// The error of the connection as the person reads it, the values of the app's settings in its words said as said gives them, the error
// itself kept beneath it for whoever asks what it is, such as whether the app refused it for good; nil for nil
func (l *Link) sayErr(err error) error {
	if err == nil {
		return nil
	}
	if said := l.said(err.Error()); said != err.Error() {
		return &saidError{said: said, err: err}
	}
	return err
}

// An error said with the values of the app's settings as the settings write them
type saidError struct {
	said string
	err  error
}

func (e *saidError) Error() string { return e.said }

func (e *saidError) Unwrap() error { return e.err }

// Text with every place the value stands whole put back as shown: a value that starts or ends with a letter or a digit stands whole only
// where no letter or digit is beside that end, so a short value never takes a piece of a longer word or number
func swapWhole(text, used, shown string) string {
	first, _ := utf8.DecodeRuneInString(used)
	last, _ := utf8.DecodeLastRuneInString(used)
	var out strings.Builder
	kept := 0
	for from := 0; from <= len(text)-len(used); {
		at := strings.Index(text[from:], used)
		if at < 0 {
			break
		}
		at += from
		end := at + len(used)
		before, _ := utf8.DecodeLastRuneInString(text[:at])
		after, _ := utf8.DecodeRuneInString(text[end:])
		if (at == 0 || !lettered(first) || !lettered(before)) && (end == len(text) || !lettered(last) || !lettered(after)) {
			out.WriteString(text[kept:at])
			out.WriteString(shown)
			kept, from = end, end
			continue
		}
		from = at + 1
	}
	out.WriteString(text[kept:])
	return out.String()
}

// Whether the character is a letter or a digit
func lettered(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}
