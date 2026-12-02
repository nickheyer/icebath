//go:build linux && windows

package speak

import "github.com/nickheyer/icebath/v2/pkg/lang"

func never() string {
	return lang.T("Never built.").String() // want untyped
}
