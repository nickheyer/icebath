//go:build guardtag

package speak

import "github.com/nickheyer/icebath/pkg/lang"

func tagged() string {
	return lang.T("Tagged.").String() // want message "Tagged."
}
