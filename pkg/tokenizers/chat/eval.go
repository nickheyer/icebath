package chat

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// loopValue represents the Jinja `loop` variable inside a for block.
type loopValue struct {
	// Items being iterated, current index, and recursive loop depth.
	items []any
	at    int
	depth int
	last  *changedCall
	again func(iterable any) (any, error)
}

// field resolves attribute n on the loop context from its current iteration state.
func (l *loopValue) field(n string) (any, bool) {
	i, size := int64(l.at), int64(len(l.items))
	switch n {
	case "index":
		return i + 1, true
	case "index0":
		return i, true
	case "revindex":
		return size - i, true
	case "revindex0":
		return size - i - 1, true
	case "first":
		return l.at == 0, true
	case "last":
		return l.at == len(l.items)-1, true
	case "length":
		return size, true
	case "depth":
		return int64(l.depth + 1), true
	case "depth0":
		return int64(l.depth), true
	case "previtem":
		if l.at > 0 {
			return l.items[l.at-1], true
		}
		return Undefined{"previtem"}, true
	case "nextitem":
		if l.at+1 < len(l.items) {
			return l.items[l.at+1], true
		}
		return Undefined{"nextitem"}, true
	case "cycle":
		return Callable(func(c *call) (any, error) {
			if len(c.args) == 0 {
				return nil, errors.New("chat: loop.cycle requires at least one argument")
			}
			return c.args[l.at%len(c.args)], nil
		}), true
	case "changed":
		return Callable(func(c *call) (any, error) {
			same := l.last.called && len(l.last.args) == len(c.args)
			for i := 0; same && i < len(c.args); i++ {
				same = c.r.equal(l.last.args[i], c.args[i])
			}
			l.last.called, l.last.args = true, c.args
			return !same, nil
		}), true
	}
	return nil, false
}

// changedCall tracks the last arguments passed to loop.changed across iterations.
type changedCall struct {
	called bool
	args   []any
}

var (
	errBreak    = errors.New("break")
	errContinue = errors.New("continue")
)

// renderer executes parsed template AST nodes and writes output to a stack of string builders.
type renderer struct {
	*budget
	scopes  []map[string]any
	out     []*strings.Builder
	globals map[string]any
	now     func() time.Time
}

// write appends s to the innermost output buffer and counts it toward the render output limit.
func (r *renderer) write(s string) {
	r.writing(len(s))
	r.out[len(r.out)-1].WriteString(s)
}

// capture renders nodes into a temporary buffer for set, filter, call, and macro blocks. Each capture increments nesting depth to
// stop recursive macro cycles.
func (r *renderer) capture(nodes []node) (string, error) {
	return r.captured(func() error { return r.run(nodes) })
}

// captured executes fill into a temporary output buffer and returns the rendered string.
func (r *renderer) captured(fill func() error) (string, error) {
	r.enter()
	r.out = append(r.out, &strings.Builder{})
	err := fill()
	b := r.out[len(r.out)-1]
	r.out = r.out[:len(r.out)-1]
	r.leave()
	text := b.String()
	r.produced(text, nil)
	return text, err
}

func (r *renderer) push(vars map[string]any) { r.scopes = append(r.scopes, vars) }
func (r *renderer) pop()                     { r.scopes = r.scopes[:len(r.scopes)-1] }

func (r *renderer) lookup(n string) (any, bool) {
	for i := len(r.scopes) - 1; i >= 0; i-- {
		if v, ok := r.scopes[i][n]; ok {
			return v, true
		}
	}
	v, ok := r.globals[n]
	return v, ok
}

func (r *renderer) assign(n string, v any) { r.scopes[len(r.scopes)-1][n] = v }

func (r *renderer) run(nodes []node) error {
	for _, n := range nodes {
		if err := r.exec(n); err != nil {
			return err
		}
	}
	return nil
}

func (r *renderer) exec(n node) error {
	r.step(1)
	switch s := n.(type) {
	case textNode:
		r.write(s.s)
	case outputNode:
		v, err := r.eval(s.e)
		if err != nil {
			return err
		}
		r.write(r.str(v))
	case ifNode:
		for i, c := range s.conds {
			v, err := r.eval(c)
			if err != nil {
				return err
			}
			if truthy(v) {
				return r.run(s.bodies[i])
			}
		}
		return r.run(s.els)
	case forNode:
		iterable, err := r.eval(s.iter)
		if err != nil {
			return err
		}
		return r.loop(s, iterable, 0)
	case setNode:
		var v any
		if s.block {
			text, err := r.capture(s.body)
			if err != nil {
				return err
			}
			v = text
		} else {
			var err error
			if v, err = r.eval(s.value); err != nil {
				return err
			}
		}
		if s.attr != nil {
			target, _ := r.lookup(s.names[0])
			switch t := target.(type) {
			case *Namespace:
				t.Set(s.attr.name, v)
			case *Dict:
				t.Set(s.attr.name, v)
			default:
				return fmt.Errorf("chat: cannot set attribute %s on non-namespace %s", s.attr.name, s.names[0])
			}
			return nil
		}
		if len(s.names) == 1 {
			r.assign(s.names[0], v)
			return nil
		}
		items := r.iterate(v)
		if len(items) != len(s.names) {
			return fmt.Errorf("chat: %d values to unpack into %d names", len(items), len(s.names))
		}
		for i, n := range s.names {
			r.assign(n, items[i])
		}
	case macroNode:
		r.assign(s.name, r.macro(s.params, s.body))
	case callBlock:
		caller := r.macro(s.params, s.body)
		fn, err := r.eval(s.call.fn)
		if err != nil {
			return err
		}
		c, err := r.arguments(s.call.args, s.call.kwargs)
		if err != nil {
			return err
		}
		c.caller = caller
		v, err := r.invoke(fn, c)
		if err != nil {
			return err
		}
		r.write(r.str(v))
	case filterBlock:
		text, err := r.capture(s.body)
		if err != nil {
			return err
		}
		var v any = text
		for _, f := range s.filters {
			if v, err = r.filter(f.name, v, f.args, f.kwargs); err != nil {
				return err
			}
		}
		r.write(r.str(v))
	case withNode:
		scope := map[string]any{}
		for i, n := range s.names {
			v, err := r.eval(s.values[i])
			if err != nil {
				return err
			}
			scope[n] = v
		}
		r.push(scope)
		defer r.pop()
		return r.run(s.body)
	case doNode:
		_, err := r.eval(s.e)
		return err
	case breakNode:
		return errBreak
	case continueNode:
		return errContinue
	}
	return nil
}

