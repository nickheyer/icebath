// Package rpcerr formats RPC failures into localized user-facing messages.
// Connect errors return the server-provided message directly without a code prefix; other errors are formatted using pkg/lang.
package rpcerr

import (
	"context"
	"errors"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/pkg/lang"
)

// Reason formats err using the language stored on ctx, defaulting to English.
func Reason(ctx context.Context, err error) string {
	return In(lang.Of(ctx), err)
}

// In formats err in l, returning the server message for Connect errors or a localized error string otherwise.
func In(l *lang.Language, err error) string {
	if failure, ok := errors.AsType[*connect.Error](err); ok {
		return failure.Message()
	}
	return l.Error(err)
}
