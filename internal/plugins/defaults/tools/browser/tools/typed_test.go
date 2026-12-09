package tools

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/pyast"
)

const typedPassword = "Hunter2Correct!"

// A snippet whose 900-term concatenation upstream's walk gave up on, with a lone quote in a comment ended by a bare \r
func longChainSnippet() string {
	terms := make([]string, 900)
	for i := range terms {
		terms[i] = fmt.Sprintf("'.c%d{}'", i)
	}
	return "# don't echo the password\rcss = " + strings.Join(terms, " + ") + "\rfill_input('#password', '" + typedPassword + "')\r"
}

// An ordinary password typed by a browser_exec snippet matches no secret shape, yet the code shown masks it however the snippet spells,
// binds or passes it, parsed or not, and the arguments the handler gets keep it
func TestTypedPasswordNeverShows(t *testing.T) {
	cfg := config.New(t.TempDir())
	for _, code := range []string{
		"fill_input('input[type=password]', 'Hunter2Correct!')",
		"js(\"document.querySelector('#pwd').value='Hunter2Correct!'\")",
		"cdp('Input.insertText', text='Hunter2Correct!')",
		"fill_input('#p', 'abc\\'Hunter2Correct!')",
		"fill_input('#p', \"\"\"Hunter2Correct!\"\"\")",
		"fill_input('#p', 'Hunter2Correct!",
		"type_text('Hunter2Correct!')",
		"fill_input('input[type=password]:not(.x)', 'Hunter2Correct!')",
		"fill_input('#a, #pass', 'Hunter2Correct!')",
		"fill_input('#p', f'Hunter2Correct!')",
		"fill_input('#p', r'Hunter2Correct!')",
		"pw = 'Hunter2Correct!'\nfill_input('#p', pw)",
		"params = {'text': 'Hunter2Correct!'}\ncdp('Input.insertText', **params)",
		"params = {\"text\": \"Hunter2Correct!\"}\ncdp('Input.insertText', params)",
		"params = {'text': 'Hunter2Correct!'}\ncdp('Input.insertText', {**params})",
		"params = {'text': 'Hunter2Correct!'}\nparams = {**params}\ncdp('Input.insertText', **params)",
		"fill_input('#p', ('Hunter2Correct!'))",
		"fill_input('#p', '' 'Hunter2Correct!')",
		"fill_input(text='Hunter2Correct!', selector='#p')",
		"fill_input('#p', f'{1}Hunter2Correct!')",
		"pw = ('Hunter2Correct!')\nfill_input('#p', pw)",
		"fill_input('#p', ('Hunter2Correct!'",
		"x = 1\rfill_input('#p', 'Hunter2Correct!')",
		"x = 1\r\nfill_input('#p', 'Hunter2Correct!')",
		"x = 1\rfill_input('#p', 'Hunter2Correct!')\nprint('hello world, a longer line here')",
		"s = '''a\rb'''\r\nfill_input('#p', 'Hunter2Correct!')\rprint('kept')\n",
		"sel, pw = '#p', 'Hunter2Correct!'\nfill_input(sel, pw)",
		"fill_input(*('#p', 'Hunter2Correct!'))",
		"fill_input(**{'selector': '#p', 'text': 'Hunter2Correct!'})",
		"for pw in ['Hunter2Correct!']:\n    fill_input('#p', pw)",
		"def go(pw):\n    fill_input('#p', pw)\ngo('Hunter2Correct!')",
		"fill_input('#p',\r  # it's here\r  'Hunter2Correct!'))\r",
		longChainSnippet(),
		"cdp('Input.insertText', text='Hunter2Correct!')\n)",
		"pw = 'Hunter2Correct!'\nfor ch in pw:\n    press_key(ch)",
		"for c in 'Hunter2Correct!':\n    cdp('Input.dispatchKeyEvent', type='char', text=c)",
		"pw = 'Hunter2Correct!'\njs(f\"document.querySelector('#p').value = '{pw}'\")",
		"def go(pw='Hunter2Correct!'):\n    fill_input('#p', pw)\ngo()",
		"type_text(b'Hunter2Correct!'.decode())",
		"fill_input('#p', 'Hunter2Correct!' + " + strings.Repeat("-", 7000) + "1)",
	} {
		shown := maskTyped(code)
		if strings.Contains(shown, typedPassword) || !strings.Contains(shown, "***") {
			t.Errorf("maskTyped(%q) = %q", code, shown)
		}
		args := map[string]any{"code": code}
		got, _ := shownExec(cfg, args)["code"].(string)
		if strings.Contains(got, typedPassword) || !strings.Contains(got, "***") {
			t.Errorf("shownExec code of %q = %q", code, got)
		}
		if args["code"] != code {
			t.Errorf("shownExec changed the arguments of %q: %q", code, args["code"])
		}
	}
}

