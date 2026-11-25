package doctor

import "github.com/nickheyer/icebath/internal/doctor"

func Register(host *doctor.Doctor) *doctor.Registry {
	registry := new(doctor.Registry)
	host.Register(registry)
	return registry
}
