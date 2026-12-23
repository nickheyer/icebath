package web

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/web"
)

// reading adapts web.Reader for the web backend registry without registering search/extract providers.
type reading struct {
	web.Reader
}

func (reading) Backends(*config.Config) []web.Backend { return nil }

func Register(registry *web.Registry, reader web.Reader) {
	registry.Register(reading{Reader: reader})
}
