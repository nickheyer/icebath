package chat

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// clock is the fixed time strftime_now reads in these tests.
func clock() time.Time { return time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC) }

// Whitespace option presets matching minja's test suite.
var (
	plain     = Options{}
	lstrip    = Options{LStripBlocks: true}
	trim      = Options{TrimBlocks: true}
	lstripTrm = Options{TrimBlocks: true, LStripBlocks: true}
)

// Test vectors from minja's tests/test-syntax.cpp (SimpleCases) validated against Jinja2.
var jinjaVectors = []struct {
	opts      Options
	src, want string
	vars      map[string]any
}{
	{plain, "{{ ' a '.strip() }}", "a", nil},
	{plain, "{{ ' a '.lstrip() }}", "a ", nil},
	{plain, "{{ ' a '.rstrip() }}", " a", nil},
	{plain, "{{ 'abcXYZabc'.strip('ac') }}", "bcXYZab", nil},
	{plain, "{{ 'a b'.split(' ') | tojson }}", `["a", "b"]`, nil},
	{plain, "{{ 'ok'.capitalize() }}", "Ok", nil},
	{plain, "{{ 'abcXYZabcXYZabc'.replace('bc', 'oui') }}", "aouiXYZaouiXYZaoui", nil},
	{plain, "{{ 'abcXYZabcXYZabc'.replace('abc', 'ok', 2) }}", "okXYZokXYZabc", nil},
	{plain, "{{ 'abcXYZabcXYZabc'.replace('def', 'ok') }}", "abcXYZabcXYZabc", nil},
	{plain, "{{ 'hello world'.upper() }}", "HELLO WORLD", nil},
	{plain, "{{ 'MiXeD'.upper() }}", "MIXED", nil},
	{plain, "{{ ''.upper() }}", "", nil},
	{plain, "{{ 'HELLO WORLD'.lower() }}", "hello world", nil},
	{plain, "{{ 'MiXeD'.lower() }}", "mixed", nil},
	{plain, "{# Hey\nHo #}{#- Multiline...\nComments! -#}{{ 'ok' }}{# yo #}", "ok", nil},
	{lstripTrm, "  {% set _ = 1 %}    {% set _ = 2 %}b", "    b", nil},
	{lstripTrm, "{%- if True %}        {% set _ = x %}{%- endif %}{{ 1 }}", "        1", nil},
	{lstrip, "    {% if True %}\n    {% endif %}", "\n", nil},
	{lstripTrm, "    {% if True %}\n    {% endif %}", "", nil},
	{trim, "    {% if True %}\n    {% endif %}", "        ", nil},
	{plain, "  {% set _ = 1 %}    ", "      ", nil},
	{lstrip, "  {% set _ = 1 %}    ", "    ", nil},
	{trim, "  {% set _ = 1 %}    ", "      ", nil},
	{lstripTrm, "  {% set _ = 1 %}    ", "    ", nil},
	{plain, "  \n    {% set _ = 1 %}        \n                ", "  \n            \n                ", nil},
	{lstrip, "  \n    {% set _ = 1 %}        \n                ", "  \n        \n                ", nil},
	{trim, "  \n    {% set _ = 1 %}        \n                ", "  \n            \n                ", nil},
	{lstripTrm, "  \n    {% set _ = 1 %}        \n                ", "  \n        \n                ", nil},
	{plain, "{% set _ = 1 %}\n  ", "\n  ", nil},
	{lstrip, "{% set _ = 1 %}\n  ", "\n  ", nil},
	{trim, "{% set _ = 1 %}\n  ", "  ", nil},
	{lstripTrm, "{% set _ = 1 %}\n  ", "  ", nil},
	{plain, "{{ range(*[2,4]) | list }}", "[2, 3]", nil},
	{plain, "{% for i in [true, false, 10, -10, 10.1, -10.1, None, 'a', '2', {}, [1]] %}{{ i | int }}, {% endfor %}",
		"1, 0, 10, -10, 10, -10, 0, 0, 2, 0, 0, ", nil},
	{plain, "{% filter trim %} abc {% endfilter %}", "abc", nil},
	{plain, "{{ [1] + [2, 3] }}", "[1, 2, 3]", nil},
	{plain, "{{ 'AbC' | lower }}", "abc", nil},
	{plain, "{{ 'me' | upper }}", "ME", nil},
	{plain, "{{ foo | default('the default') }}{{ 1 | default('nope') }}", "the default1", nil},
	{plain, "{{ '' | default('the default', true) }}{{ 1 | default('nope', true) }}", "the default1", nil},
	{plain, "{% set txt = 'a\\nb\\n' %}{{ txt | indent(2) }}|{{ txt | indent(2, first=true) }}", "a\n  b\n|  a\n  b\n", nil},
	{plain, "  {{- 'a' -}}{{ '  ' }}{{- 'b' -}}  ", "a  b", nil},
	{plain, `{{ "abcd"[1:-1] }}`, "bc", nil},
	{plain, "{{ [0, 1, 2, 3][1:-1] }}", "[1, 2]", nil},
	{plain, `{{ "123456789" | length }}`, "9", nil},
	{plain, "    {%- if True %}{%- endif %}{{ '        ' }}{%- for x in [] %}foo{% endfor %}end", "        end", nil},
	{plain, "{% set ns = namespace(is_first=false, nottool=false, and_or=true, delme='') %}{{ ns.is_first }}", "False", nil},
	{plain, "{{ {} is mapping }},{{ '' is mapping }}", "True,False", nil},
	{plain, "{{ {} is iterable }},{{ '' is iterable }}", "True,True", nil},
	{plain, `{% for x in ["a", "b"] %}{{ x }},{% endfor %}`, "a,b,", nil},
	{plain, `{% for x in {"a": 1, "b": 2} %}{{ x }},{% endfor %}`, "a,b,", nil},
	{plain, `{% for x in "ab" %}{{ x }},{% endfor %}`, "a,b,", nil},
	{plain, "{{ 'foo bar'.title() }}", "Foo Bar", nil},
	{plain, "{{ 1 | safe }}", "1", nil},
	{plain, "{{ 'abc'.startswith('ab') }},{{ ''.startswith('a') }}", "True,False", nil},
	{plain, "{{ 'abc'.endswith('bc') }},{{ ''.endswith('a') }}", "True,False", nil},
	{plain, `{{ none | selectattr("foo", "equalto", "bar") | list }}`, "[]", nil},
	{plain, `{{ 'a' in {"a": 1} }},{{ 'a' in {} }}`, "True,False", nil},
	{plain, `{{ 'a' in ["a"] }},{{ 'a' in [] }}`, "True,False", nil},
	{plain, "{{ 'a' in 'abc' }},{{ 'd' in 'abc' }}", "True,False", nil},
	{plain, "{{ 'a' not in 'abc' }},{{ 'd' not in 'abc' }}", "False,True", nil},
	{plain, "{{ ['a', 'b', 'c', 'a'] | select('in', ['a']) | list }}", "['a', 'a']", nil},
	{plain, "{{ {'a': 1, 'b': 2}.keys() | list }},{{ {}.keys() | list }}", "['a', 'b'],[]", nil},
	{plain, `{{ [{"a": 1}, {"a": 2}, {}] | selectattr("a", "equalto", 1) | list }}`, "[{'a': 1}]", nil},
	{plain, `{{ [{"a": 1}, {"a": 2}, {}] | rejectattr("a", "equalto", 1) | list }}`, "[{'a': 2}, {}]", nil},
	{plain, `{{ [{"a": 1}, {"a": 2}] | map(attribute="a") | list }}`, "[1, 2]", nil},
	{plain, `{{ ["", "a"] | map("length") | list }}`, "[0, 1]", nil},
	{plain, "{{ range(3) | last }}", "2", nil},
	{plain, "{% set foo = true %}{{ foo is defined }}", "True", nil},
	{plain, "{% set foo = true %}{{ not foo is defined }}", "False", nil},
	{plain, "{% set foo = true %}{{ foo is true }}", "True", nil},
	{plain, "{% set foo = true %}{{ foo is false }}", "False", nil},
	{plain, "{% set foo = false %}{{ foo is not true }}", "True", nil},
	{plain, "{% set foo = false %}{{ foo is not false }}", "False", nil},
	{plain, `{{ {"a": "b"} | tojson }}`, `{"a": "b"}`, nil},
	{plain, `{{ {"a": "b"} }}`, "{'a': 'b'}", nil},
	{trim, "\n  {% if true %}Hello{% endif %}  \n...\n\n", "\n  Hello  \n...\n", nil},
	{plain, "\n  {% if true %}Hello{% endif %}  \n...\n\n", "\n  Hello  \n...\n", nil},
	{lstrip, "\n  {% if true %}Hello{% endif %}  \n...\n\n", "\nHello  \n...\n", nil},
	{lstripTrm, "\n  {% if true %}Hello{% endif %}  \n...\n\n", "\nHello  \n...\n", nil},
	{plain, "{%- set separator = joiner(' | ') -%}\n            {%- for item in [\"a\", \"b\", \"c\"] %}{{ separator() }}{{ item }}{% endfor -%}",
		"a | b | c", nil},
	{plain, "a\nb\n", "a\nb", nil},
	{trim, "  {{- ' a\n'}}", " a\n", nil},
	{plain, "\n            {%- for x in range(3) -%}\n                {%- if loop.first -%}\n                    but first, mojitos!\n" +
		"                {%- endif -%}\n                {{ loop.index }}{{ \",\" if not loop.last -}}\n            {%- endfor -%}\n        ",
		"but first, mojitos!1,2,3", nil},
	{plain, "{{ 'a' + [] | length | string + 'b' }}", "a0b", nil},
	{plain, "{{ [1, 2, 3] | join(', ') + '...' }}", "1, 2, 3...", nil},
	{plain, "{{ 'Tools: ' + [1, 2, 3] | reject('equalto', 2) | join(', ') + '...' }}", "Tools: 1, 3...", nil},
	{plain, "{{ 'Tools: ' + [1, 2, 3] | select('equalto', 2) | join(', ') + '...' }}", "Tools: 2...", nil},
	{plain, "{{ [1, 2, 3] | join(', ') }}", "1, 2, 3", nil},
	{plain, "{% for i in range(3) %}{{i}},{% endfor %}", "0,1,2,", nil},
	{plain, "{% set foo %}Hello {{ 'there' }}{% endset %}{{ 1 ~ foo ~ 2 }}", "1Hello there2", nil},
	{plain, "{{ [1, False, 2, '3', 1, '3', False] | unique | list }}", "[1, False, 2, '3']", nil},
	{plain, "{{ range(5) | length % 2 }}", "1", nil},
	{plain, "{{ range(5) | length % 2 == 1 }},{{ [] | length > 0 }}", "True,False", nil},
	{plain, "{{ messages[0]['role'] != 'system' }}", "False", map[string]any{"messages": []any{map[string]any{"role": "system"}}}},
	{plain, "\n            {%- for x, y in [(\"a\", \"b\"), (\"c\", \"d\")] -%}\n                {{- x }},{{ y -}};\n            {%- endfor -%}\n        ",
		"a,b;c,d;", nil},
	{plain, "{{ 1 is not string }}", "True", nil},
	{plain, "{{ 'ab' * 3 }}", "ababab", nil},
	{plain, "{{ [1, 2, 3][-1] }}", "3", nil},
	{plain, "{%- for i in range(0) -%}NAH{% else %}OK{% endfor %}", "OK", nil},
	{plain, "\n            {%- for i in range(5) -%}\n                ({{ i }}, {{ loop.cycle('odd', 'even') }}),\n            {%- endfor -%}\n        ",
		"(0, odd),(1, even),(2, odd),(3, even),(4, odd),", nil},
}

