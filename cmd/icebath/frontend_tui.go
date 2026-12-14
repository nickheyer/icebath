//go:build !headless

package main

import (
	kernelapp "github.com/nickheyer/icebath/v2/internal/kernel/app"
	"github.com/nickheyer/icebath/v2/pkg/harness"
)

func newFrontend() harness.Frontend {
	return kernelapp.New()
}
