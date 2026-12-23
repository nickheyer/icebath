//go:build ignore

// Says a message as a program of its own beside the package, which the build tag ignore keeps out of it
package main

import "github.com/lotekrelay/icebath/v2/pkg/lang"

func main() {
	println(lang.T("Generated.").String()) // want message "Generated."
}
