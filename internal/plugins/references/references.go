package references

import "github.com/nickheyer/icebath/v2/internal/references"

func Register(host *references.References) *references.Registry {
	registry := new(references.Registry)
	host.Register(registry)
	return registry
}
