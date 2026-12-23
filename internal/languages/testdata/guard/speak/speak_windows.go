package speak

import "github.com/lotekrelay/icebath/v2/pkg/lang"

func windows() string {
	return lang.T("Only on Windows.").String() // want message "Only on Windows."
}
