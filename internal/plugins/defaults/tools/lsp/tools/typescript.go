package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/rs/zerolog"
)

// tsSeverity returns the LSP severity number of a tsserver diagnostic category and whether it knows the category.
func tsSeverity(category string) (int, bool) {
	switch category {
	case "error":
		return 1, true
	case "warning":
		return 2, true
	case "message":
		return 3, true
	case "suggestion":
		return 4, true
	}
	return 0, false
}

// Synchronous tsserver diagnostic commands.
var tsCommands = []string{"syntacticDiagnosticsSync", "semanticDiagnosticsSync"}

// syncs reports whether c supports synchronous tsserver diagnostic queries.
func (c *client) syncs() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.server == "typescript" && !c.syncOff
}

func (c *client) syncUnsupported() {
	c.mu.Lock()
	c.syncOff = true
	c.mu.Unlock()
}

// tsLocation represents a 1-based line and column offset from tsserver.
type tsLocation struct {
	Line   int `json:"line"`
	Offset int `json:"offset"`
}

// position converts a 1-based tsLocation to a 0-based LSP position.
func (l *tsLocation) position() position {
	return position{Line: max(l.Line, 1) - 1, Character: max(l.Offset, 1) - 1}
}

// syncDiagnostics queries synchronous syntactic and semantic diagnostics from tsserver.
func (c *client) syncDiagnostics(ctx context.Context, abs string, timeout time.Duration) ([]diagnostic, bool, error) {
	if !c.syncs() || timeout <= 0 {
		return nil, false, nil
	}
	out := []diagnostic{}
	for _, command := range tsCommands {
		result, err := c.retried(ctx, "workspace/executeCommand", map[string]any{"command": "typescript.tsserverRequest",
			"arguments": []any{command, map[string]any{"file": abs, "includeLinePosition": true}, map[string]any{"executionTarget": 0}}}, timeout)
		if err != nil {
			_, timedOut := errors.AsType[*timeoutError](err)
			_, refused := errors.AsType[*requestError](err)
			_, broken := errors.AsType[*protocolError](err)
			switch {
			case timedOut:
				return nil, false, &timeoutError{text: fmt.Sprintf("%s did not answer in %.1fs", command, timeout.Seconds())}
			case refused:
				c.logf(zerolog.DebugLevel, "%s rejected: %s", command, err)
				c.syncUnsupported()
				return nil, false, nil
			case broken:
				c.logf(zerolog.DebugLevel, "%s failed: %s", command, err)
				return nil, false, nil
			}
			return nil, false, err
		}
		var reply struct {
			Success *bool             `json:"success"`
			Body    []json.RawMessage `json:"body"`
		}
		if json.Unmarshal(result, &reply) != nil || reply.Success != nil && !*reply.Success || reply.Body == nil {
			c.syncUnsupported()
			return nil, false, nil
		}
		for _, raw := range reply.Body {
			var item struct {
				Start    *tsLocation `json:"startLocation"`
				End      *tsLocation `json:"endLocation"`
				Category string      `json:"category"`
				Message  text        `json:"message"`
				Code     text        `json:"code"`
				Source   text        `json:"source"`
			}
			if json.Unmarshal(raw, &item) != nil || item.Start == nil || item.End == nil {
				continue
			}
			severity, ok := tsSeverity(item.Category)
			if !ok {
				severity = 1
			}
			source := item.Source
			if source == "" {
				source = "typescript"
			}
			out = append(out, diagnostic{Range: span{Start: item.Start.position(), End: item.End.position()}, Severity: severity, Code: item.Code,
				Source: source, Message: item.Message})
		}
	}
	return out, true, nil
}