// loop executes a for statement over iterable, populating the loop context variable.
func (r *renderer) loop(s forNode, iterable any, depth int) error {
	items := r.iterate(iterable)
	if s.filter != nil {
		var kept []any
		for _, item := range items {
			r.step(1)
			r.push(map[string]any{})
			if err := r.bind(s.targets, item); err != nil {
				r.pop()
				return err
			}
			v, err := r.eval(s.filter)
			r.pop()
			if err != nil {
				return err
			}
			if truthy(v) {
				kept = append(kept, item)
			}
		}
		items = kept
	}
	if len(items) == 0 {
		return r.run(s.els)
	}
	last := &changedCall{}
	for i, item := range items {
		r.step(1)
		// Each iteration's loop context counts against the render memory budget because templates can retain it.
		r.alloc(64)
		lv := &loopValue{items: items, at: i, depth: depth, last: last}
		if s.recursive {
			lv.again = func(sub any) (any, error) {
				return r.captured(func() error { return r.loop(s, sub, depth+1) })
			}
		}
		r.push(map[string]any{"loop": lv})
		if err := r.bind(s.targets, item); err != nil {
			r.pop()
			return err
		}
		err := r.run(s.body)
		r.pop()
		if errors.Is(err, errBreak) {
			break
		}
		if err != nil && !errors.Is(err, errContinue) {
			return err
		}
	}
	return nil
}

// bind assigns item to target variable names, unpacking iterables when multiple targets are present.
func (r *renderer) bind(targets []string, item any) error {
	if len(targets) == 1 {
		r.assign(targets[0], item)
		return nil
	}
	parts := r.iterate(item)
	if len(parts) != len(targets) {
		return fmt.Errorf("chat: %d values to unpack into %d names", len(parts), len(targets))
	}
	for i, t := range targets {
		r.assign(t, parts[i])
	}
	return nil
}

// macro returns a Callable closed over the lexical scopes where the macro was defined.
func (r *renderer) macro(params []param, body []node) Callable {
	defined := slices.Clone(r.scopes)
	return func(c *call) (any, error) {
		scope := map[string]any{}
		for i, p := range params {
			switch {
			case i < len(c.args):
				scope[p.name] = c.args[i]
			default:
				if v, ok := c.kwargs.Get(p.name); ok {
					scope[p.name] = v
				} else if p.def != nil {
					v, err := r.eval(p.def)
					if err != nil {
						return nil, err
					}
					scope[p.name] = v
				} else {
					scope[p.name] = Undefined{p.name}
				}
			}
		}
		extra := &List{}
		if len(c.args) > len(params) {
			extra.Items = slices.Clone(c.args[len(params):])
		}
		scope["varargs"] = extra
		if c.caller != nil {
			scope["caller"] = c.caller
		}
		saved := r.scopes
		r.scopes = append(slices.Clone(defined), scope)
		defer func() { r.scopes = saved }()
		return r.capture(body)
	}
}

func (r *renderer) arguments(args []expr, kwargs []keyword) (*call, error) {
	c := &call{kwargs: NewDict(), r: r}
	for _, a := range args {
		if u, ok := a.(unary); ok && u.op == "*" {
			v, err := r.eval(u.x)
			if err != nil {
				return nil, err
			}
			c.args = append(c.args, r.iterate(v)...)
			itemsOf(len(c.args))
			continue
		}
		v, err := r.eval(a)
		if err != nil {
			return nil, err
		}
		c.args = append(c.args, v)
	}
	for _, k := range kwargs {
		v, err := r.eval(k.v)
		if err != nil {
			return nil, err
		}
		c.kwargs.Set(k.name, v)
	}
	return c, nil
}

func (r *renderer) invoke(fn any, c *call) (any, error) {
	switch f := fn.(type) {
	case Callable:
		v, err := f(c)
		if err == nil {
			r.produced(v, nil)
		}
		return v, err
	case *loopValue:
		if f.again == nil || len(c.args) != 1 {
			return nil, errors.New("chat: loop() is only callable with one iterable inside a recursive loop")
		}
		return f.again(c.args[0])
	case Undefined:
		return nil, fmt.Errorf("chat: %s is undefined", f.Name)
	}
	return nil, fmt.Errorf("chat: %s is not callable", kind(fn))
}

// eval evaluates e as one render step, tracking nested expression depth so long operator or suffix chains cannot overflow the stack.
func (r *renderer) eval(e expr) (any, error) {
	r.step(1)
	if r.evals++; r.evals > maxEval {
		return nil, limitError("an expression is nested or chained too deeply")
	}
	v, err := r.evaluate(e)
	r.evals--
	return v, err
}