// TestJinjaVectors verifies rendering against minja/Jinja2 reference vectors.
func TestJinjaVectors(t *testing.T) {
	for i, v := range jinjaVectors {
		check(t, "minja", i, v.src, v.opts, v.vars, v.want)
	}
}

// check parses and renders src, reporting any mismatch against want.
func check(t *testing.T, suite string, i int, src string, opts Options, vars map[string]any, want string) {
	t.Helper()
	template, err := Parse(src, opts)
	if err != nil {
		t.Errorf("%s vector %d: %q failed to parse: %v", suite, i, src, err)
		return
	}
	got, err := template.render(vars, clock)
	if err != nil {
		t.Errorf("%s vector %d: %q failed to render: %v", suite, i, src, err)
		return
	}
	if got != want {
		t.Errorf("%s vector %d: %q with %+v rendered %q, want %q", suite, i, src, opts, got, want)
	}
}

// Key-value pairs used by Jinja2 lstrip tests.
var kvs = map[string]any{"kvs": []any{[]any{"a", 1}, []any{"b", 2}}}

// Jinja2 lexer whitespace control and raw block vectors from pallets/jinja tests/test_lexnparse.py.
var jinjaWhitespace = []struct {
	name      string
	opts      Options
	src, want string
	vars      map[string]any
}{
	{"test_raw1", plain, "{% raw %}foo{% endraw %}|{%raw%}{{ bar }}|{% baz %}{%       endraw    %}", "foo|{{ bar }}|{% baz %}", nil},
	{"test_raw2", plain, "1  {%- raw -%}   2   {%- endraw -%}   3", "123", nil},
	{"test_raw3", lstripTrm, "bar\n{% raw %}\n  {{baz}}2 spaces\n{% endraw %}\nfoo", "bar\n\n  {{baz}}2 spaces\nfoo",
		map[string]any{"baz": "test"}},
	{"test_raw4", lstrip, "bar\n{%- raw -%}\n\n  \n  2 spaces\n space{%- endraw -%}\nfoo", "bar2 spaces\n spacefoo", nil},
	{"TestSyntax.test_raw2", plain, "{% raw %}{{ FOO }} and {% BAR %}{% endraw %}", "{{ FOO }} and {% BAR %}", nil},
	{"test_normalizing", plain, "1\n2\r\n3\n4\n", "1\n2\n3\n4", nil},
	{"test_trailing_newline 1", plain, "", "", nil},
	{"test_trailing_newline 2", plain, "no\nnewline", "no\nnewline", nil},
	{"test_trailing_newline 3", plain, "with\nnewline\n", "with\nnewline", nil},
	{"test_trailing_newline 4", plain, "with\nseveral\n\n\n", "with\nseveral\n\n", nil},
	{"test_trailing_newline 5", Options{KeepTrailingNewline: true}, "", "", nil},
	{"test_trailing_newline 6", Options{KeepTrailingNewline: true}, "no\nnewline", "no\nnewline", nil},
	{"test_trailing_newline 7", Options{KeepTrailingNewline: true}, "with\nnewline\n", "with\nnewline\n", nil},
	{"test_trailing_newline 8", Options{KeepTrailingNewline: true}, "with\nseveral\n\n\n", "with\nseveral\n\n\n", nil},
	{"TestParser.test_balancing", plain, "{{{'foo':'bar'}.foo}}", "bar", nil},
	{"test_lstrip", lstrip, "    {% if True %}\n    {% endif %}", "\n", nil},
	{"test_lstrip_trim", lstripTrm, "    {% if True %}\n    {% endif %}", "", nil},
	{"test_no_lstrip", lstrip, "    {%+ if True %}\n    {%+ endif %}", "    \n    ", nil},
	{"test_lstrip_blocks_false_with_no_lstrip 1", plain, "    {% if True %}\n    {% endif %}", "    \n    ", nil},
	{"test_lstrip_blocks_false_with_no_lstrip 2", plain, "    {%+ if True %}\n    {%+ endif %}", "    \n    ", nil},
	{"test_lstrip_endline", lstrip, "    hello{% if True %}\n    goodbye{% endif %}", "    hello\n    goodbye", nil},
	{"test_lstrip_inline", lstrip, "    {% if True %}hello    {% endif %}", "hello    ", nil},
	{"test_lstrip_nested", lstrip, "    {% if True %}a {% if True %}b {% endif %}c {% endif %}", "a b c ", nil},
	{"test_lstrip_left_chars", lstrip, "    abc {% if True %}\n        hello{% endif %}", "    abc \n        hello", nil},
	{"test_lstrip_embeded_strings", lstrip, `    {% set x = " {% str %} " %}{{ x }}`, " {% str %} ", nil},
	{"test_lstrip_preserve_leading_newlines", lstrip, "\n\n\n{% set hello = 1 %}", "\n\n\n", nil},
	{"test_lstrip_comment", lstrip, "    {# if True #}\nhello\n    {#endif#}", "\nhello\n", nil},
	{"test_lstrip_blocks_outside_with_new_line", lstrip,
		"  {% if kvs %}(\n   {% for k, v in kvs %}{{ k }}={{ v }} {% endfor %}\n  ){% endif %}", "(\na=1 b=2 \n  )", kvs},
	{"test_lstrip_trim_blocks_outside_with_new_line", lstripTrm,
		"  {% if kvs %}(\n   {% for k, v in kvs %}{{ k }}={{ v }} {% endfor %}\n  ){% endif %}", "(\na=1 b=2   )", kvs},
	{"test_lstrip_blocks_inside_with_new_line", lstrip,
		"  ({% if kvs %}\n   {% for k, v in kvs %}{{ k }}={{ v }} {% endfor %}\n  {% endif %})", "  (\na=1 b=2 \n)", kvs},
	{"test_lstrip_trim_blocks_inside_with_new_line", lstripTrm,
		"  ({% if kvs %}\n   {% for k, v in kvs %}{{ k }}={{ v }} {% endfor %}\n  {% endif %})", "  (a=1 b=2 )", kvs},
	{"test_lstrip_blocks_without_new_line", lstrip,
		"  {% if kvs %}   {% for k, v in kvs %}{{ k }}={{ v }} {% endfor %}  {% endif %}", "   a=1 b=2   ", kvs},
	{"test_lstrip_trim_blocks_without_new_line", lstripTrm,
		"  {% if kvs %}   {% for k, v in kvs %}{{ k }}={{ v }} {% endfor %}  {% endif %}", "   a=1 b=2   ", kvs},
	{"test_lstrip_blocks_consume_after_without_new_line", lstrip,
		"  {% if kvs -%}   {% for k, v in kvs %}{{ k }}={{ v }} {% endfor -%}  {% endif -%}", "a=1 b=2 ", kvs},
	{"test_lstrip_trim_blocks_consume_before_without_new_line", plain,
		"  {%- if kvs %}   {%- for k, v in kvs %}{{ k }}={{ v }} {% endfor -%}  {%- endif %}", "a=1 b=2 ", kvs},
	{"test_lstrip_trim_blocks_comment", lstripTrm, " {# 1 space #}\n  {# 2 spaces #}    {# 4 spaces #}", "    ", nil},
	{"test_lstrip_trim_blocks_raw", lstripTrm, "{{x}}\n{%- raw %} {% endraw -%}\n{{ y }}", "1 2", map[string]any{"x": 1, "y": 2}},
	{"test_trim", trim, "    {% if True %}\n    {% endif %}", "        ", nil},
	{"test_no_trim", trim, "    {% if True +%}\n    {% endif %}", "    \n    ", nil},
	{"test_no_trim_outer", trim, "{% if True %}X{% endif +%}\nmore things", "X\nmore things", nil},
	{"test_lstrip_no_trim", lstripTrm, "    {% if True +%}\n    {% endif %}", "\n", nil},
	{"test_trim_blocks_false_with_no_trim 1", plain, "    {% if True %}\n    {% endif %}", "    \n    ", nil},
	{"test_trim_blocks_false_with_no_trim 2", plain, "    {% if True +%}\n    {% endif %}", "    \n    ", nil},
	{"test_trim_blocks_false_with_no_trim 3", plain, "    {# comment #}\n    ", "    \n    ", nil},
	{"test_trim_blocks_false_with_no_trim 4", plain, "    {# comment +#}\n    ", "    \n    ", nil},
	{"test_trim_blocks_false_with_no_trim 5", plain, "    {% raw %}{% endraw %}\n    ", "    \n    ", nil},
	{"test_trim_blocks_false_with_no_trim 6", plain, "    {% raw %}{% endraw +%}\n    ", "    \n    ", nil},
	{"test_trim_nested", lstripTrm, "    {% if True %}\na {% if True %}\nb {% endif %}\nc {% endif %}", "a b c ", nil},
	{"test_no_trim_nested", lstripTrm, "    {% if True +%}\na {% if True +%}\nb {% endif +%}\nc {% endif %}", "\na \nb \nc ", nil},
	{"test_comment_trim", lstripTrm, "    {# comment #}\n\n  ", "\n  ", nil},
	{"test_comment_no_trim", lstripTrm, "    {# comment +#}\n\n  ", "\n\n  ", nil},
	{"test_multiple_comment_trim_lstrip", lstripTrm, "   {# comment #}\n\n{# comment2 #}\n   \n{# comment3 #}\n\n ", "\n   \n\n ", nil},
	{"test_multiple_comment_no_trim_lstrip", lstripTrm, "   {# comment +#}\n\n{# comment2 +#}\n   \n{# comment3 +#}\n\n ",
		"\n\n\n   \n\n\n ", nil},
	{"test_raw_trim_lstrip", lstripTrm, "{{x}}{% raw %}\n\n    {% endraw %}\n\n{{ y }}", "1\n\n\n2", map[string]any{"x": 1, "y": 2}},
	{"test_raw_no_trim_lstrip", lstrip, "{{x}}{% raw %}\n\n      {% endraw +%}\n\n{{ y }}", "1\n\n\n\n2", map[string]any{"x": 1, "y": 2}},
}

