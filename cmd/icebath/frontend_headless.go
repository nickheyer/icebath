//go:build headless

package main

import "github.com/nickheyer/icebath/v2/pkg/harness"

func newFrontend() harness.Frontend {
	return nil
}