func (r *renderer) evaluate(e expr) (any, error) {
	switch x := e.(type) {
	case literal:
		return x.v, nil
	case name:
		if v, ok := r.lookup(x.n); ok {
			return v, nil
		}
		return Undefined{x.n}, nil
	case listLit:
		out := &List{Tuple: x.tuple}
		for _, item := range x.items {
			v, err := r.eval(item)
			if err != nil {
				return nil, err
			}
			out.Items = append(out.Items, v)
		}
		r.produced(out, nil)
		return out, nil
	case dictLit:
		d := NewDict()
		for i := range x.keys {
			k, err := r.eval(x.keys[i])
			if err != nil {
				return nil, err
			}
			v, err := r.eval(x.values[i])
			if err != nil {
				return nil, err
			}
			d.Set(k, v)
		}
		r.produced(d, nil)
		return d, nil
	case attr:
		obj, err := r.eval(x.obj)
		if err != nil {
			return nil, err
		}
		return getattr(obj, x.name)
	case index:
		obj, err := r.eval(x.obj)
		if err != nil {
			return nil, err
		}
		key, err := r.eval(x.key)
		if err != nil {
			return nil, err
		}
		return getitem(obj, key)
	case slice:
		obj, err := r.eval(x.obj)
		if err != nil {
			return nil, err
		}
		var parts [3]any
		for i, p := range []expr{x.start, x.stop, x.step} {
			if p != nil {
				if parts[i], err = r.eval(p); err != nil {
					return nil, err
				}
			}
		}
		r.step(weight(obj))
		cut, err := sliceOf(obj, parts[0], parts[1], parts[2])
		if err == nil {
			r.produced(cut, nil)
		}
		return cut, err
	case callExpr:
		fn, err := r.eval(x.fn)
		if err != nil {
			return nil, err
		}
		c, err := r.arguments(x.args, x.kwargs)
		if err != nil {
			return nil, err
		}
		return r.invoke(fn, c)
	case filterExpr:
		v, err := r.eval(x.obj)
		if err != nil {
			return nil, err
		}
		return r.filter(x.name, v, x.args, x.kwargs)
	case testExpr:
		v, err := r.eval(x.obj)
		if err != nil {
			return nil, err
		}
		args := make([]any, len(x.args))
		for i, a := range x.args {
			if args[i], err = r.eval(a); err != nil {
				return nil, err
			}
		}
		ok, err := r.test(x.name, v, args)
		if err != nil {
			return nil, err
		}
		return ok != x.negated, nil
	case unary:
		v, err := r.eval(x.x)
		if err != nil {
			return nil, err
		}
		switch x.op {
		case "not":
			return !truthy(v), nil
		case "-":
			switch n := v.(type) {
			case int64:
				return -n, nil
			case float64:
				return -n, nil
			case bool:
				return -boolInt(n), nil
			}
			return nil, fmt.Errorf("chat: cannot negate %s", kind(v))
		case "+":
			return v, nil
		}
	case binary:
		return r.binary(x)
	case cond:
		t, err := r.eval(x.test)
		if err != nil {
			return nil, err
		}
		if truthy(t) {
			return r.eval(x.yes)
		}
		if x.no == nil {
			return Undefined{"else"}, nil
		}
		return r.eval(x.no)
	}
	return nil, fmt.Errorf("chat: unsupported expression kind")
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// iterate extracts elements from a List, Dict or Namespace keys, or string runes. Key and rune copies are charged to the render
// budget, and strings exceeding maxListItems runes are rejected.
func (r *renderer) iterate(v any) []any {
	switch x := v.(type) {
	case *List:
		return x.Items
	case *Dict:
		r.alloc(16 * int64(x.Len()))
		return x.Keys()
	case *Namespace:
		r.alloc(16 * int64(x.Len()))
		return x.Keys()
	case string:
		n := itemsOf(utf8.RuneCountInString(x))
		r.step(1 + int64(n)>>2)
		r.alloc(16 * int64(n))
		out := make([]any, 0, n)
		for _, c := range x {
			out = append(out, string(c))
		}
		return out
	}
	return nil
}

// number converts numeric values (including bools) to float64.
func number(v any) (float64, bool) {
	switch n := v.(type) {
	case int64:
		return float64(n), true
	case float64:
		return n, true
	case bool:
		return float64(boolInt(n)), true
	}
	return 0, false
}

func isInt(v any) bool {
	switch v.(type) {
	case int64, bool:
		return true
	}
	return false
}

func intOf(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case bool:
		return boolInt(n)
	case float64:
		return int64(n)
	}
	return 0
}

// equal implements Python == equality semantics. A container equals itself without being followed, as in Python, and two containers
// are followed one level of nesting at a time, so a pair that hold themselves ends at the nesting limit. Functions are never equal:
// Go cannot compare them.
func (b *budget) equal(l, r any) bool {
	b.step(1)
	if fl, ok := number(l); ok {
		if fr, ok := number(r); ok {
			return fl == fr
		}
		return false
	}
	switch x := l.(type) {
	case nil:
		return r == nil
	case Undefined:
		_, ok := r.(Undefined)
		return ok
	case string:
		y, ok := r.(string)
		return ok && x == y
	case *List:
		y, ok := r.(*List)
		if !ok || len(x.Items) != len(y.Items) {
			return false
		}
		if x == y {
			return true
		}
		b.enter()
		defer b.leave()
		for i := range x.Items {
			if !b.equal(x.Items[i], y.Items[i]) {
				return false
			}
		}
		return true
	case *Dict:
		y, ok := r.(*Dict)
		if !ok || x.Len() != y.Len() {
			return false
		}
		if x == y {
			return true
		}
		b.enter()
		defer b.leave()
		for _, k := range x.keys {
			w, ok := y.Get(k)
			if !ok || !b.equal(x.values[k], w) {
				return false
			}
		}
		return true
	case Callable:
		return false
	}
	if _, ok := r.(Callable); ok {
		return false
	}
	return l == r
}

// compare orders two values using Python comparison rules, returning -1, 0, or 1.
func (b *budget) compare(l, r any) (int, error) {
	b.step(1)
	if fl, ok := number(l); ok {
		if fr, ok := number(r); ok {
			switch {
			case fl < fr:
				return -1, nil
			case fl > fr:
				return 1, nil
			}
			return 0, nil
		}
	}
	if sl, ok := l.(string); ok {
		if sr, ok := r.(string); ok {
			return strings.Compare(sl, sr), nil
		}
	}
	if ll, ok := l.(*List); ok {
		if lr, ok := r.(*List); ok {
			if ll == lr {
				return 0, nil
			}
			b.enter()
			defer b.leave()
			for i := 0; i < len(ll.Items) && i < len(lr.Items); i++ {
				if c, err := b.compare(ll.Items[i], lr.Items[i]); err != nil || c != 0 {
					return c, err
				}
			}
			return len(ll.Items) - len(lr.Items), nil
		}
	}
	return 0, fmt.Errorf("chat: cannot compare %s and %s", kind(l), kind(r))
}

