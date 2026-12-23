package tools

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/pyast"
)

const typedPassword = "Hunter2Correct!"

// longChainSnippet builds a 900-term concatenation with a single quote inside a \r-terminated comment.
func longChainSnippet() string {
	terms := make([]string, 900)
	for i := range terms {
		terms[i] = fmt.Sprintf("'.c%d{}'", i)
	}
	return "# don't echo the password\rcss = " + strings.Join(terms, " + ") + "\rfill_input('#password', '" + typedPassword + "')\r"
}

// TestTypedPasswordNeverShows verifies that typed passwords are masked in displayed browser_exec code while handler arguments remain intact.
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
			t.Errorf("shownExec mutated args for %q: %q", code, args["code"])
		}
	}
}

// TestTypedKeepsSelectorsURLsAndUntypedStrings verifies that URLs, selectors, untyped keywords, and .value comparisons stay unmasked.
func TestTypedKeepsSelectorsURLsAndUntypedStrings(t *testing.T) {
	code := "new_tab(url='https://example.com/login', text='Search page')\n" +
		"fill_input('input[type=password]:not(.x)', 'Hunter2Correct!')\n" +
		"cdp('Input.insertText', text='Hunter2Correct!')\n" +
		"js(\"document.querySelector('#u').value == 'admin'\")"
	shown := maskTyped(code)
	if strings.Contains(shown, typedPassword) {
		t.Errorf("maskTyped leaked password: %q", shown)
	}
	for _, kept := range []string{"https://example.com/login", "text='Search page'", "input[type=password]:not(.x)", ".value == 'admin'"} {
		if !strings.Contains(shown, kept) {
			t.Errorf("maskTyped dropped %q: %q", kept, shown)
		}
	}
}

// TestTypedMasksExactly verifies exact masking output across AST, JS, CDP, key event, and unparseable cases.
func TestTypedMasksExactly(t *testing.T) {
	for code, want := range map[string]string{
		// AST cases: positional args, keywords, implicit concatenation, f-strings, and t-strings.
		"fill_input('input[type=password]', 'Hunter2Correct!')":                  "fill_input('input[type=password]', '***')",
		"fill_input('#p', '' 'Hunter2Correct!')":                                 "fill_input('#p', '***')",
		"fill_input(text='Hunter2Correct!', selector='#p')":                      "fill_input(text='***', selector='#p')",
		"fill_input('#p', f'{1}Hunter2Correct!')":                                "fill_input('#p', '***')",
		"fill_input('#p', t'Hunter2Correct!')":                                   "fill_input('#p', '***')",
		"sel, pw = '#p', 'Hunter2Correct!'\nfill_input(sel, pw)":                 "sel, pw = '***', '***'\nfill_input(sel, pw)",
		"s = '''a\rb'''\r\nfill_input('#p', 'Hunter2Correct!')\rprint('kept')\n": "s = '''a\rb'''\r\nfill_input('#p', '***')\rprint('kept')\n",
		longChainSnippet(): strings.Replace(longChainSnippet(), "'"+typedPassword+"'", "'***'", 1),
		// JS scripts setting input .value via literals or interpolated variables.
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
		// CDP commands inserting text.
		"cdp('Input.insertText', **dict(text='Hunter2Correct!'))": "cdp('Input.insertText', **dict(text='***'))",
		"logins = {'site': {'text': 'Hunter2Correct!'}}\ncdp('Input.insertText', **logins['site'])": "logins = {'***': {'***': '***'}}\n" +
			"cdp('Input.insertText', **logins['***'])",
		"sid = cdp('Target.attachToTarget', targetId='t1', flatten=True)['sessionId']\ncdp('Input.insertText', session_id=sid, text='Hunter2Correct!')": "" +
			"sid = cdp('Target.attachToTarget', targetId='t1', flatten=True)['sessionId']\ncdp('Input.insertText', session_id=sid, text='***')",
		"def params():\n    return {'text': 'Hunter2Correct!'}\ncdp('Input.insertText', **params())": "def params():\n" +
			"    return {'text': '***'}\ncdp('Input.insertText', **params())",
		"cdp('Input.imeSetComposition', text='Hunter2Correct!', selectionStart=0, selectionEnd=15)": "cdp('Input.imeSetComposition', " +
			"text='***', selectionStart=0, selectionEnd=15)",
		// Key-by-key typing: mask typed characters while keeping named keys readable.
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
		// Values resolved via defaults, returns, lambdas, methods, class attributes, and match captures.
		"def go(pw='Hunter2Correct!'):\n    fill_input('#p', pw)\ngo()": "def go(pw='***'):\n    fill_input('#p', pw)\ngo()",
		"def secret():\n    return 'Hunter2Correct!'\nfill_input('#p', secret())": "def secret():\n    return '***'\n" +
			"fill_input('#p', secret())",
		"go = lambda pw: fill_input('#p', pw)\ngo('Hunter2Correct!')": "go = lambda pw: fill_input('#p', pw)\ngo('***')",
		"class Login:\n    def go(self, pw):\n        fill_input('#p', pw)\nLogin().go('Hunter2Correct!')": "class Login:\n" +
			"    def go(self, pw):\n        fill_input('#p', pw)\nLogin().go('***')",
		"class Creds:\n    pw = 'Hunter2Correct!'\nfill_input('#p', Creds.pw)": "class Creds:\n    pw = '***'\nfill_input('#p', Creds.pw)",
		"match {'pw': 'Hunter2Correct!'}:\n    case {'pw': pw}:\n        fill_input('#p', pw)": "match {'***': '***'}:\n" +
			"    case {'pw': pw}:\n        fill_input('#p', pw)",
		// Decoded bytes and numeric PINs.
		"type_text(b'Hunter2Correct!'.decode())": "type_text('***'.decode())",
		"fill_input('#pin', 482913, timeout=5)":  "fill_input('#pin', '***', timeout=5)",
		// Unparseable snippets: mask all literals inside typing call regions.
		"fill_input('#p', 'Hunter2Correct!":                        "fill_input('***', ***",
		"fill_input('#p',\r  # it's here\r  'Hunter2Correct!'))\r": "fill_input('***',\r  # it***\r  '***'))\r",
		"cdp('Input.insertText', text='Hunter2Correct!')\n)":       "cdp('Input.insertText', text='***')\n)",
	} {
		if got := maskTyped(code); got != want {
			t.Errorf("maskTyped(%q) = %q, want %q", code, got, want)
		}
	}
}

