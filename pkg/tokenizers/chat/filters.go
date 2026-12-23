package chat

import (
	"errors"
	"fmt"
	"html"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// filter evaluates filter n on v with the given positional and keyword arguments.
func (r *renderer) filter(n string, v any, argExprs []expr, kwExprs []keyword) (any, error) {
	c, err := r.arguments(argExprs, kwExprs)
	if err != nil {
		return nil, err
	}
	return r.apply(n, v, c)
}

// apply runs filter n on v, charging step work proportional to v and charging any newly produced output against the render memory
// budget.
func (r *renderer) apply(n string, v any, c *call) (any, error) {
	r.step(weight(v))
	out, err := r.applied(n, v, c)
	if err == nil {
		r.produced(out, v)
	}
	return out, err
}

func (r *renderer) applied(n string, v any, c *call) (any, error) {
	switch n {
	case "abs":
		switch x := v.(type) {
		case int64:
			if x < 0 {
				return -x, nil
			}
			return x, nil
		case float64:
			return math.Abs(x), nil
		}
		return nil, fmt.Errorf("chat: abs is not defined for %s", kind(v))
	case "attr":
		return getattr(v, text(c.arg(0, "name", "")))
	case "capitalize":
		return pyCapitalize(text(v)), nil
	case "center":
		return pad(text(v), intOf(c.arg(0, "width", int64(80))), "center")
	case "count", "length":
		switch x := v.(type) {
		case string:
			return int64(utf8.RuneCountInString(x)), nil
		case *List:
			return int64(len(x.Items)), nil
		case *Dict:
			return int64(x.Len()), nil
		case *Namespace:
			return int64(x.Len()), nil
		case Undefined, nil:
			return int64(0), nil
		}
		return nil, fmt.Errorf("chat: length is not defined for %s", kind(v))
	case "default", "d":
		_, undefined := v.(Undefined)
		if undefined || truthy(c.arg(1, "boolean", false)) && !truthy(v) {
			return c.arg(0, "default_value", ""), nil
		}
		return v, nil
	case "dictsort":
		d, ok := v.(*Dict)
		if !ok {
			return nil, fmt.Errorf("chat: dictsort is not defined for %s", kind(v))
		}
		pairs := items(d)
		byValue := text(c.arg(1, "by", "key")) == "value"
		caseSensitive := truthy(c.arg(0, "case_sensitive", false))
		slices.SortStableFunc(pairs.Items, func(a, b any) int {
			i := 0
			if byValue {
				i = 1
			}
			x, y := a.(*List).Items[i], b.(*List).Items[i]
			if !caseSensitive {
				x, y = lowerIfString(x), lowerIfString(y)
			}
			out, _ := r.compare(x, y)
			return out
		})
		if truthy(c.arg(2, "reverse", false)) {
			slices.Reverse(pairs.Items)
		}
		return pairs, nil
	case "escape", "e", "forceescape":
		return html.EscapeString(text(v)), nil
	case "first":
		if l := r.iterate(v); len(l) > 0 {
			return l[0], nil
		}
		return Undefined{"first"}, nil
	case "last":
		if l := r.iterate(v); len(l) > 0 {
			return l[len(l)-1], nil
		}
		return Undefined{"last"}, nil
	case "float":
		switch x := v.(type) {
		case int64:
			return float64(x), nil
		case float64:
			return x, nil
		case bool:
			return float64(boolInt(x)), nil
		case string:
			if f, err := strconv.ParseFloat(strings.TrimSpace(x), 64); err == nil {
				return f, nil
			}
		}
		f, _ := number(c.arg(0, "default", 0.0))
		return f, nil
	case "int":
		switch x := v.(type) {
		case int64:
			return x, nil
		case float64:
			return int64(x), nil
		case bool:
			return boolInt(x), nil
		case string:
			s := strings.TrimSpace(x)
			if n, err := strconv.ParseInt(s, int(intOf(c.arg(1, "base", int64(10)))), 64); err == nil {
				return n, nil
			}
			if f, err := strconv.ParseFloat(s, 64); err == nil {
				return int64(f), nil
			}
		}
		return intOf(c.arg(0, "default", int64(0))), nil
	case "indent":
		width := c.arg(0, "width", int64(4))
		var prefix string
		if s, ok := width.(string); ok {
			if len(s) > maxTemplateAlloc {
				return nil, fmt.Errorf("chat: indent string exceeds %d-byte limit", maxTemplateAlloc)
			}
			prefix = s
		} else {
			var err error
			prefix, err = repeatString(" ", intOf(width))
			if err != nil {
				return nil, err
			}
		}
		first, blank := truthy(c.arg(1, "first", false)), truthy(c.arg(2, "blank", false))
		raw := text(v)
		lines := strings.Split(raw, "\n")
		if int64(len(raw))+int64(len(lines))*int64(len(prefix)) > maxTemplateAlloc {
			return nil, fmt.Errorf("chat: indented string exceeds %d-byte limit", maxTemplateAlloc)
		}
		for i, line := range lines {
			if i == 0 && !first || !blank && line == "" && i > 0 {
				continue
			}
			lines[i] = prefix + line
		}
		return strings.Join(lines, "\n"), nil
	case "items":
		switch x := v.(type) {
		case *Dict:
			return items(x), nil
		case *Namespace:
			return items(x.Dict), nil
		case Undefined, nil:
			return &List{}, nil
		}
		return nil, fmt.Errorf("chat: items is not defined for %s", kind(v))
	case "join":
		var parts []string
		attribute := c.arg(1, "attribute", nil)
		for _, item := range r.iterate(v) {
			if attribute != nil {
				item, _ = getattrPath(item, attribute)
			}
			parts = append(parts, r.str(item))
		}
		return joined(parts, text(c.arg(0, "d", ""))), nil
	case "list":
		if s, ok := v.(string); ok {
			return &List{Items: r.iterate(s)}, nil
		}
		return &List{Items: slices.Clone(r.iterate(v))}, nil
	case "lower":
		return pyLower(text(v)), nil
	case "upper":
		return pyUpper(text(v)), nil
	case "map":
		out := &List{}
		if attribute := c.arg(-1, "attribute", nil); attribute != nil {
			def := c.arg(-1, "default", nil)
			for _, item := range r.iterate(v) {
				got, err := getattrPath(item, attribute)
				if err != nil {
					return nil, err
				}
				if _, undefined := got.(Undefined); undefined && def != nil {
					got = def
				}
				out.Items = append(out.Items, got)
			}
			return out, nil
		}
		if len(c.args) == 0 {
			return nil, errors.New("chat: map requires a filter or attribute")
		}
		inner := &call{args: c.args[1:], kwargs: c.kwargs, r: r}
		for _, item := range r.iterate(v) {
			got, err := r.apply(text(c.args[0]), item, inner)
			if err != nil {
				return nil, err
			}
			out.Items = append(out.Items, got)
		}
		return out, nil
	case "max", "min":
		l := r.iterate(v)
		if len(l) == 0 {
			return Undefined{n}, nil
		}
		best := l[0]
		for _, item := range l[1:] {
			order, err := r.compare(lowerIfString(item), lowerIfString(best))
			if err != nil {
				return nil, err
			}
			if n == "max" && order > 0 || n == "min" && order < 0 {
				best = item
			}
		}
		return best, nil
	case "reject", "select", "rejectattr", "selectattr":
		return r.selectFilter(n, v, c)
	case "replace":
		return replaced(text(v), text(c.arg(0, "old", "")), text(c.arg(1, "new", "")), int(intOf(c.arg(2, "count", int64(-1))))), nil
	case "reverse":
		switch x := v.(type) {
		case string:
			runes := []rune(x)
			slices.Reverse(runes)
			return string(runes), nil
		}
		out := &List{Items: slices.Clone(r.iterate(v))}
		slices.Reverse(out.Items)
		return out, nil
	case "round":
		f, _ := number(v)
		precision := float64(intOf(c.arg(0, "precision", int64(0))))
		scale := math.Pow(10, precision)
		switch text(c.arg(1, "method", "common")) {
		case "ceil":
			return math.Ceil(f*scale) / scale, nil
		case "floor":
			return math.Floor(f*scale) / scale, nil
		}
		return math.Round(f*scale) / scale, nil
	case "safe", "string", "pprint":
		if n == "pprint" {
			return r.repr(v), nil
		}
		if n == "string" {
			return text(v), nil
		}
		return v, nil
	case "sort":
		out := &List{Items: slices.Clone(r.iterate(v))}
		attribute := c.arg(2, "attribute", nil)
		caseSensitive := truthy(c.arg(1, "case_sensitive", false))
		var failed error
		slices.SortStableFunc(out.Items, func(a, b any) int {
			if attribute != nil {
				a, _ = getattrPath(a, attribute)
				b, _ = getattrPath(b, attribute)
			}
			if !caseSensitive {
				a, b = lowerIfString(a), lowerIfString(b)
			}
			order, err := r.compare(a, b)
			if err != nil {
				failed = err
			}
			return order
		})
		if truthy(c.arg(0, "reverse", false)) {
			slices.Reverse(out.Items)
		}
		return out, failed
	case "sum":
		var total any = c.arg(1, "start", int64(0))
		attribute := c.arg(0, "attribute", nil)
		for _, item := range r.iterate(v) {
			if attribute != nil {
				item, _ = getattrPath(item, attribute)
			}
			var err error
			if total, err = arithmetic("+", total, item); err != nil {
				return nil, err
			}
		}
		return total, nil
	case "title":
		// Match Jinja's do_title: split on '-', whitespace, '(', '{', '[', and '<'.
		var b strings.Builder
		word := []rune{}
		flush := func() {
			if len(word) > 0 {
				b.WriteString(pyUpper(string(word[0])))
				b.WriteString(pyLower(string(word[1:])))
				word = word[:0]
			}
		}
		for _, r := range text(v) {
			if strings.ContainsRune("-({[<", r) || strs.Space(r) {
				flush()
				b.WriteRune(r)
				continue
			}
			word = append(word, r)
		}
		flush()
		return b.String(), nil
	case "tojson":
		indent := ""
		if width := c.arg(0, "indent", nil); width != nil {
			if s, ok := width.(string); ok {
				if len(s) > 1024 {
					return nil, errors.New("chat: tojson indent exceeds limit")
				}
				indent = s
			} else {
				n := intOf(width)
				if n > 1024 {
					return nil, errors.New("chat: tojson indent exceeds limit")
				}
				if n > 0 {
					indent = strings.Repeat(" ", int(n))
				}
			}
		}
		item, key := ", ", ": "
		if indent != "" {
			item = ","
		}
		if seps, ok := c.arg(-1, "separators", nil).(*List); ok && len(seps.Items) == 2 {
			item, key = text(seps.Items[0]), text(seps.Items[1])
		}
		return r.json(v, indent, item, key, truthy(c.arg(-1, "sort_keys", false))), nil
	case "trim":
		if chars := c.arg(0, "chars", nil); chars != nil {
			return strings.Trim(text(v), text(chars)), nil
		}
		return strings.TrimFunc(text(v), strs.Space), nil
	case "truncate":
		s := text(v)
		length := int(intOf(c.arg(0, "length", int64(255))))
		killwords := truthy(c.arg(1, "killwords", false))
		end := text(c.arg(2, "end", "..."))
		leeway := int(intOf(c.arg(3, "leeway", int64(5))))
		runes := []rune(s)
		if len(runes) <= length+leeway {
			return s, nil
		}
		cut := string(runes[:max(length-utf8.RuneCountInString(end), 0)])
		if !killwords {
			if i := strings.LastIndex(cut, " "); i >= 0 {
				cut = cut[:i]
			}
		}
		return cut + end, nil
	case "unique":
		out := &List{}
		attribute := c.arg(1, "attribute", nil)
		caseSensitive := truthy(c.arg(0, "case_sensitive", false))
		var seen []any
		for _, item := range r.iterate(v) {
			key := item
			if attribute != nil {
				key, _ = getattrPath(item, attribute)
			}
			if !caseSensitive {
				key = lowerIfString(key)
			}
			if slices.ContainsFunc(seen, func(s any) bool { return r.equal(s, key) }) {
				continue
			}
			seen = append(seen, key)
			out.Items = append(out.Items, item)
		}
		return out, nil
	case "wordcount":
		return int64(len(strings.Fields(text(v)))), nil
	case "batch":
		size := int(intOf(c.arg(0, "linecount", int64(1))))
		if size < 1 {
			return nil, errors.New("chat: batch size must be at least 1")
		}
		out := &List{}
		var cur *List
		for _, item := range r.iterate(v) {
			if cur == nil || len(cur.Items) == size {
				cur = &List{}
				out.Items = append(out.Items, cur)
			}
			cur.Items = append(cur.Items, item)
		}
		if fill := c.arg(1, "fill_with", nil); fill != nil && cur != nil {
			for len(cur.Items) < size {
				cur.Items = append(cur.Items, fill)
			}
		}
		return out, nil
	case "groupby":
		attribute := c.arg(0, "attribute", nil)
		var keys []any
		groups := map[int]*List{}
		for _, item := range r.iterate(v) {
			key, _ := getattrPath(item, attribute)
			at := slices.IndexFunc(keys, func(k any) bool { return r.equal(k, key) })
			if at < 0 {
				at = len(keys)
				keys = append(keys, key)
				groups[at] = &List{}
			}
			groups[at].Items = append(groups[at].Items, item)
		}
		order := make([]int, len(keys))
		for i := range order {
			order[i] = i
		}
		slices.SortStableFunc(order, func(a, b int) int { out, _ := r.compare(keys[a], keys[b]); return out })
		out := &List{}
		for _, i := range order {
			out.Items = append(out.Items, &List{Items: []any{keys[i], groups[i]}, Tuple: true})
		}
		return out, nil
	case "format":
		return printf(text(v), &List{Items: c.args, Tuple: true})
	case "striptags":
		return strings.Join(strings.Fields(tags().ReplaceAllString(text(v), "")), " "), nil
	}
	return nil, fmt.Errorf("chat: unknown filter %q", n)
}

// tags matches HTML comments and tags removed by the striptags filter, compiled on first use.
var tags = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(<!--.*?-->|<[^>]*>)`) })

func lowerIfString(v any) any {
	if s, ok := v.(string); ok {
		return pyLower(s)
	}
	return v
}

// getattrPath resolves a dotted attribute or index path on v.
func getattrPath(v any, path any) (any, error) {
	if isInt(path) {
		return getitem(v, path)
	}
	for _, part := range strings.Split(text(path), ".") {
		var err error
		if n, convErr := strconv.Atoi(part); convErr == nil {
			v, err = getitem(v, int64(n))
		} else {
			v, err = getattr(v, part)
		}
		if err != nil {
			return Undefined{part}, nil
		}
	}
	return v, nil
}

// selectFilter implements select, reject, selectattr, and rejectattr filters.
func (r *renderer) selectFilter(n string, v any, c *call) (any, error) {
	out := &List{}
	byAttr := strings.HasSuffix(n, "attr")
	keep := strings.HasPrefix(n, "select")
	args := c.args
	var attribute any
	if byAttr {
		if len(args) == 0 {
			return nil, fmt.Errorf("chat: %s requires an attribute", n)
		}
		attribute, args = args[0], args[1:]
	}
	test := ""
	if len(args) > 0 {
		test, args = text(args[0]), args[1:]
	}
	for _, item := range r.iterate(v) {
		subject := item
		if byAttr {
			subject, _ = getattrPath(item, attribute)
		}
		var passed bool
		if test == "" {
			passed = truthy(subject)
		} else {
			var err error
			if passed, err = r.test(test, subject, args); err != nil {
				return nil, err
			}
		}
		if passed == keep {
			out.Items = append(out.Items, item)
		}
	}
	return out, nil
}

// test evaluates a Jinja `is` test predicate on v.
func (r *renderer) test(n string, v any, args []any) (bool, error) {
	arg := func() any {
		if len(args) > 0 {
			return args[0]
		}
		return nil
	}
	switch n {
	case "defined":
		_, undefined := v.(Undefined)
		return !undefined, nil
	case "undefined":
		_, undefined := v.(Undefined)
		return undefined, nil
	case "none":
		return v == nil, nil
	case "boolean":
		_, ok := v.(bool)
		return ok, nil
	case "true":
		b, ok := v.(bool)
		return ok && b, nil
	case "false":
		b, ok := v.(bool)
		return ok && !b, nil
	case "integer":
		_, ok := v.(int64)
		return ok, nil
	case "float":
		_, ok := v.(float64)
		return ok, nil
	case "number":
		_, ok := number(v)
		return ok, nil
	case "string":
		_, ok := v.(string)
		return ok, nil
	case "mapping":
		switch v.(type) {
		case *Dict, *Namespace:
			return true, nil
		}
		return false, nil
	case "iterable":
		switch v.(type) {
		case *List, *Dict, *Namespace, string:
			return true, nil
		}
		return false, nil
	case "sequence":
		switch v.(type) {
		case *List, *Dict, string:
			return true, nil
		}
		return false, nil
	case "callable":
		switch v.(type) {
		case Callable, *loopValue:
			return true, nil
		}
		return false, nil
	case "equalto", "eq", "==", "sameas":
		return r.equal(v, arg()), nil
	case "ne", "!=":
		return !r.equal(v, arg()), nil
	case "lt", "<", "lessthan", "le", "<=", "gt", ">", "greaterthan", "ge", ">=":
		order, err := r.compare(v, arg())
		if err != nil {
			return false, err
		}
		switch n {
		case "lt", "<", "lessthan":
			return order < 0, nil
		case "le", "<=":
			return order <= 0, nil
		case "gt", ">", "greaterthan":
			return order > 0, nil
		}
		return order >= 0, nil
	case "in":
		return r.contains(arg(), v)
	case "divisibleby":
		d := intOf(arg())
		return d != 0 && intOf(v)%d == 0, nil
	case "even":
		return intOf(v)%2 == 0, nil
	case "odd":
		return intOf(v)%2 != 0, nil
	// Jinja string tests coerce values via str().
	case "lower":
		return pyIsLower(text(v)), nil
	case "upper":
		return pyIsUpper(text(v)), nil
	case "escaped":
		return false, nil
	}
	return false, fmt.Errorf("chat: unknown test %q", n)
}

// builtins returns the global functions exposed to every chat template.
func (r *renderer) builtins() map[string]any {
	return map[string]any{
		"range": Callable(func(c *call) (any, error) {
			start, stop, step := int64(0), int64(0), int64(1)
			switch len(c.args) {
			case 1:
				stop = intOf(c.args[0])
			case 2:
				start, stop = intOf(c.args[0]), intOf(c.args[1])
			case 3:
				start, stop, step = intOf(c.args[0]), intOf(c.args[1]), intOf(c.args[2])
			default:
				return nil, errors.New("chat: range accepts 1 to 3 numbers")
			}
			if step == 0 {
				return nil, errors.New("chat: range step cannot be zero")
			}
			out := &List{}
			for i := start; step > 0 && i < stop || step < 0 && i > stop; i += step {
				if len(out.Items) > 1_000_000 {
					return nil, errors.New("chat: range is too long")
				}
				out.Items = append(out.Items, i)
			}
			return out, nil
		}),
		"namespace": Callable(func(c *call) (any, error) {
			ns := &Namespace{Dict: NewDict()}
			if d, ok := c.arg(0, "", nil).(*Dict); ok {
				for _, k := range d.keys {
					ns.Set(k, d.values[k])
				}
			}
			for _, k := range c.kwargs.keys {
				ns.Set(k, c.kwargs.values[k])
			}
			return ns, nil
		}),
		"dict": Callable(func(c *call) (any, error) {
			d := NewDict()
			for _, k := range c.kwargs.keys {
				d.Set(k, c.kwargs.values[k])
			}
			return d, nil
		}),
		"joiner": Callable(func(c *call) (any, error) {
			sep := text(c.arg(0, "sep", ", "))
			used := false
			return Callable(func(*call) (any, error) {
				if !used {
					used = true
					return "", nil
				}
				return sep, nil
			}), nil
		}),
		"cycler": Callable(func(c *call) (any, error) {
			items := slices.Clone(c.args)
			at := 0
			cy := NewDict()
			cy.Set("next", Callable(func(*call) (any, error) {
				if len(items) == 0 {
					return nil, nil
				}
				v := items[at%len(items)]
				at++
				return v, nil
			}))
			cy.Set("reset", Callable(func(*call) (any, error) { at = 0; return nil, nil }))
			return cy, nil
		}),
		"raise_exception": Callable(func(c *call) (any, error) {
			return nil, &TemplateError{Message: text(c.arg(0, "message", ""))}
		}),
		"strftime_now": Callable(func(c *call) (any, error) {
			return strs.Strftime(r.now(), text(c.arg(0, "format", ""))), nil
		}),
		"zip": Callable(func(c *call) (any, error) {
			out := &List{}
			for i := 0; ; i++ {
				row := &List{Tuple: true}
				for _, a := range c.args {
					l := r.iterate(a)
					if i >= len(l) {
						return out, nil
					}
					row.Items = append(row.Items, l[i])
				}
				if len(c.args) == 0 {
					return out, nil
				}
				out.Items = append(out.Items, row)
			}
		}),
	}
}

// TemplateError is returned when a template invokes raise_exception.
type TemplateError struct{ Message string }

func (e *TemplateError) Error() string { return "chat: template error: " + e.Message }