func (b *budget) contains(container, item any) (bool, error) {
	b.step(weight(container))
	switch c := container.(type) {
	case string:
		s, ok := item.(string)
		if !ok {
			return false, fmt.Errorf("chat: 'in <string>' requires a string, got %s", kind(item))
		}
		return strings.Contains(c, s), nil
	case *List:
		return slices.ContainsFunc(c.Items, func(x any) bool { return b.equal(x, item) }), nil
	case *Dict:
		_, ok := c.Get(item)
		return ok, nil
	case *Namespace:
		_, ok := c.Get(item)
		return ok, nil
	case Undefined, nil:
		return false, nil
	}
	return false, fmt.Errorf("chat: %s does not support membership tests", kind(container))
}

func (r *renderer) binary(x binary) (any, error) {
	switch x.op {
	case "and":
		l, err := r.eval(x.l)
		if err != nil || !truthy(l) {
			return l, err
		}
		return r.eval(x.r)
	case "or":
		l, err := r.eval(x.l)
		if err != nil || truthy(l) {
			return l, err
		}
		return r.eval(x.r)
	}
	l, err := r.eval(x.l)
	if err != nil {
		return nil, err
	}
	rv, err := r.eval(x.r)
	if err != nil {
		return nil, err
	}
	switch x.op {
	case "==":
		return r.equal(l, rv), nil
	case "!=":
		return !r.equal(l, rv), nil
	case "<", ">", "<=", ">=":
		c, err := r.compare(l, rv)
		if err != nil {
			return nil, err
		}
		return map[string]bool{"<": c < 0, ">": c > 0, "<=": c <= 0, ">=": c >= 0}[x.op], nil
	case "in":
		return r.contains(rv, l)
	case "notin":
		ok, err := r.contains(rv, l)
		return !ok, err
	case "~":
		a, b := r.str(l), r.str(rv)
		stringOf(len(a) + len(b))
		joined := a + b
		r.produced(joined, nil)
		return joined, nil
	}
	r.step(weight(l) + weight(rv))
	v, err := arithmetic(x.op, l, rv)
	if err == nil {
		r.produced(v, nil)
	}
	return v, err
}

func arithmetic(op string, l, r any) (any, error) {
	if op == "+" {
		if a, ok := l.(string); ok {
			if b, ok := r.(string); ok {
				stringOf(len(a) + len(b))
				return a + b, nil
			}
		}
		if a, ok := l.(*List); ok {
			if b, ok := r.(*List); ok {
				itemsOf(len(a.Items) + len(b.Items))
				return &List{Items: append(slices.Clone(a.Items), b.Items...), Tuple: a.Tuple && b.Tuple}, nil
			}
		}
	}
	if op == "*" {
		if s, ok := l.(string); ok && isInt(r) {
			return repeatString(s, intOf(r))
		}
		if s, ok := r.(string); ok && isInt(l) {
			return repeatString(s, intOf(l))
		}
		repeatList := func(a *List, count int64) (*List, error) {
			if count <= 0 || len(a.Items) == 0 {
				return &List{Tuple: a.Tuple}, nil
			}
			if count > maxListItems || int64(len(a.Items))*count > maxListItems {
				return nil, fmt.Errorf("chat: repeated list exceeds %d-item limit", maxListItems)
			}
			out := &List{Items: make([]any, 0, len(a.Items)*int(count)), Tuple: a.Tuple}
			for range count {
				out.Items = append(out.Items, a.Items...)
			}
			return out, nil
		}
		if a, ok := l.(*List); ok && isInt(r) {
			return repeatList(a, intOf(r))
		}
		if a, ok := r.(*List); ok && isInt(l) {
			return repeatList(a, intOf(l))
		}
	}
	if op == "%" {
		if s, ok := l.(string); ok {
			return printf(s, r)
		}
	}
	a, okA := number(l)
	b, okB := number(r)
	if !okA || !okB {
		return nil, fmt.Errorf("chat: unsupported operand types for %s: %s and %s", op, kind(l), kind(r))
	}
	ints := isInt(l) && isInt(r)
	switch op {
	case "+":
		if ints {
			return intOf(l) + intOf(r), nil
		}
		return a + b, nil
	case "-":
		if ints {
			return intOf(l) - intOf(r), nil
		}
		return a - b, nil
	case "*":
		if ints {
			return intOf(l) * intOf(r), nil
		}
		return a * b, nil
	case "/":
		if b == 0 {
			return nil, errors.New("chat: division by zero")
		}
		return a / b, nil
	case "//":
		if ints {
			li, ri := intOf(l), intOf(r)
			if ri == 0 {
				return nil, errors.New("chat: division by zero")
			}
			if li == math.MinInt64 && ri == -1 {
				return nil, errors.New("chat: integer division overflow")
			}
			q := li / ri
			if (li%ri != 0) && ((li < 0) != (ri < 0)) {
				q--
			}
			return q, nil
		}
		if b == 0 {
			return nil, errors.New("chat: division by zero")
		}
		return math.Floor(a / b), nil
	case "%":
		if ints {
			li, ri := intOf(l), intOf(r)
			if ri == 0 {
				return nil, errors.New("chat: modulo by zero")
			}
			if li == math.MinInt64 && ri == -1 {
				return int64(0), nil
			}
			m := li % ri
			if m != 0 && (m < 0) != (ri < 0) {
				m += ri
			}
			return m, nil
		}
		if b == 0 {
			return nil, errors.New("chat: modulo by zero")
		}
		m := math.Mod(a, b)
		if m != 0 && (m < 0) != (b < 0) {
			m += b
		}
		return m, nil
	case "**":
		if ints && intOf(r) >= 0 {
			base, exp := intOf(l), uint64(intOf(r))
			out := int64(1)
			for exp > 0 {
				if exp&1 != 0 {
					out *= base
				}
				exp >>= 1
				if exp > 0 {
					base *= base
				}
			}
			return out, nil
		}
		return math.Pow(a, b), nil
	}
	return nil, fmt.Errorf("chat: unsupported operator %s", op)
}

