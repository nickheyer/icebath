package config

import (
	"errors"
	"path/filepath"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// EnvWritable says why name may not be written to the profile's .env file: it is no valid variable name, or it controls how icebath
// starts, where it keeps its files or its security policy. It returns nil when name may be written. EnvLock says whether an administrator
// or a package manager holds it.
func (c *Config) EnvWritable(name string) error {
	return c.envWritable(name, c.EnvPath())
}

// EnvLock returns the lock that keeps name from being changed or removed in the profile's .env file, or nil when nothing holds it.
func (c *Config) EnvLock(name string) *LockedError {
	return c.envLock(name)
}

// UpdateEnv rewrites the profile's .env file as a whole under its lock, readable only by its owner. change gets the text the file holds,
// nil when the file is missing, and returns the text to keep. Nothing is written when change fails or returns the text it was given,
// and the variables the profile reads are read again afterwards.
func (c *Config) UpdateEnv(change func(old []byte) ([]byte, error)) error {
	c.readAgain()
	defer c.readAgain()
	path := c.EnvPath()
	if path == "" {
		return errors.New("Cannot determine which .env file to save because no profile is active.")
	}
	if c.Ignored() {
		return &IgnoredError{}
	}
	if profile := c.Profile(); profile != "" && profile != defaultProfile && !fsx.IsDir(filepath.Dir(path)) {
		return &GoneError{Profile: profile}
	}
	err := fsx.UpdateKeep(path, 0o600, c.othersKept(), change)
	c.forgetDotenv(c.Profile())
	return err
}
