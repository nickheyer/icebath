package speak

import "github.com/nickheyer/icebath/v2/pkg/lang"

func windows() string {
	return lang.T("Only on Windows.").String() // want message "Only on Windows."
}