// printf implements Python '%' string formatting with a single value or tuple argument.
func printf(format string, arg any) (any, error) {
	var args []any
	if l, ok := arg.(*List); ok && l.Tuple {
		args = l.Items
	} else {
		args = []any{arg}
	}
	var b strings.Builder
	next := 0
	for i := 0; i < len(format); i++ {
		if format[i] != '%' || i+1 >= len(format) {
			b.WriteByte(format[i])
			continue
		}
		j := i + 1
		for j < len(format) && strings.IndexByte("0123456789.-+ #", format[j]) >= 0 {
			j++
		}
		if j >= len(format) {
			b.WriteString(format[i:])
			break
		}
		verb := format[j]
		flags := format[i+1 : j]
		if verb == '%' {
			b.WriteByte('%')
			i = j
			continue
		}
		for k := 0; k < len(flags); {
			if flags[k] < '0' || flags[k] > '9' {
				k++
				continue
			}
			start := k
			for k < len(flags) && flags[k] >= '0' && flags[k] <= '9' {
				k++
			}
			n, err := strconv.ParseInt(flags[start:k], 10, 64)
			if err != nil || n > maxTemplateAlloc {
				return nil, fmt.Errorf("chat: format width exceeds %d-byte limit", maxTemplateAlloc)
			}
		}
		if next >= len(args) {
			return nil, errors.New("chat: not enough arguments for the format string")
		}
		v := args[next]
		next++
		switch verb {
		case 's':
			b.WriteString(fmt.Sprintf("%"+flags+"s", toString(v)))
		case 'r':
			b.WriteString(fmt.Sprintf("%"+flags+"s", repr(v)))
		case 'd', 'i':
			b.WriteString(fmt.Sprintf("%"+flags+"d", intOf(v)))
		case 'f', 'F', 'e', 'E', 'g', 'G':
			f, _ := number(v)
			b.WriteString(fmt.Sprintf("%"+flags+string(verb), f))
		case 'x', 'X', 'o':
			b.WriteString(fmt.Sprintf("%"+flags+string(verb), intOf(v)))
		default:
			b.WriteString(format[i : j+1])
		}
		if b.Len() > maxTemplateAlloc {
			return nil, fmt.Errorf("chat: formatted string exceeds %d-byte limit", maxTemplateAlloc)
		}
		i = j
	}
	return b.String(), nil
}

// position resolves a potentially negative index against length n.
func position(i int64, n int) (int, bool) {
	if i < 0 {
		i += int64(n)
	}
	return int(i), i >= 0 && i < int64(n)
}

func getitem(obj, key any) (any, error) {
	switch o := obj.(type) {
	case *List:
		if !isInt(key) {
			return Undefined{toString(key)}, nil
		}
		if i, ok := position(intOf(key), len(o.Items)); ok {
			return o.Items[i], nil
		}
		return Undefined{toString(key)}, nil
	case string:
		if !isInt(key) {
			return Undefined{toString(key)}, nil
		}
		runes := []rune(o)
		if i, ok := position(intOf(key), len(runes)); ok {
			return string(runes[i]), nil
		}
		return Undefined{toString(key)}, nil
	case *Dict:
		if v, ok := o.Get(key); ok {
			return v, nil
		}
		if s, ok := key.(string); ok {
			return method(obj, s)
		}
		return Undefined{toString(key)}, nil
	case *Namespace:
		if v, ok := o.Get(key); ok {
			return v, nil
		}
		return Undefined{toString(key)}, nil
	case *loopValue:
		return getattr(o, toString(key))
	case Undefined:
		return nil, fmt.Errorf("chat: %s is undefined", o.Name)
	case nil:
		return nil, fmt.Errorf("chat: cannot index None with %s", repr(key))
	}
	return Undefined{toString(key)}, nil
}

// getattr resolves attribute n on obj, checking methods before dict keys.
func getattr(obj any, n string) (any, error) {
	switch o := obj.(type) {
	case *Dict:
		if _, ok := dictMethods()[n]; ok {
			return method(obj, n)
		}
		if v, ok := o.Get(n); ok {
			return v, nil
		}
		return Undefined{n}, nil
	case *Namespace:
		if v, ok := o.Get(n); ok {
			return v, nil
		}
		return Undefined{n}, nil
	case *loopValue:
		if v, ok := o.field(n); ok {
			return v, nil
		}
		return Undefined{n}, nil
	case Undefined:
		return nil, fmt.Errorf("chat: %s is undefined (missing attribute %s)", o.Name, n)
	case nil:
		return nil, fmt.Errorf("chat: cannot read attribute %s on None", n)
	}
	return method(obj, n)
}

// sliceOf implements Python slicing on lists and strings.
func sliceOf(obj, start, stop, step any) (any, error) {
	var n int
	var items []any
	var runes []rune
	isString := false
	switch o := obj.(type) {
	case *List:
		items, n = o.Items, len(o.Items)
	case string:
		runes, isString = []rune(o), true
		n = len(runes)
	default:
		return nil, fmt.Errorf("chat: %s is not sliceable", kind(obj))
	}
	st := int64(1)
	if step != nil {
		st = intOf(step)
		if st == 0 {
			return nil, errors.New("chat: slice step cannot be zero")
		}
	}
	bound := func(v any, def int64) int64 {
		if v == nil {
			return def
		}
		i := intOf(v)
		if i < 0 {
			i += int64(n)
			if i < 0 {
				if st < 0 {
					return -1
				}
				return 0
			}
		}
		if i >= int64(n) {
			if st < 0 {
				return int64(n) - 1
			}
			return int64(n)
		}
		return i
	}
	var lo, hi int64
	if st > 0 {
		lo, hi = bound(start, 0), bound(stop, int64(n))
	} else {
		lo, hi = bound(start, int64(n)-1), bound(stop, -1)
		if stop == nil {
			hi = -1
		}
	}
	var picked []int
	for i := lo; (st > 0 && i < hi) || (st < 0 && i > hi); i += st {
		picked = append(picked, int(i))
	}
	if isString {
		var b strings.Builder
		for _, i := range picked {
			b.WriteRune(runes[i])
		}
		return b.String(), nil
	}
	out := &List{}
	for _, i := range picked {
		out.Items = append(out.Items, items[i])
	}
	return out, nil
}

