package chat

import (
	"testing"
	"time"
)

// Options of the vectors, named as minja's tests name them
var (
	plain     = Options{}
	lstrip    = Options{LStripBlocks: true}
	trim      = Options{TrimBlocks: true}
	lstripTrm = Options{TrimBlocks: true, LStripBlocks: true}
)

// Vectors of minja's tests/test-syntax.cpp (SimpleCases) that its suite also runs against Jinja2 itself, so each expected text is what
// Jinja2 renders, fetched from github.com/google/minja for this package. None of those minja runs only without Jinja2 are here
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

// Every vector renders as Jinja2 renders it: whitespace control, filters, tests, methods, loops, namespaces, slices and Python's
// printing of values. Each failing vector is reported with its number, so one run shows them all
func TestJinjaVectors(t *testing.T) {
	for i, v := range jinjaVectors {
		check(t, "minja", i, v.src, v.opts, v.vars, v.want)
	}
}

// Renders a vector and reports how it differs from what Jinja2 renders, without stopping the test
func check(t *testing.T, suite string, i int, src string, opts Options, vars map[string]any, want string) {
	t.Helper()
	template, err := Parse(src, opts)
	if err != nil {
		t.Errorf("%s vector %d: %q does not parse: %v", suite, i, src, err)
		return
	}
	got, err := template.Render(vars)
	if err != nil {
		t.Errorf("%s vector %d: %q does not render: %v", suite, i, src, err)
		return
	}
	if got != want {
		t.Errorf("%s vector %d: %q with %+v renders %q, want %q", suite, i, src, opts, got, want)
	}
}

// The key-value pairs Jinja2's lstrip tests loop over
var kvs = map[string]any{"kvs": []any{[]any{"a", 1}, []any{"b", 2}}}

// Jinja2's own tests of its lexer's whitespace control and raw blocks, tests/test_lexnparse.py of pallets/jinja (TestLexer, TestSyntax,
// TestLstripBlocks, TestTrimBlocks), fetched for this package: every case of the default delimiters, its expected text as the test
// asserts it. Named by their test, a number after the name for each template of a test with several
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

// Every case of Jinja2's own whitespace and raw tests renders as the test asserts
func TestJinjaWhitespace(t *testing.T) {
	for i, v := range jinjaWhitespace {
		check(t, v.name, i, v.src, v.opts, v.vars, v.want)
	}
}

// A raw block opened with +%} does not parse, as test_raw_no_trim_lstrip expects TemplateSyntaxError of it
func TestRawOpenedWithPlus(t *testing.T) {
	if _, err := Parse("{{x}}{% raw +%}\n\n  {% endraw +%}\n\n{{ y }}", lstrip); err == nil {
		t.Error("a raw block opened with +%} parses, but Jinja2 refuses it")
	}
}

// A conversation is handed to a template as transformers' apply_chat_template hands it: the messages, the generation prompt, the
// special tokens by name, the tools when there are some, and the time strftime_now tells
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
		t.Errorf("the conversation renders %q, want %q", got, want)
	}
}

// raise_exception stops a template with the message it gives, as transformers defines it for chat templates
func TestRaiseException(t *testing.T) {
	template, err := Parse("{% if messages | length == 0 %}{{ raise_exception('No messages.') }}{% endif %}ok", HuggingFace)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := template.Render(map[string]any{"messages": []any{}}); err == nil {
		t.Error("raise_exception did not stop the template")
	}
	if got, err := template.Render(map[string]any{"messages": []any{"x"}}); err != nil || got != "ok" {
		t.Errorf("the template renders %q, %v", got, err)
	}
}

// Jinja2's own cases of its case filters and tests, tests/test_filters.py and tests/test_tests.py of pallets/jinja: its title cuts words at
// -, whitespace and brackets, and its lower and upper tests read str() of the value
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

// CPython's own assertions of its str case methods on characters beyond ASCII, Lib/test/test_str.py of python/cpython (test_lower,
// test_upper, test_capitalize, test_title, test_swapcase, test_casefold, test_islower, test_isupper, test_istitle): the special
// casings, the final sigma and its case-ignorable neighbours, characters beyond the BMP, Other_Lowercase and Other_Uppercase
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

// CPython's assertions of islower, isupper and istitle beyond ASCII, from the same tests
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