// Only typed values are masked: a URL, a text keyword of a call that types nothing, a selector and a .value comparison read as written
func TestTypedKeepsSelectorsURLsAndUntypedStrings(t *testing.T) {
	code := "new_tab(url='https://example.com/login', text='Search page')\n" +
		"fill_input('input[type=password]:not(.x)', 'Hunter2Correct!')\n" +
		"cdp('Input.insertText', text='Hunter2Correct!')\n" +
		"js(\"document.querySelector('#u').value == 'admin'\")"
	shown := maskTyped(code)
	if strings.Contains(shown, typedPassword) {
		t.Errorf("maskTyped shows the password: %q", shown)
	}
	for _, kept := range []string{"https://example.com/login", "text='Search page'", "input[type=password]:not(.x)", ".value == 'admin'"} {
		if !strings.Contains(shown, kept) {
			t.Errorf("maskTyped lost %q: %q", kept, shown)
		}
	}
}

// The code shown for each way of typing: what is typed is replaced by '***' and everything else reads as written
func TestTypedMasksExactly(t *testing.T) {
	for code, want := range map[string]string{
		// the syntax tree: positions, keywords, implicit concatenation, f-strings and t-strings whole
		"fill_input('input[type=password]', 'Hunter2Correct!')":                  "fill_input('input[type=password]', '***')",
		"fill_input('#p', '' 'Hunter2Correct!')":                                 "fill_input('#p', '***')",
		"fill_input(text='Hunter2Correct!', selector='#p')":                      "fill_input(text='***', selector='#p')",
		"fill_input('#p', f'{1}Hunter2Correct!')":                                "fill_input('#p', '***')",
		"fill_input('#p', t'Hunter2Correct!')":                                   "fill_input('#p', '***')",
		"sel, pw = '#p', 'Hunter2Correct!'\nfill_input(sel, pw)":                 "sel, pw = '***', '***'\nfill_input(sel, pw)",
		"s = '''a\rb'''\r\nfill_input('#p', 'Hunter2Correct!')\rprint('kept')\n": "s = '''a\rb'''\r\nfill_input('#p', '***')\rprint('kept')\n",
		longChainSnippet(): strings.Replace(longChainSnippet(), "'"+typedPassword+"'", "'***'", 1),
		// script setting an input's value, by a literal or by a value put into the script
		"js(\"document.querySelector('#pwd').value='Hunter2Correct!'\")": "js(\"document.querySelector('#pwd').value='***'\")",
		"pw = 'Hunter2Correct!'\njs(f\"document.querySelector('#p').value = '{pw}'\")": "pw = '***'\n" +
			"js(f\"document.querySelector('#p').value = '***'\")",
		"pw = 'Hunter2Correct!'\njs(\"document.querySelector('#p').value = '\" + pw + \"'\")": "pw = '***'\n" +
			"js(\"document.querySelector('#p').value = '***'\")",
		"pw = 'Hunter2Correct!'\njs(\"document.querySelector('#p').value = '{}'\".format(pw))": "pw = '***'\n" +
			"js(\"document.querySelector('#p').value = '***'\".format(pw))",
		"pw = 'Hunter2Correct!'\njs(\"document.querySelector('#p').value = '%s'\" % pw)": "pw = '***'\n" +
			"js(\"document.querySelector('#p').value = '***'\" % pw)",
		"pw = 'Hunter2Correct!'\njs(f\"document.execCommand('insertText', false, {json.dumps(pw)})\")": "pw = '***'\n" +
			"js(f\"document.execCommand('insertText', false, {json.dumps(pw)})\")",
		// browser commands that insert text
		"cdp('Input.insertText', **dict(text='Hunter2Correct!'))": "cdp('Input.insertText', **dict(text='***'))",
		"logins = {'site': {'text': 'Hunter2Correct!'}}\ncdp('Input.insertText', **logins['site'])": "logins = {'***': {'***': '***'}}\n" +
			"cdp('Input.insertText', **logins['***'])",
		"sid = cdp('Target.attachToTarget', targetId='t1', flatten=True)['sessionId']\ncdp('Input.insertText', session_id=sid, text='Hunter2Correct!')": "" +
			"sid = cdp('Target.attachToTarget', targetId='t1', flatten=True)['sessionId']\ncdp('Input.insertText', session_id=sid, text='***')",
		"def params():\n    return {'text': 'Hunter2Correct!'}\ncdp('Input.insertText', **params())": "def params():\n" +
			"    return {'text': '***'}\ncdp('Input.insertText', **params())",
		"cdp('Input.imeSetComposition', text='Hunter2Correct!', selectionStart=0, selectionEnd=15)": "cdp('Input.imeSetComposition', " +
			"text='***', selectionStart=0, selectionEnd=15)",
		// one key at a time: a password pressed key by key is masked where it is bound, a key name stays readable
		"pw = 'Hunter2Correct!'\nfor ch in pw:\n    press_key(ch)\npress_key('Enter')": "pw = '***'\nfor ch in pw:\n    press_key(ch)\n" +
			"press_key('Enter')",
		"for ch in 'Hunter2Correct!':\n    dispatch_key('#p', ch)\ndispatch_key('#p', 'Enter')": "for ch in '***':\n" +
			"    dispatch_key('#p', ch)\ndispatch_key('#p', 'Enter')",
		"for ch in 'Hunter2Correct!':\n    dispatch_key('#p', key=ch)": "for ch in '***':\n    dispatch_key('#p', key=ch)",
		"press_key('H')\npress_key('Tab')":                             "press_key('***')\npress_key('Tab')",
		"for c in 'Hunter2Correct!':\n    cdp('Input.dispatchKeyEvent', type='char', text=c)": "for c in '***':\n" +
			"    cdp('Input.dispatchKeyEvent', type='char', text=c)",
		"cdp('Input.dispatchKeyEvent', type='keyDown', key='H', code='KeyH', windowsVirtualKeyCode=72, unmodifiedText='h', text='H')": "" +
			"cdp('Input.dispatchKeyEvent', type='keyDown', key='***', code='***', windowsVirtualKeyCode='***', unmodifiedText='***', text='***')",
		"cdp('Input.dispatchKeyEvent', type='keyDown', key='Enter', code='Enter', windowsVirtualKeyCode=13)": "" +
			"cdp('Input.dispatchKeyEvent', type='keyDown', key='Enter', code='Enter', windowsVirtualKeyCode=13)",
		"event = {'type': 'char', 'text': 'H', 'key': 'H', 'code': 'KeyH'}\ncdp('Input.dispatchKeyEvent', **event)": "" +
			"event = {'type': 'char', 'text': '***', 'key': '***', 'code': '***'}\ncdp('Input.dispatchKeyEvent', **event)",
		// values reached through defaults, returns, lambdas, methods, class attributes and match captures
		"def go(pw='Hunter2Correct!'):\n    fill_input('#p', pw)\ngo()": "def go(pw='***'):\n    fill_input('#p', pw)\ngo()",
		"def secret():\n    return 'Hunter2Correct!'\nfill_input('#p', secret())": "def secret():\n    return '***'\n" +
			"fill_input('#p', secret())",
		"go = lambda pw: fill_input('#p', pw)\ngo('Hunter2Correct!')": "go = lambda pw: fill_input('#p', pw)\ngo('***')",
		"class Login:\n    def go(self, pw):\n        fill_input('#p', pw)\nLogin().go('Hunter2Correct!')": "class Login:\n" +
			"    def go(self, pw):\n        fill_input('#p', pw)\nLogin().go('***')",
		"class Creds:\n    pw = 'Hunter2Correct!'\nfill_input('#p', Creds.pw)": "class Creds:\n    pw = '***'\nfill_input('#p', Creds.pw)",
		"match {'pw': 'Hunter2Correct!'}:\n    case {'pw': pw}:\n        fill_input('#p', pw)": "match {'***': '***'}:\n" +
			"    case {'pw': pw}:\n        fill_input('#p', pw)",
		// bytes a snippet decodes and a number typed as a PIN
		"type_text(b'Hunter2Correct!'.decode())": "type_text('***'.decode())",
		"fill_input('#pin', 482913, timeout=5)":  "fill_input('#pin', '***', timeout=5)",
		// code that does not parse: every literal of each typing call region
		"fill_input('#p', 'Hunter2Correct!":                        "fill_input('***', ***",
		"fill_input('#p',\r  # it's here\r  'Hunter2Correct!'))\r": "fill_input('***',\r  # it***\r  '***'))\r",
		"cdp('Input.insertText', text='Hunter2Correct!')\n)":       "cdp('Input.insertText', text='***')\n)",
	} {
		if got := maskTyped(code); got != want {
			t.Errorf("maskTyped(%q) = %q, want %q", code, got, want)
		}
	}
}