// text converts v to a string for filters and methods, mapping Undefined to "".
func text(v any) string {
	if _, ok := v.(Undefined); ok {
		return ""
	}
	return toString(v)
}

// method returns a bound Callable for method n on obj, or Undefined if absent.
func method(obj any, n string) (any, error) {
	switch o := obj.(type) {
	case string:
		if f, ok := stringMethods()[n]; ok {
			return Callable(func(c *call) (any, error) {
				c.r.step(weight(o))
				return f(o, c)
			}), nil
		}
	case *List:
		if f, ok := listMethods()[n]; ok {
			return Callable(func(c *call) (any, error) {
				c.r.step(weight(o))
				return f(o, c)
			}), nil
		}
	case *Dict:
		if f, ok := dictMethods()[n]; ok {
			return Callable(func(c *call) (any, error) {
				c.r.step(weight(o))
				return f(o, c)
			}), nil
		}
		return Undefined{n}, nil
	}
	return Undefined{n}, nil
}

// arg returns positional argument i, keyword argument n, or def if neither is provided.
func (c *call) arg(i int, n string, def any) any {
	if i >= 0 && i < len(c.args) {
		return c.args[i]
	}
	if c.kwargs != nil {
		if v, ok := c.kwargs.Get(n); ok {
			return v
		}
	}
	return def
}

func stripChars(c *call) (string, bool) {
	v := c.arg(0, "chars", nil)
	if v == nil {
		return "", false
	}
	return text(v), true
}

// pySplit implements Python's str.split behavior on whitespace or a delimiter up to maxsplit times.
func pySplit(s string, sep any, limit int64) *List {
	out := &List{}
	if sep == nil {
		fields := strings.FieldsFunc(s, strs.Space)
		if limit >= 0 && int64(len(fields)) > limit+1 {
			rest := strings.TrimLeftFunc(s, strs.Space)
			for range limit {
				f := strings.IndexFunc(rest, strs.Space)
				out.Items = append(out.Items, rest[:f])
				rest = strings.TrimLeftFunc(rest[f:], strs.Space)
			}
			out.Items = append(out.Items, rest)
			return out
		}
		for _, f := range fields {
			out.Items = append(out.Items, f)
		}
		return out
	}
	n := -1
	if limit >= 0 {
		n = int(limit) + 1
	}
	for _, part := range strings.SplitN(s, text(sep), n) {
		out.Items = append(out.Items, part)
	}
	return out
}

// pyFormat implements Python's str.format with positional ({}, {0}) and named ({name}) placeholders.
func pyFormat(format string, c *call) (string, error) {
	var b strings.Builder
	auto := 0
	for i := 0; i < len(format); i++ {
		ch := format[i]
		if ch == '{' && i+1 < len(format) && format[i+1] == '{' {
			b.WriteByte('{')
			i++
			continue
		}
		if ch == '}' && i+1 < len(format) && format[i+1] == '}' {
			b.WriteByte('}')
			i++
			continue
		}
		if ch != '{' {
			b.WriteByte(ch)
			continue
		}
		end := strings.IndexByte(format[i:], '}')
		if end < 0 {
			return "", errors.New("chat: unclosed '{' in format string")
		}
		field, _, _ := strings.Cut(format[i+1:i+end], ":")
		var v any
		switch {
		case field == "":
			v = c.arg(auto, "", Undefined{})
			auto++
		case field[0] >= '0' && field[0] <= '9':
			n, _ := strconv.Atoi(field)
			v = c.arg(n, "", Undefined{})
		default:
			v = c.arg(-1, field, Undefined{field})
		}
		b.WriteString(toString(v))
		i += end
	}
	return b.String(), nil
}

// Built-in method tables for string, list, and dict values, built on first use.
var (
	stringMethods = sync.OnceValue(stringTable)
	listMethods   = sync.OnceValue(listTable)
	dictMethods   = sync.OnceValue(dictTable)
)

