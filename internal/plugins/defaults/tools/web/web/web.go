package web

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/web"
)

// What reads pages for every feature the way the page reading tool does, such as an @url of a message. It brings no backends of its own
type reading struct {
	web.Reader
}

func (reading) Backends(*config.Config) []web.Backend { return nil }

func Register(registry *web.Registry, reader web.Reader) {
	registry.Register(reading{Reader: reader})
}