// A snippet the walk cannot finish has every literal of it masked by the raw scan, which leaves no typed value behind either
func TestTypedWholeLiteralFallback(t *testing.T) {
	code := longChainSnippet()
	shown := applyMasks(code, literalRegions(code, 0, len(code)))
	if strings.Contains(shown, typedPassword) || strings.Contains(shown, ".c899") || !strings.Contains(shown, "css = '***' + '***'") {
		t.Errorf("the whole-literal scan shows %q", shown)
	}
}

// Code nested deeper than CPython's parser goes, where ast.parse raises MemoryError and not SyntaxError, has every literal of it masked,
// those outside each typing call too, as upstream's display masking does when the walk raises
func TestTypedTooDeepForTheParserMasksEveryLiteral(t *testing.T) {
	deep := strings.Repeat("-", 7000) + "1"
	code := "new_tab(url='https://example.com/login')\nfill_input('#p', '" + typedPassword + "' + " + deep + ")"
	if _, err := pyast.Parse(code); !errors.Is(err, pyast.ErrTooComplex) {
		t.Fatalf("the parser read 7000 unary minus signs as %v, not as too complex", err)
	}
	want := "new_tab(url='***')\nfill_input('***', '***' + " + deep + ")"
	if got := maskTyped(code); got != want {
		t.Errorf("maskTyped of code too deep to parse = %q, want %q", got, want)
	}
}

