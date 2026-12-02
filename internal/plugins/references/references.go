package references

import "github.com/nickheyer/icebath/internal/references"

func Register(host *references.References) *references.Registry {
	registry := new(references.Registry)
	host.Register(registry)
	return registry
}
