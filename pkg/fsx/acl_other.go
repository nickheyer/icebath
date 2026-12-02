//go:build !windows

package fsx

import (
	"errors"
	"os"
)

// Whether this process runs elevated, which only Windows tells apart from running as its user: never here
func Elevated() bool {
	return false
}

// Looks at a tree as the repair of Windows access needs, which only Windows has
func Survey(string, int) (string, []Seen, error) {
	return "", nil, errors.New("Only Windows keeps who may use a file in access lists the repair looks at.")
}

// Gives the entry back to the user of this process, which only an elevated run of Windows takes away: nothing here
func Give(string) error {
	return nil
}

// Makes the folder and those missing above it with the mode, which belong to the user of this process here
func MakeUserDir(path string, mode os.FileMode) error {
	return os.MkdirAll(path, mode)
}

// Repairs the access to a tree an elevated run of Windows took, which no run here takes: nothing to do
func RepairTree(string) (Repair, error) {
	return Repair{}, nil
}