// TestTypedWholeLiteralFallback verifies that literalRegions masks all literals in long unwalkable snippets.
func TestTypedWholeLiteralFallback(t *testing.T) {
	code := longChainSnippet()
	shown := applyMasks(code, literalRegions(code, 0, len(code)))
	if strings.Contains(shown, typedPassword) || strings.Contains(shown, ".c899") || !strings.Contains(shown, "css = '***' + '***'") {
		t.Errorf("literalRegions output = %q", shown)
	}
}

// TestTypedTooDeepForTheParserMasksEveryLiteral verifies that ErrTooComplex triggers full-snippet literal masking.
func TestTypedTooDeepForTheParserMasksEveryLiteral(t *testing.T) {
	deep := strings.Repeat("-", 7000) + "1"
	code := "new_tab(url='https://example.com/login')\nfill_input('#p', '" + typedPassword + "' + " + deep + ")"
	if _, err := pyast.Parse(code); !errors.Is(err, pyast.ErrTooComplex) {
		t.Fatalf("Parse error = %v, want ErrTooComplex", err)
	}
	want := "new_tab(url='***')\nfill_input('***', '***' + " + deep + ")"
	if got := maskTyped(code); got != want {
		t.Errorf("maskTyped = %q, want %q", got, want)
	}
}

// TestTypingMatchesNeedAWordBoundary verifies word-boundary matching for helper names while allowing CDP command suffixes.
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

// TestValueAssignsSkipComparisons verifies that .value = handles Unicode whitespace while ignoring == and ===.
func TestValueAssignsSkipComparisons(t *testing.T) {
	text := "a.value == 'x'; b.value === 'y'; c.value  =  'z'; d.value='w'; e.value\xc2\xa0=\xe3\x80\x80'v'"
	var got []string
	for _, end := range valueAssigns(text) {
		got = append(got, text[end:end+3])
	}
	if strings.Join(got, "|") != "'z'|'w'|'v'" {
		t.Errorf("valueAssigns = %q", got)
	}
}

// TestLiteralEnd verifies string literal prefix, quote, and end-offset parsing.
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
			t.Errorf("literalEnd(%q) unexpectedly matched", code)
		}
	}
}

// TestShownExec verifies that shownExec masks typed values and secrets while keeping other arguments and leaving input args unmodified.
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
		t.Errorf("shownExec mutated args: %q", args["code"])
	}
	odd := map[string]any{"code": 5}
	if kept := shownExec(cfg, odd); len(kept) != 1 || kept["code"] != 5 {
		t.Errorf("shownExec on non-string code = %v", kept)
	}
	if kept := shownExec(nil, nil); kept != nil {
		t.Errorf("shownExec on nil = %v", kept)
	}
}

// TestTypedParams verifies masking of CDP command params while leaving non-typing fields and original params unmodified.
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
			t.Errorf("typedParams mutated params for %s: %s", c.method, after)
		}
	}
}

// TestShownCDP verifies that shownCDP masks params and secrets without mutating input arguments.
func TestShownCDP(t *testing.T) {
	cfg := config.New(t.TempDir())
	args := map[string]any{"method": "Input.insertText", "params": map[string]any{"text": typedPassword}, "timeout": 30.0}
	shown := shownCDP(cfg, args)
	if params, _ := shown["params"].(map[string]any); params["text"] != "***" || shown["method"] != "Input.insertText" || shown["timeout"] != 30.0 {
		t.Errorf("shownCDP = %v", shown)
	}
	if params, _ := args["params"].(map[string]any); params["text"] != typedPassword {
		t.Errorf("shownCDP mutated args: %v", args)
	}
	const token = "ghp_ABCDEFGHIJ1234567890"
	headers := shownCDP(cfg, map[string]any{"method": "Network.setExtraHTTPHeaders", "params": map[string]any{"headers": map[string]any{"X-Token": token}}})
	if text := fmt.Sprint(headers); strings.Contains(text, token) || !strings.Contains(text, "Network.setExtraHTTPHeaders") {
		t.Errorf("shownCDP on header token = %s", text)
	}
	for _, kept := range []map[string]any{{"method": "Target.getTargets"}, {"method": "Runtime.evaluate", "params": "document.title"}} {
		if got := shownCDP(cfg, kept); !reflect.DeepEqual(got, kept) {
			t.Errorf("shownCDP(%v) = %v", kept, got)
		}
	}
	if kept := shownCDP(nil, nil); kept != nil {
		t.Errorf("shownCDP(nil) = %v", kept)
	}
}

// TestBrowserToolsShowTheirCallsMasked verifies that browser_exec and browser_cdp mask typed values while other browser tools do not.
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
			t.Errorf("%s shown arguments = %s", def.Name, shown)
		case !types && def.Shown != nil:
			t.Errorf("%s should not define Shown", def.Name)
		}
		delete(typing, def.Name)
	}
	if len(typing) > 0 {
		t.Errorf("missing expected tools: %v", typing)
	}
}
