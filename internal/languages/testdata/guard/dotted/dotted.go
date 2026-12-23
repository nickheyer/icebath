// Package dotted says messages through the language library imported into its own scope
package dotted

import (
	"context"

	. "github.com/lotekrelay/icebath/v2/pkg/lang"
)

func dotted(ctx context.Context, n int) []string {
	var l *Language = Of(ctx)
	said := []string{T("Dotted.").String()} // want message "Dotted."

	said = append(said, Of(ctx).N(n, "a dot", "%d dots", n)) // want plural "a dot" "%d dots"

	return append(said, l.As("dot", "Dotted context.")) // want context "dot" "Dotted context."
}

func handed() func(string, ...any) Text {
	return T // want loose
}
