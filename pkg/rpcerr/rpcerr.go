// Package rpcerr turns a failed service call into the sentence a user reads. A refusal from a service already carries a message in
// the language its request asked for, so that message is used alone, without the code beside it. Any other error is worded in the
// language given. The package draws nothing, so servers, commands and every client word a failure the same way.
package rpcerr

import (
	"context"
	"errors"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/pkg/lang"
)

// Reason words an error for the user a context speaks to. It uses the language set on the context, and English when the context does
// not set a language.
func Reason(ctx context.Context, err error) string {
	return In(lang.Of(ctx), err)
}

// In words an error in one language. A refusal from a service gives its message alone, and any other error gives its text in that
// language.
func In(l *lang.Language, err error) string {
	if failure, ok := errors.AsType[*connect.Error](err); ok {
		return failure.Message()
	}
	return l.Error(err)
}