func stringTable() map[string]func(s string, c *call) (any, error) {
	return map[string]func(s string, c *call) (any, error){
		"strip": func(s string, c *call) (any, error) {
			if chars, ok := stripChars(c); ok {
				return strings.Trim(s, chars), nil
			}
			return strings.TrimFunc(s, strs.Space), nil
		},
		"lstrip": func(s string, c *call) (any, error) {
			if chars, ok := stripChars(c); ok {
				return strings.TrimLeft(s, chars), nil
			}
			return strings.TrimLeftFunc(s, strs.Space), nil
		},
		"rstrip": func(s string, c *call) (any, error) {
			if chars, ok := stripChars(c); ok {
				return strings.TrimRight(s, chars), nil
			}
			return strings.TrimRightFunc(s, strs.Space), nil
		},
		"split": func(s string, c *call) (any, error) {
			return pySplit(s, c.arg(0, "sep", nil), intOf(c.arg(1, "maxsplit", int64(-1)))), nil
		},
		"rsplit": func(s string, c *call) (any, error) {
			limit := intOf(c.arg(1, "maxsplit", int64(-1)))
			sep := c.arg(0, "sep", nil)
			if limit < 0 || sep == nil {
				return pySplit(s, sep, limit), nil
			}
			parts := strings.Split(s, text(sep))
			if int64(len(parts)) <= limit+1 {
				return pySplit(s, sep, -1), nil
			}
			cut := len(parts) - int(limit)
			out := &List{Items: []any{strings.Join(parts[:cut], text(sep))}}
			for _, p := range parts[cut:] {
				out.Items = append(out.Items, p)
			}
			return out, nil
		},
		"splitlines": func(s string, c *call) (any, error) {
			keep := truthy(c.arg(0, "keepends", false))
			out := &List{}
			lineBreak := func(at int) int {
				switch s[at] {
				case '\r':
					if at+1 < len(s) && s[at+1] == '\n' {
						return 2
					}
					return 1
				case '\n', '\v', '\f', 0x1c, 0x1d, 0x1e:
					return 1
				}
				r, w := utf8.DecodeRuneInString(s[at:])
				if r == 0x85 || r == 0x2028 || r == 0x2029 {
					return w
				}
				return 0
			}
			for i := 0; i < len(s); {
				j, br := i, 0
				for j < len(s) {
					if br = lineBreak(j); br > 0 {
						break
					}
					_, w := utf8.DecodeRuneInString(s[j:])
					j += max(w, 1)
				}
				end := j + br
				if keep {
					out.Items = append(out.Items, s[i:end])
				} else {
					out.Items = append(out.Items, s[i:j])
				}
				i = end
			}
			return out, nil
		},
		"startswith": func(s string, c *call) (any, error) {
			for _, p := range prefixes(c.arg(0, "prefix", "")) {
				if strings.HasPrefix(s, p) {
					return true, nil
				}
			}
			return false, nil
		},
		"endswith": func(s string, c *call) (any, error) {
			for _, p := range prefixes(c.arg(0, "suffix", "")) {
				if strings.HasSuffix(s, p) {
					return true, nil
				}
			}
			return false, nil
		},
		"upper":      func(s string, c *call) (any, error) { return pyUpper(s), nil },
		"lower":      func(s string, c *call) (any, error) { return pyLower(s), nil },
		"casefold":   func(s string, c *call) (any, error) { return pyCasefold(s), nil },
		"title":      func(s string, c *call) (any, error) { return pyTitle(s), nil },
		"capitalize": func(s string, c *call) (any, error) { return pyCapitalize(s), nil },
		"swapcase":   func(s string, c *call) (any, error) { return pySwapcase(s), nil },
		"replace": func(s string, c *call) (any, error) {
			return replaced(s, text(c.arg(0, "old", "")), text(c.arg(1, "new", "")), int(intOf(c.arg(2, "count", int64(-1))))), nil
		},
		"format": func(s string, c *call) (any, error) { return pyFormat(s, c) },
		"join": func(s string, c *call) (any, error) {
			var parts []string
			for _, item := range c.r.iterate(c.arg(0, "iterable", nil)) {
				parts = append(parts, c.r.str(item))
			}
			return joined(parts, s), nil
		},
		"count": func(s string, c *call) (any, error) { return int64(strings.Count(s, text(c.arg(0, "sub", "")))), nil },
		"find": func(s string, c *call) (any, error) {
			return runeIndex(s, strings.Index(s, text(c.arg(0, "sub", "")))), nil
		},
		"rfind": func(s string, c *call) (any, error) {
			return runeIndex(s, strings.LastIndex(s, text(c.arg(0, "sub", "")))), nil
		},
		"index": func(s string, c *call) (any, error) {
			idx := strings.Index(s, text(c.arg(0, "sub", "")))
			if idx < 0 {
				return nil, errors.New("chat: substring not found")
			}
			return runeIndex(s, idx), nil
		},
		"rindex": func(s string, c *call) (any, error) {
			idx := strings.LastIndex(s, text(c.arg(0, "sub", "")))
			if idx < 0 {
				return nil, errors.New("chat: substring not found")
			}
			return runeIndex(s, idx), nil
		},
		"isdigit": func(s string, c *call) (any, error) {
			return s != "" && strings.IndexFunc(s, func(r rune) bool { return !unicode.IsDigit(r) }) < 0, nil
		},
		"isalpha": func(s string, c *call) (any, error) {
			return s != "" && strings.IndexFunc(s, func(r rune) bool { return !unicode.IsLetter(r) }) < 0, nil
		},
		"isalnum": func(s string, c *call) (any, error) {
			return s != "" && strings.IndexFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) < 0, nil
		},
		"isspace": func(s string, c *call) (any, error) {
			return s != "" && strings.IndexFunc(s, func(r rune) bool { return !strs.Space(r) }) < 0, nil
		},
		"isupper": func(s string, c *call) (any, error) { return pyIsUpper(s), nil },
		"islower": func(s string, c *call) (any, error) { return pyIsLower(s), nil },
		"istitle": func(s string, c *call) (any, error) { return pyIsTitle(s), nil },
		"removeprefix": func(s string, c *call) (any, error) {
			return strings.TrimPrefix(s, text(c.arg(0, "prefix", ""))), nil
		},
		"removesuffix": func(s string, c *call) (any, error) {
			return strings.TrimSuffix(s, text(c.arg(0, "suffix", ""))), nil
		},
		"center": func(s string, c *call) (any, error) {
			return pad(s, intOf(c.arg(0, "width", int64(0))), "center")
		},
		"ljust": func(s string, c *call) (any, error) {
			return pad(s, intOf(c.arg(0, "width", int64(0))), "left")
		},
		"rjust": func(s string, c *call) (any, error) {
			return pad(s, intOf(c.arg(0, "width", int64(0))), "right")
		},
		"zfill": func(s string, c *call) (any, error) {
			width := intOf(c.arg(0, "width", int64(0)))
			n := int64(utf8.RuneCountInString(s))
			if n >= width {
				return s, nil
			}
			gap := width - n
			if gap > maxTemplateAlloc || int64(len(s))+gap > maxTemplateAlloc {
				return nil, fmt.Errorf("chat: padded string exceeds %d-byte limit", maxTemplateAlloc)
			}
			return strings.Repeat("0", int(gap)) + s, nil
		},
	}
}

