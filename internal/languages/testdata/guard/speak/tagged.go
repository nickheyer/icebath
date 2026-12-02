//go:build guardtag

package speak

import "github.com/nickheyer/icebath/v2/pkg/lang"

func tagged() string {
	return lang.T("Tagged.").String() // want message "Tagged."
}
