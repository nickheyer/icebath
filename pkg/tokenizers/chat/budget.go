package chat

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Resource limits for parsing and rendering untrusted templates loaded from model files or hub repositories.
const (
	// Maximum template source size in bytes.
	maxSource = 1 << 20
	// Maximum nesting depth for parsing, macro calls, recursive loops, captured blocks, and containers.
	maxDepth = 256
	// Maximum nested expression evaluations, capping long operator chains without source nesting.
	maxEval = 4096
	// Maximum render steps across statements, expressions, loop iterations, and built-in items.
	maxSteps = 20_000_000
	// Maximum output bytes written during a render, including captured blocks.
	maxOutput = 64 << 20
	// Maximum cumulative string and container bytes allocated during a render.
	maxMade = 256 << 20
	// Maximum wall-clock duration for a single render.
	maxRender = 2 * time.Second
	// Number of steps between wall-clock deadline checks.
	clockEvery = 256
	// Step budget for formatting or comparing values outside a render.
	scratchSteps = 1 << 16
)

// ErrLimit is matched via errors.Is when parsing or rendering exceeds a resource limit.
var ErrLimit = errors.New("chat: template exceeded a limit")

// limitError describes a template resource limit violation.
type limitError string

func (e limitError) Error() string { return "chat: " + string(e) }

func (e limitError) Is(target error) bool { return target == ErrLimit }

// abort is a panic sentinel used to stop evaluation from helpers that cannot return an error, such as value formatters and sort
// comparators. Parse and render recover it into a normal error.
type abort struct{ err error }

// failure converts a recovered panic value from parsing or rendering into an error so an untrusted template cannot crash the process.
func failure(recovered any) error {
	switch x := recovered.(type) {
	case nil:
		return nil
	case abort:
		return x.err
	}
	return fmt.Errorf("chat: template evaluation failed: %v", recovered)
}

// budget tracks resource usage during a single render.
type budget struct {
	steps, wrote, made int64
	depth, evals       int
	// Zero disables the wall-clock deadline.
	deadline time.Time
}

// scratch returns a bounded, untimed budget for formatting or comparing values outside a render.
func scratch() *budget { return &budget{steps: maxSteps - scratchSteps} }

// step charges n work steps and checks the deadline every clockEvery steps.
func (b *budget) step(n int64) {
	before := b.steps
	b.steps += n
	if b.steps > maxSteps {
		panic(abort{limitError("template evaluation exceeded its step limit")})
	}
	if before/clockEvery != b.steps/clockEvery && !b.deadline.IsZero() && time.Now().After(b.deadline) {
		panic(abort{limitError("template evaluation exceeded its time limit")})
	}
}

// enter increments nesting depth and panics if it exceeds maxDepth.
func (b *budget) enter() {
	if b.depth++; b.depth > maxDepth {
		panic(abort{limitError("template evaluation exceeded its nesting limit")})
	}
}

func (b *budget) leave() { b.depth-- }

// writing counts n bytes of output.
func (b *budget) writing(n int) {
	if b.wrote += int64(n); b.wrote > maxOutput {
		panic(abort{limitError("template output exceeded its size limit")})
	}
}

// alloc charges n allocated bytes against the render memory budget.
func (b *budget) alloc(n int64) {
	if b.made += n; b.made > maxMade {
		panic(abort{limitError("template evaluation exceeded its memory limit")})
	}
}

// stringOf rejects a string larger than maxTemplateAlloc bytes and returns n.
func stringOf(n int) int {
	bytesOf(int64(n))
	return n
}

// bytesOf validates a planned string length before allocation.
func bytesOf(n int64) {
	if n > maxTemplateAlloc {
		panic(abort{limitError(fmt.Sprintf("a string exceeded the %d-byte limit", maxTemplateAlloc))})
	}
}

// replaced is strings.Replace with preflight length validation, preventing a replacement from multiplying string size past the
// allocation limit.
func replaced(s, old, new string, count int) string {
	found := int64(strings.Count(s, old))
	if count >= 0 {
		found = min(found, int64(count))
	}
	bytesOf(int64(len(s)) + found*int64(len(new)-len(old)))
	return strings.Replace(s, old, new, count)
}

// joined is strings.Join with preflight length validation.
func joined(parts []string, sep string) string {
	size := int64(len(sep)) * int64(max(len(parts)-1, 0))
	for _, part := range parts {
		size += int64(len(part))
	}
	bytesOf(size)
	return strings.Join(parts, sep)
}

// itemsOf rejects a list or dict with more than maxListItems entries and returns n.
func itemsOf(n int) int {
	if n > maxListItems {
		panic(abort{limitError(fmt.Sprintf("a list or dict exceeded the %d-item limit", maxListItems))})
	}
	return n
}

// produced charges a new result v against the render memory budget and rejects oversized values. Unchanged operands are skipped.
func (b *budget) produced(v, from any) {
	switch x := v.(type) {
	case string:
		if in, ok := from.(string); ok && in == x {
			return
		}
		b.alloc(int64(stringOf(len(x))))
	case *List:
		if in, ok := from.(*List); ok && in == x {
			return
		}
		b.alloc(16 * int64(itemsOf(len(x.Items))))
	case *Dict:
		if in, ok := from.(*Dict); ok && in == x {
			return
		}
		b.alloc(48 * int64(itemsOf(x.Len())))
	}
}

// weight returns the step cost for processing v based on its size.
func weight(v any) int64 {
	switch x := v.(type) {
	case string:
		return 1 + int64(len(x))>>8
	case *List:
		return 1 + int64(len(x.Items))>>2
	case *Dict:
		return 1 + int64(x.Len())>>2
	case *Namespace:
		return 1 + int64(x.Len())>>2
	}
	return 1
}