// TestJinjaWhitespace verifies whitespace control and raw block vectors.
func TestJinjaWhitespace(t *testing.T) {
	for i, v := range jinjaWhitespace {
		check(t, v.name, i, v.src, v.opts, v.vars, v.want)
	}
}

// TestRawOpenedWithPlus verifies that {% raw +%} is rejected, matching Jinja2's TemplateSyntaxError.
func TestRawOpenedWithPlus(t *testing.T) {
	if _, err := Parse("{{x}}{% raw +%}\n\n  {% endraw +%}\n\n{{ y }}", lstrip); err == nil {
		t.Error("expected parse error for raw block opened with +%}")
	}
}

// TestConversation verifies Conversation rendering with messages, tools, generation prompt, special tokens, and strftime_now.
func TestConversation(t *testing.T) {
	source := "{{ bos_token }}{% for m in messages %}<|{{ m.role }}|>{{ m.content }}{% endfor %}" +
		"{% if tools %}<|tools|>{{ tools | map(attribute='function') | map(attribute='name') | join(',') }}{% endif %}" +
		"{% if add_generation_prompt %}<|assistant|>{% endif %}{{ strftime_now('%Y-%m-%d') }}"
	template, err := Parse(source, HuggingFace)
	if err != nil {
		t.Fatal(err)
	}
	got, err := template.Conversation(Conversation{
		Messages:            []map[string]any{{"role": "system", "content": "Be brief."}, {"role": "user", "content": "Hi"}},
		Tools:               []map[string]any{{"type": "function", "function": map[string]any{"name": "read"}}},
		AddGenerationPrompt: true,
		Tokens:              map[string]string{"bos_token": "<s>"},
		Now:                 time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := "<s><|system|>Be brief.<|user|>Hi<|tools|>read<|assistant|>2026-12-01"; got != want {
		t.Errorf("rendered %q, want %q", got, want)
	}
}

// TestRaiseException verifies that raise_exception aborts template rendering with its error message.
func TestRaiseException(t *testing.T) {
	template, err := Parse("{% if messages | length == 0 %}{{ raise_exception('No messages.') }}{% endif %}ok", HuggingFace)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := template.render(map[string]any{"messages": []any{}}, clock); err == nil {
		t.Error("raise_exception did not abort template rendering")
	}
	if got, err := template.render(map[string]any{"messages": []any{"x"}}, clock); err != nil || got != "ok" {
		t.Errorf("rendered %q, err %v", got, err)
	}
}

// Jinja2 case filter and test vectors from pallets/jinja tests/test_filters.py and tests/test_tests.py.
var jinjaCase = []struct{ name, src, want string }{
	{"test_capitalize", `{{ "foo bar"|capitalize }}`, "Foo bar"},
	{"test_title 1", `{{ "foo bar"|title }}`, "Foo Bar"},
	{"test_title 2", `{{ "foo's bar"|title }}`, "Foo's Bar"},
	{"test_title 3", `{{ "foo   bar"|title }}`, "Foo   Bar"},
	{"test_title 4", `{{ "f bar f"|title }}`, "F Bar F"},
	{"test_title 5", `{{ "foo-bar"|title }}`, "Foo-Bar"},
	{"test_title 6", "{{ \"foo\tbar\"|title }}", "Foo\tBar"},
	{"test_title 7", "{{ \"FOO\tBAR\"|title }}", "Foo\tBar"},
	{"test_title 8", `{{ "foo (bar)"|title }}`, "Foo (Bar)"},
	{"test_title 9", `{{ "foo {bar}"|title }}`, "Foo {Bar}"},
	{"test_title 10", `{{ "foo [bar]"|title }}`, "Foo [Bar]"},
	{"test_title 11", `{{ "foo <bar>"|title }}`, "Foo <Bar>"},
	{"test_lower", `{{ "FOO"|lower }}`, "foo"},
	{"test_upper", `{{ "foo"|upper }}`, "FOO"},
	{"test_tests.test_lower", `{{ "foo" is lower }}|{{ "FOO" is lower }}`, "True|False"},
	{"test_tests.test_upper", `{{ "FOO" is upper }}|{{ "foo" is upper }}`, "True|False"},
}

func TestJinjaCase(t *testing.T) {
	for i, v := range jinjaCase {
		check(t, v.name, i, v.src, plain, nil, v.want)
	}
}

// CPython non-ASCII str case method vectors from python/cpython Lib/test/test_str.py.
var pythonCase = []struct {
	name, in, want string
	f              func(string) string
}{
	{"lower", "\U00010427", "\U0001044F", pyLower},
	{"lower", "\U00010427\U00010427", "\U0001044F\U0001044F", pyLower},
	{"lower", "\U00010427\U0001044F", "\U0001044F\U0001044F", pyLower},
	{"lower", "X\U00010427x\U0001044F", "x\U0001044Fx\U0001044F", pyLower},
	{"lower", "ﬁ", "ﬁ", pyLower},
	{"lower", "İ", "i̇", pyLower},
	{"lower", "Σ", "σ", pyLower},
	{"lower", "ͅΣ", "ͅσ", pyLower},
	{"lower", "AͅΣ", "aͅς", pyLower},
	{"lower", "AͅΣa", "aͅσa", pyLower},
	{"lower", "AΣͅ", "aςͅ", pyLower},
	{"lower", "Σͅ ", "σͅ ", pyLower},
	{"lower", "\U0008fffe", "\U0008fffe", pyLower},
	{"lower", "ⅷ", "ⅷ", pyLower},
	{"casefold", "hello", "hello", pyCasefold},
	{"casefold", "hELlo", "hello", pyCasefold},
	{"casefold", "ß", "ss", pyCasefold},
	{"casefold", "ﬁ", "fi", pyCasefold},
	{"casefold", "Σ", "σ", pyCasefold},
	{"casefold", "AͅΣ", "aισ", pyCasefold},
	{"casefold", "µ", "μ", pyCasefold},
	{"upper", "\U0001044F", "\U00010427", pyUpper},
	{"upper", "\U0001044F\U0001044F", "\U00010427\U00010427", pyUpper},
	{"upper", "\U00010427\U0001044F", "\U00010427\U00010427", pyUpper},
	{"upper", "X\U00010427x\U0001044F", "X\U00010427X\U00010427", pyUpper},
	{"upper", "ﬁ", "FI", pyUpper},
	{"upper", "İ", "İ", pyUpper},
	{"upper", "Σ", "Σ", pyUpper},
	{"upper", "ß", "SS", pyUpper},
	{"upper", "ῒ", "Ϊ̀", pyUpper},
	{"upper", "\U0008fffe", "\U0008fffe", pyUpper},
	{"upper", "ⅷ", "Ⅷ", pyUpper},
	{"capitalize", "\U0001044F", "\U00010427", pyCapitalize},
	{"capitalize", "\U0001044F\U0001044F", "\U00010427\U0001044F", pyCapitalize},
	{"capitalize", "\U00010427\U0001044F", "\U00010427\U0001044F", pyCapitalize},
	{"capitalize", "\U0001044F\U00010427", "\U00010427\U0001044F", pyCapitalize},
	{"capitalize", "X\U00010427x\U0001044F", "X\U0001044Fx\U0001044F", pyCapitalize},
	{"capitalize", "hİ", "Hi̇", pyCapitalize},
	{"capitalize", "ῒİ", "Ϊ̀i̇", pyCapitalize},
	{"capitalize", "ﬁnnish", "Finnish", pyCapitalize},
	{"capitalize", "AͅΣ", "Aͅς", pyCapitalize},
	{"title", "\U0001044F", "\U00010427", pyTitle},
	{"title", "\U0001044F\U0001044F", "\U00010427\U0001044F", pyTitle},
	{"title", "\U0001044F\U0001044F \U0001044F\U0001044F", "\U00010427\U0001044F \U00010427\U0001044F", pyTitle},
	{"title", "\U00010427\U0001044F \U00010427\U0001044F", "\U00010427\U0001044F \U00010427\U0001044F", pyTitle},
	{"title", "\U0001044F\U00010427 \U0001044F\U00010427", "\U00010427\U0001044F \U00010427\U0001044F", pyTitle},
	{"title", "X\U00010427x\U0001044F X\U00010427x\U0001044F", "X\U0001044Fx\U0001044F X\U0001044Fx\U0001044F", pyTitle},
	{"title", "ﬁNNISH", "Finnish", pyTitle},
	{"title", "AΣ ᾡxy", "Aς ᾩxy", pyTitle},
	{"title", "AΣA", "Aσa", pyTitle},
	{"swapcase", "\U0001044F", "\U00010427", pySwapcase},
	{"swapcase", "\U00010427", "\U0001044F", pySwapcase},
	{"swapcase", "\U0001044F\U0001044F", "\U00010427\U00010427", pySwapcase},
	{"swapcase", "\U00010427\U0001044F", "\U0001044F\U00010427", pySwapcase},
	{"swapcase", "\U0001044F\U00010427", "\U00010427\U0001044F", pySwapcase},
	{"swapcase", "X\U00010427x\U0001044F", "x\U0001044FX\U00010427", pySwapcase},
	{"swapcase", "ﬁ", "FI", pySwapcase},
	{"swapcase", "İ", "i̇", pySwapcase},
	{"swapcase", "Σ", "σ", pySwapcase},
	{"swapcase", "ͅΣ", "Ισ", pySwapcase},
	{"swapcase", "AͅΣ", "aΙς", pySwapcase},
	{"swapcase", "AͅΣa", "aΙσA", pySwapcase},
	{"swapcase", "AΣͅ", "aςΙ", pySwapcase},
	{"swapcase", "Σͅ ", "σΙ ", pySwapcase},
	{"swapcase", "ß", "SS", pySwapcase},
	{"swapcase", "ῒ", "Ϊ̀", pySwapcase},
}

// CPython non-ASCII islower, isupper, and istitle vectors.
var pythonCaseTests = []struct {
	name string
	in   string
	want bool
	f    func(string) bool
}{
	{"islower", "ῼ", false, pyIsLower},
	{"islower", "Ⅷ", false, pyIsLower},
	{"islower", "ⅷ", true, pyIsLower},
	{"islower", "\U00010401", false, pyIsLower},
	{"islower", "\U00010427", false, pyIsLower},
	{"islower", "\U00010429", true, pyIsLower},
	{"islower", "\U0001044E", true, pyIsLower},
	{"islower", "\U0001F40D", false, pyIsLower},
	{"islower", "\U0001F46F", false, pyIsLower},
	{"isupper", "ῼ", false, pyIsUpper},
	{"isupper", "Ⅷ", true, pyIsUpper},
	{"isupper", "ⅷ", false, pyIsUpper},
	{"isupper", "\U00010401", true, pyIsUpper},
	{"isupper", "\U00010427", true, pyIsUpper},
	{"isupper", "\U00010429", false, pyIsUpper},
	{"isupper", "\U0001044E", false, pyIsUpper},
	{"isupper", "\U0001F40D", false, pyIsUpper},
	{"isupper", "\U0001F46F", false, pyIsUpper},
	{"istitle", "ῼ", true, pyIsTitle},
	{"istitle", "Greek ῼitlecases ...", true, pyIsTitle},
	{"istitle", "\U00010401\U00010429", true, pyIsTitle},
	{"istitle", "\U00010427\U0001044E", true, pyIsTitle},
	{"istitle", "\U00010429", false, pyIsTitle},
	{"istitle", "\U0001044E", false, pyIsTitle},
	{"istitle", "\U0001F40D", false, pyIsTitle},
	{"istitle", "\U0001F46F", false, pyIsTitle},
}

func TestPythonCase(t *testing.T) {
	for i, v := range pythonCase {
		if got := v.f(v.in); got != v.want {
			t.Errorf("case %d: %q.%s() is %q, want %q", i, v.in, v.name, got, v.want)
		}
	}
	for i, v := range pythonCaseTests {
		if got := v.f(v.in); got != v.want {
			t.Errorf("test %d: %q.%s() is %v, want %v", i, v.in, v.name, got, v.want)
		}
	}
}

func TestTemplateRenderLimits(t *testing.T) {
	limitCases := []struct {
		name string
		src  string
	}{
		{
			name: "recursive loop bomb",
			src:  `{% for x in [1] recursive %}{{ loop([1]) }}{% endfor %}`,
		},
		{
			name: "self-recursive macro",
			src:  `{% macro m() %}{{ m() }}{% endmacro %}{{ m() }}`,
		},
		{
			name: "tilde concatenation doubling",
			src:  `{% set ns = namespace(s='x') %}{% for i in range(40) %}{% set ns.s = ns.s ~ ns.s %}{% endfor %}`,
		},
		{
			name: "plus concatenation doubling",
			src:  `{% set ns = namespace(s='x') %}{% for i in range(40) %}{% set ns.s = ns.s + ns.s %}{% endfor %}`,
		},
		{
			name: "list extend doubling",
			src:  `{% set a = [1] %}{% for i in range(40) %}{% do a.extend(a) %}{% endfor %}`,
		},
		{
			name: "list plus doubling",
			src:  `{% set ns = namespace(a=[1]) %}{% for i in range(40) %}{% set ns.a = ns.a + ns.a %}{% endfor %}`,
		},
		{
			name: "append past maxListItems",
			src:  `{% set a = [] %}{% for i in range(2000) %}{% for j in range(1000) %}{% do a.append(1) %}{% endfor %}{% endfor %}`,
		},
		{
			name: "nested ranges",
			src:  `{% for i in range(100000) %}{% for j in range(100000) %}{% endfor %}{% endfor %}`,
		},
		{
			name: "long expression chain",
			src:  `{{ 1` + strings.Repeat(` + 1`, 100000) + ` }}`,
		},
		{
			name: "direct output cap",
			src:  `{% set s = 'x' * 1000000 %}{% for i in range(100) %}{{ s }}{% endfor %}`,
		},
		{
			name: "captured set block output cap",
			src:  `{% set s = 'x' * 1000000 %}{% set x %}{% for i in range(100) %}{{ s }}{% endfor %}{% endset %}`,
		},
		{
			name: "memory allocation cap",
			src:  `{% set l = [] %}{% set s = 'x' * 1000000 %}{% for i in range(1000) %}{% do l.append(s ~ i) %}{% endfor %}`,
		},
		{
			name: "shared structure repr blow-up",
			src:  `{% set ns = namespace(a=[1]) %}{% for i in range(60) %}{% set ns.a = [ns.a, ns.a] %}{% endfor %}{{ ns.a }}`,
		},
		{
			name: "shared structure tojson blow-up",
			src:  `{% set ns = namespace(a=[1]) %}{% for i in range(60) %}{% set ns.a = [ns.a, ns.a] %}{% endfor %}{{ ns.a|tojson }}`,
		},
		{
			name: "shared structure equality blow-up",
			src:  `{% set ns = namespace(a=[1], b=[1]) %}{% for i in range(60) %}{% set ns.a = [ns.a, ns.a] %}{% set ns.b = [ns.b, ns.b] %}{% endfor %}{{ ns.a == ns.b }}`,
		},
		{
			name: "shared structure ordering blow-up",
			src:  `{% set ns = namespace(a=[1], b=[1]) %}{% for i in range(60) %}{% set ns.a = [ns.a, ns.a] %}{% set ns.b = [ns.b, ns.b] %}{% endfor %}{{ ns.a < ns.b }}`,
		},
		{
			name: "replace filter blow-up",
			src:  `{{ ('a' * 1000000)|replace('a', 'b' * 1000000) }}`,
		},
		{
			name: "replace method blow-up",
			src:  `{{ ('a' * 1000000).replace('a', 'b' * 1000000) }}`,
		},
		{
			name: "join filter blow-up",
			src:  `{{ range(100000)|join('x' * 1000000) }}`,
		},
		{
			name: "iterating over giant string",
			src:  `{% for c in 'x' * 2000000 %}{% endfor %}`,
		},
	}
	for _, tc := range limitCases {
		t.Run(tc.name, func(t *testing.T) {
			tmpl, err := Parse(tc.src, HuggingFace)
			if err != nil {
				t.Fatalf("Parse() error = %v", err)
			}
			if _, err := tmpl.render(nil, clock); !errors.Is(err, ErrLimit) {
				t.Fatalf("render()error = %v, want errors.Is(_, ErrLimit)", err)
			}
		})
	}
}

func TestTemplateParseLimits(t *testing.T) {
	parseLimitCases := []struct {
		name string
		src  string
	}{
		{name: "100000 not operators", src: "{{ " + strings.Repeat("not ", 100000) + "x }}"},
		{name: "1000 nested parens", src: "{{ " + strings.Repeat("(", 1000) + "1" + strings.Repeat(")", 1000) + " }}"},
		{name: "1000 nested if blocks", src: strings.Repeat("{% if x %}", 1000) + strings.Repeat("{% endif %}", 1000)},
		{name: "2 MiB source", src: strings.Repeat("a", 2<<20)},
	}
	for _, tc := range parseLimitCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse(tc.src, HuggingFace); !errors.Is(err, ErrLimit) {
				t.Fatalf("Parse() error = %v, want errors.Is(_, ErrLimit)", err)
			}
		})
	}

	t.Run("100000 adjacent string literals parse linearly", func(t *testing.T) {
		src := "{{ " + strings.Repeat("'a'", 100000) + " }}"
		tmpl, err := Parse(src, HuggingFace)
		if err != nil {
			t.Fatalf("Parse() error = %v", err)
		}
		got, err := tmpl.render(nil, clock)
		if err != nil {
			t.Fatalf("render()error = %v", err)
		}
		if len(got) != 100000 || got != strings.Repeat("a", 100000) {
			t.Fatalf("render()len = %d, want 100000 'a's", len(got))
		}
	})
}