func listTable() map[string]func(l *List, c *call) (any, error) {
	return map[string]func(l *List, c *call) (any, error){
		"append": func(l *List, c *call) (any, error) {
			itemsOf(len(l.Items) + 1)
			c.r.alloc(16)
			l.Items = append(l.Items, c.arg(0, "item", nil))
			return nil, nil
		},
		"extend": func(l *List, c *call) (any, error) {
			more := c.r.iterate(c.arg(0, "iterable", nil))
			itemsOf(len(l.Items) + len(more))
			c.r.step(1 + int64(len(more))>>2)
			c.r.alloc(16 * int64(len(more)))
			l.Items = append(l.Items, more...)
			return nil, nil
		},
		"insert": func(l *List, c *call) (any, error) {
			i := intOf(c.arg(0, "index", int64(0)))
			if i < 0 {
				i = max(i+int64(len(l.Items)), 0)
			}
			i = min(i, int64(len(l.Items)))
			itemsOf(len(l.Items) + 1)
			c.r.alloc(16)
			l.Items = slices.Insert(l.Items, int(i), c.arg(1, "item", nil))
			return nil, nil
		},
		"pop": func(l *List, c *call) (any, error) {
			if len(l.Items) == 0 {
				return nil, errors.New("chat: pop from an empty list")
			}
			i, ok := position(intOf(c.arg(0, "index", int64(-1))), len(l.Items))
			if !ok {
				return nil, errors.New("chat: pop index out of range")
			}
			v := l.Items[i]
			l.Items = slices.Delete(l.Items, i, i+1)
			return v, nil
		},
		"index": func(l *List, c *call) (any, error) {
			item := c.arg(0, "item", nil)
			for i, x := range l.Items {
				if c.r.equal(x, item) {
					return int64(i), nil
				}
			}
			return nil, fmt.Errorf("chat: %s is not in the list", repr(item))
		},
		"count": func(l *List, c *call) (any, error) {
			n := int64(0)
			for _, x := range l.Items {
				if c.r.equal(x, c.arg(0, "item", nil)) {
					n++
				}
			}
			return n, nil
		},
		"remove": func(l *List, c *call) (any, error) {
			item := c.arg(0, "item", nil)
			for i, x := range l.Items {
				if c.r.equal(x, item) {
					l.Items = slices.Delete(l.Items, i, i+1)
					return nil, nil
				}
			}
			return nil, fmt.Errorf("chat: %s is not in the list", repr(item))
		},
		"reverse": func(l *List, c *call) (any, error) {
			slices.Reverse(l.Items)
			return nil, nil
		},
		"copy": func(l *List, c *call) (any, error) { return &List{Items: slices.Clone(l.Items)}, nil },
	}
}

func dictTable() map[string]func(d *Dict, c *call) (any, error) {
	return map[string]func(d *Dict, c *call) (any, error){
		"items": func(d *Dict, c *call) (any, error) { return items(d), nil },
		"keys":  func(d *Dict, c *call) (any, error) { return &List{Items: d.Keys()}, nil },
		"values": func(d *Dict, c *call) (any, error) {
			out := &List{}
			for _, k := range d.keys {
				out.Items = append(out.Items, d.values[k])
			}
			return out, nil
		},
		"get": func(d *Dict, c *call) (any, error) {
			if v, ok := d.Get(c.arg(0, "key", nil)); ok {
				return v, nil
			}
			return c.arg(1, "default", nil), nil
		},
		"pop": func(d *Dict, c *call) (any, error) {
			if v, ok := d.Delete(c.arg(0, "key", nil)); ok {
				return v, nil
			}
			if len(c.args) > 1 {
				return c.args[1], nil
			}
			return nil, fmt.Errorf("chat: %s is not a key in the dict", repr(c.arg(0, "key", nil)))
		},
		"setdefault": func(d *Dict, c *call) (any, error) {
			k := c.arg(0, "key", nil)
			if v, ok := d.Get(k); ok {
				return v, nil
			}
			v := c.arg(1, "default", nil)
			itemsOf(d.Len() + 1)
			c.r.alloc(48)
			d.Set(k, v)
			return v, nil
		},
		"update": func(d *Dict, c *call) (any, error) {
			other, _ := c.arg(0, "other", nil).(*Dict)
			if other == nil {
				other = NewDict()
			}
			more := other.Len() + c.kwargs.Len()
			itemsOf(d.Len() + more)
			c.r.step(1 + int64(more)>>2)
			c.r.alloc(48 * int64(more))
			for _, k := range other.keys {
				d.Set(k, other.values[k])
			}
			for _, k := range c.kwargs.keys {
				d.Set(k, c.kwargs.values[k])
			}
			return nil, nil
		},
		"copy": func(d *Dict, c *call) (any, error) {
			out := NewDict()
			for _, k := range d.keys {
				out.Set(k, d.values[k])
			}
			return out, nil
		},
	}
}

func runeIndex(s string, b int) int64 {
	if b < 0 {
		return -1
	}
	return int64(utf8.RuneCountInString(s[:b]))
}

func prefixes(v any) []string {
	if l, ok := v.(*List); ok {
		out := make([]string, 0, len(l.Items))
		for _, item := range l.Items {
			out = append(out, text(item))
		}
		return out
	}
	return []string{text(v)}
}

func pad(s string, width int64, how string) (string, error) {
	n := int64(utf8.RuneCountInString(s))
	if width <= n {
		return s, nil
	}
	gap := width - n
	if gap > maxTemplateAlloc || int64(len(s))+gap > maxTemplateAlloc {
		return "", fmt.Errorf("chat: padded string exceeds %d-byte limit", maxTemplateAlloc)
	}
	g := int(gap)
	switch how {
	case "left":
		return s + strings.Repeat(" ", g), nil
	case "right":
		return strings.Repeat(" ", g) + s, nil
	}
	left := g / 2
	if g%2 == 1 && width%2 == 1 {
		left++
	}
	return strings.Repeat(" ", left) + s + strings.Repeat(" ", g-left), nil
}

// items returns a List of (key, value) 2-tuples for d.
func items(d *Dict) *List {
	out := &List{}
	for _, k := range d.keys {
		out.Items = append(out.Items, &List{Items: []any{k, d.values[k]}, Tuple: true})
	}
	return out
}
