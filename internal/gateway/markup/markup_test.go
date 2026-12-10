package markup

import "testing"

func TestRender(t *testing.T) {
	for _, c := range []struct {
		name     string
		dialect  Dialect
		markdown string
		want     string
	}{
		{"html marks", HTML, "**bold** and *italic* with `a<b` and ~~gone~~", "<b>bold</b> and <i>italic</i> with <code>a&lt;b</code> and <s>gone</s>"},
		{"html escapes text", HTML, "1 < 2 & 3 > 2", "1 &lt; 2 &amp; 3 &gt; 2"},
		{"html link", HTML, "see [the *docs*](https://example.com/a_b_c)", `see <a href="https://example.com/a_b_c">the <i>docs</i></a>`},
		{"html fence", HTML, "```go\nx := a < b\n```", "<pre><code class=\"language-go\">x := a &lt; b</code></pre>"},
		{"html heading and bullets", HTML, "## Title\n- one\n* two", "<b>Title</b>\n• one\n• two"},
		{"html quote", HTML, "> a\n> b\nc", "<blockquote>a\nb</blockquote>\nc"},
		{"snake case kept", HTML, "call some_func_name now", "call some_func_name now"},
		{"bare address kept", HTML, "at https://x.io/a_b_c*d* ok", "at https://x.io/a_b_c*d* ok"},
		{"escaped star", HTML, `2 \* 3 * 4`, "2 * 3 * 4"},
		{"unclosed marks", HTML, "a ** b and `c", "a ** b and `c"},
		{"slack", Slack, "**b** _i_ [t](https://e.x) <tag>", "*b* _i_ <https://e.x|t> &lt;tag&gt;"},
		{"stars", Stars, "# Head\n**b** *i* ~~s~~ [t](https://e.x)", "*Head*\n*b* _i_ ~s~ t (https://e.x)"},
		{"plain", Plain, "## Head\n**b** *i* `c` [t](https://e.x) [https://e.x](https://e.x)", "Head\nb i c t (https://e.x) https://e.x"},
		{"plain fence", Plain, "```\ncode **here**\n```", "code **here**"},
		{"table as code", Plain, "| a | bb |\n|---|---|\n| ccc | d |", "a    bb\n---  --\nccc  d"},
		{"table kept", Dialect{Tables: true}, "| a | b |\n|---|---|\n| c | d |", "| a | b |\n|---|---|\n| c | d |"},
		{"tableless keeps marks", Tableless, "**b** `c`\n\n| a |\n|---|\n| b |", "**b** `c`\n\n```\na\n-\nb\n```"},
		{"bold italic", HTML, "***both***", "<b><i>both</i></b>"},
		{"unclosed fence continues to end", HTML, "```\nx", "<pre>x</pre>"},
	} {
		if got := Render(c.markdown, c.dialect); got != c.want {
			t.Errorf("%s: Render(%q) = %q, want %q", c.name, c.markdown, got, c.want)
		}
	}
}

func TestUTF16(t *testing.T) {
	if got := UTF16("a😀b"); got != 4 {
		t.Errorf("UTF16 = %d, want 4", got)
	}
}