func TestSelfReferentialAndFaultCases(t *testing.T) {
	renderCases := []struct {
		name string
		src  string
		want string
	}{
		{name: "self-append list repr", src: `{% set a = [] %}{% do a.append(a) %}{{ a }}`, want: `[[...]]`},
		{name: "self-update dict repr", src: `{% set d = {} %}{% do d.update({'k': d}) %}{{ d }}`, want: `{'k': {...}}`},
		{name: "self-referencing namespace repr", src: `{% set ns = namespace() %}{% set ns.s = ns %}{{ ns }}`, want: `<Namespace {'s': <Namespace {...}>}>`},
		{name: "loop context repr", src: `{% for x in [1] %}{{ loop }}{% endfor %}`, want: `<LoopContext 1/1>`},
		{name: "callable equality", src: `{{ range == range }}`, want: `False`},
		{name: "loop changed", src: `{% for x in [1,1,2] %}{{ loop.changed(x) }} {% endfor %}`, want: `True False True `},
	}
	for _, tc := range renderCases {
		t.Run(tc.name, func(t *testing.T) {
			tmpl, err := Parse(tc.src, HuggingFace)
			if err != nil {
				t.Fatalf("Parse() error = %v", err)
			}
			got, err := tmpl.render(nil, clock)
			if err != nil {
				t.Fatalf("render()error = %v", err)
			}
			if got != tc.want {
				t.Fatalf("render()= %q, want %q", got, tc.want)
			}
		})
	}

	errCases := []struct {
		name string
		src  string
		want string
	}{
		{name: "circular tojson", src: `{% set a = [] %}{% do a.append(a) %}{{ a|tojson }}`, want: "chat: circular reference detected"},
		{name: "function as dict key", src: `{{ {range: 1} }}`, want: "chat: a function cannot be a dict key"},
	}
	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			tmpl, err := Parse(tc.src, HuggingFace)
			if err != nil {
				t.Fatalf("Parse() error = %v", err)
			}
			_, err = tmpl.render(nil, clock)
			if err == nil || err.Error() != tc.want {
				t.Fatalf("render()error = %v, want %q", err, tc.want)
			}
			if errors.Is(err, ErrLimit) {
				t.Fatalf("render()error %v unexpectedly wrapped ErrLimit", err)
			}
		})
	}
}

