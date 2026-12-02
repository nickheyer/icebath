package speak

import "github.com/nickheyer/icebath/pkg/lang"

func windows() string {
	return lang.T("Only on Windows.").String() // want message "Only on Windows."
}