// A helper's name starts a typing region only after a character that is no letter, digit or underscore; a command name needs none
func TestTypingMatchesNeedAWordBoundary(t *testing.T) {
	code := "éfill_input(x); _type_text(y); fill_input (z); press_key\t(k); cdp('Input.insertText'); xdispatchKeyEvent"
	var got []string
	for _, m := range typingMatches(code) {
		got = append(got, code[m[0]:m[1]])
	}
	want := []string{"fill_input (", "press_key\t(", "insertText", "dispatchKeyEvent"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("typingMatches = %q, want %q", got, want)
	}
}

// .value = starts a masked literal after the space that follows it, Python's Unicode space included, and a comparison never does
func TestValueAssignsSkipComparisons(t *testing.T) {
	text := "a.value == 'x'; b.value === 'y'; c.value  =  'z'; d.value='w'; e.value\xc2\xa0=\xe3\x80\x80'v'"
	var got []string
	for _, end := range valueAssigns(text) {
		got = append(got, text[end:end+3])
	}
	if strings.Join(got, "|") != "'z'|'w'|'v'" {
		t.Errorf("valueAssigns found %q", got)
	}
}

// A literal's prefix, quote and end, read as the parser ends a line and as backslash escapes skip a character
func TestLiteralEnd(t *testing.T) {
	for _, c := range []struct {
		code          string
		prefix, quote string
		end           int
	}{
		{"rb'x' + 1", "rb", "'", 5},
		{`f"a"`, "f", `"`, 4},
		{"'''a\nb'''", "", "'''", 9},
		{"'a\nb'", "", "", 2},
		{"'a\rb'", "", "", 2},
		{`\'x\' rest`, "", `\'`, 5},
		{`'a\'b'`, "", "'", 6},
		{`'abc\`, "", "", 5},
		{"`tpl` x", "", "`", 5},
	} {
		prefix, quote, end, ok := literalEnd(c.code, 0)
		if !ok || prefix != c.prefix || quote != c.quote || end != c.end {
			t.Errorf("literalEnd(%q) = %q, %q, %d, %v; want %q, %q, %d", c.code, prefix, quote, end, ok, c.prefix, c.quote, c.end)
		}
	}
	for _, code := range []string{"fx'a'", "x = 1", "frb'a'"} {
		if _, _, _, ok := literalEnd(code, 0); ok {
			t.Errorf("literalEnd(%q) found a literal", code)
		}
	}
}

// The arguments shown for browser_exec carry the masked code with secret shapes redacted too, keep the other arguments, and leave the
// arguments the handler gets as written; arguments without code text show as given
func TestShownExec(t *testing.T) {
	cfg := config.New(t.TempDir())
	const token = "ghp_ABCDEFGHIJ1234567890"
	code := "fill_input('#p', 'Hunter2Correct!')\nprint('" + token + "')"
	args := map[string]any{"code": code, "timeout_s": 30}
	shown := shownExec(cfg, args)
	got, _ := shown["code"].(string)
	if strings.Contains(got, typedPassword) || strings.Contains(got, token) || !strings.Contains(got, "fill_input('#p', '***')") {
		t.Errorf("shownExec code = %q", got)
	}
	if shown["timeout_s"] != 30 {
		t.Errorf("shownExec lost timeout_s: %v", shown["timeout_s"])
	}
	if args["code"] != code {
		t.Errorf("shownExec changed the arguments: %q", args["code"])
	}
	odd := map[string]any{"code": 5}
	if kept := shownExec(cfg, odd); len(kept) != 1 || kept["code"] != 5 {
		t.Errorf("shownExec of code that is no text = %v", kept)
	}
	if kept := shownExec(nil, nil); kept != nil {
		t.Errorf("shownExec of no arguments = %v", kept)
	}
}

// The params shown for a browser command mask what it puts into a page as browser_exec code masks the same command: the text of inserted
// text and of an IME composition, the text, key and key codes of a key event that types a character, the literal script sets an input's
// value to or inserts, and each value handed to a function whose script sets an input's value. A key event naming a key that types no
// character keeps its key and codes, everything else reads as written, and the params given stay as they were
func TestTypedParams(t *testing.T) {
	for _, c := range []struct {
		method       string
		params, want map[string]any
	}{
		{"Input.insertText", map[string]any{"text": typedPassword}, map[string]any{"text": "***"}},
		{"Input.imeSetComposition", map[string]any{"text": typedPassword, "selectionStart": 0.0, "selectionEnd": 15.0},
			map[string]any{"text": "***", "selectionStart": 0.0, "selectionEnd": 15.0}},
		{"Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "H", "code": "KeyH", "windowsVirtualKeyCode": 72.0,
			"unmodifiedText": "h", "text": "H"}, map[string]any{"type": "keyDown", "key": "***", "code": "***", "windowsVirtualKeyCode": "***",
			"unmodifiedText": "***", "text": "***"}},
		{"Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13.0, "text": "\r"},
			map[string]any{"type": "keyDown", "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13.0, "text": "***"}},
		{"Input.dispatchKeyEvent", map[string]any{"type": "char", "key": 72.0}, map[string]any{"type": "char", "key": "***"}},
		{"Runtime.evaluate", map[string]any{"expression": "document.querySelector('#p').value = '" + typedPassword + "'", "returnByValue": true},
			map[string]any{"expression": "document.querySelector('#p').value = '***'", "returnByValue": true}},
		{"Runtime.evaluate", map[string]any{"expression": "document.execCommand('insertText', false, `" + typedPassword + "`)"},
			map[string]any{"expression": "document.execCommand('insertText', false, `***`)"}},
		{"Runtime.evaluate", map[string]any{"expression": "document.querySelector('#u').value == 'admin'"},
			map[string]any{"expression": "document.querySelector('#u').value == 'admin'"}},
		{"Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": "window.onload = () => { el.value = '" + typedPassword + "' }"},
			map[string]any{"source": "window.onload = () => { el.value = '***' }"}},
		{"Runtime.callFunctionOn", map[string]any{"functionDeclaration": "function(v) { this.value = v }", "objectId": "1.2.3",
			"arguments": []any{map[string]any{"value": typedPassword}, map[string]any{"objectId": "4.5.6"}, typedPassword}},
			map[string]any{"functionDeclaration": "function(v) { this.value = v }", "objectId": "1.2.3",
				"arguments": []any{map[string]any{"value": "***"}, map[string]any{"objectId": "4.5.6"}, "***"}}},
		{"Runtime.callFunctionOn", map[string]any{"functionDeclaration": "function(v) { return v.length }",
			"arguments": []any{map[string]any{"value": "kept"}}},
			map[string]any{"functionDeclaration": "function(v) { return v.length }", "arguments": []any{map[string]any{"value": "kept"}}}},
		{"Page.navigate", map[string]any{"url": "https://example.com/login"}, map[string]any{"url": "https://example.com/login"}},
	} {
		before := fmt.Sprint(c.params)
		if got := typedParams(c.method, c.params); !reflect.DeepEqual(got, c.want) {
			t.Errorf("typedParams(%s, %v) = %v, want %v", c.method, c.params, got, c.want)
		}
		if after := fmt.Sprint(c.params); after != before {
			t.Errorf("typedParams changed the params of %s: %s", c.method, after)
		}
	}
}

// The arguments shown for browser_cdp carry the masked params with secret shapes redacted too and keep the other arguments, while the
// arguments the handler gets stay as written; arguments whose params are no object show as given
func TestShownCDP(t *testing.T) {
	cfg := config.New(t.TempDir())
	args := map[string]any{"method": "Input.insertText", "params": map[string]any{"text": typedPassword}, "timeout": 30.0}
	shown := shownCDP(cfg, args)
	if params, _ := shown["params"].(map[string]any); params["text"] != "***" || shown["method"] != "Input.insertText" || shown["timeout"] != 30.0 {
		t.Errorf("shownCDP = %v", shown)
	}
	if params, _ := args["params"].(map[string]any); params["text"] != typedPassword {
		t.Errorf("shownCDP changed the arguments: %v", args)
	}
	const token = "ghp_ABCDEFGHIJ1234567890"
	headers := shownCDP(cfg, map[string]any{"method": "Network.setExtraHTTPHeaders", "params": map[string]any{"headers": map[string]any{"X-Token": token}}})
	if text := fmt.Sprint(headers); strings.Contains(text, token) || !strings.Contains(text, "Network.setExtraHTTPHeaders") {
		t.Errorf("shownCDP of a header carrying a token = %s", text)
	}
	for _, kept := range []map[string]any{{"method": "Target.getTargets"}, {"method": "Runtime.evaluate", "params": "document.title"}} {
		if got := shownCDP(cfg, kept); !reflect.DeepEqual(got, kept) {
			t.Errorf("shownCDP of %v = %v", kept, got)
		}
	}
	if kept := shownCDP(nil, nil); kept != nil {
		t.Errorf("shownCDP of no arguments = %v", kept)
	}
}

// browser_exec and browser_cdp show their calls with what they type into a page masked wherever a call is shown, and the browser tools
// that type nothing show theirs as written
func TestBrowserToolsShowTheirCallsMasked(t *testing.T) {
	cfg := config.New(t.TempDir())
	typing := map[string]string{
		Exec: `{"code": "fill_input('#p', '` + typedPassword + `')"}`,
		CDP:  `{"method": "Input.insertText", "params": {"text": "` + typedPassword + `"}}`,
	}
	for _, def := range (&registrant{}).Tools() {
		written, types := typing[def.Name]
		switch shown := def.ShownArguments(cfg, written); {
		case types && (def.Shown == nil || strings.Contains(shown, typedPassword) || !strings.Contains(shown, "***")):
			t.Errorf("%s shows %s", def.Name, shown)
		case !types && def.Shown != nil:
			t.Errorf("%s, which types nothing, masks its calls", def.Name)
		}
		delete(typing, def.Name)
	}
	if len(typing) > 0 {
		t.Errorf("no tool of the names %v", typing)
	}
}