func TestRecursiveLoopFieldsMatchJinja(t *testing.T) {
	src := `{% for x in [{'k': 'a', 'c': [{'k': 'a1', 'c': []}]}, {'k': 'b', 'c': []}] recursive %}` +
		`{{ x.k }}:{{ loop.index }}/{{ loop.index0 }}/{{ loop.revindex }}/{{ loop.revindex0 }}/` +
		`{{ loop.first }}/{{ loop.last }}/{{ loop.length }}/{{ loop.depth }}/{{ loop.depth0 }}/` +
		`{{ loop.previtem.k if loop.previtem is defined else '-' }}/` +
		`{{ loop.nextitem.k if loop.nextitem is defined else '-' }}/` +
		`{{ loop.cycle('odd', 'even') }};` +
		`{% if x.c %}{{ loop(x.c) }}{% endif %}` +
		`{% endfor %}`
	tmpl, err := Parse(src, HuggingFace)
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	got, err := tmpl.render(nil, clock)
	if err != nil {
		t.Fatalf("render()error = %v", err)
	}
	want := "a:1/0/2/1/True/False/2/1/0/-/b/odd;a1:1/0/1/0/True/True/1/2/1/-/-/odd;b:2/1/1/0/False/True/2/1/0/a/-/even;"
	if got != want {
		t.Fatalf("render()= %q, want %q", got, want)
	}
}

func TestRenderTimeLimit(t *testing.T) {
	tmpl, err := Parse(`{% for i in range(1000) %}{% endfor %}`, HuggingFace)
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}
	runWithExpiredDeadline := func() (err error) {
		defer func() {
			if failed := failure(recover()); failed != nil {
				err = failed
			}
		}()
		r := &renderer{
			budget: &budget{deadline: time.Now().Add(-time.Second)},
			scopes: []map[string]any{{}},
			out:    []*strings.Builder{{}},
			now:    time.Now,
		}
		r.globals = r.builtins()
		return r.run(tmpl.nodes)
	}
	err = runWithExpiredDeadline()
	want := "chat: template evaluation exceeded its time limit"
	if err == nil || err.Error() != want || !errors.Is(err, ErrLimit) {
		t.Fatalf("expired deadline error = %v, want %q wrapping ErrLimit", err, want)
	}
}
