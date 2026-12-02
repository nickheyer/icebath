package doctor

import "github.com/nickheyer/icebath/v2/internal/doctor"

func Register(host *doctor.Doctor) *doctor.Registry {
	registry := new(doctor.Registry)
	host.Register(registry)
	return registry
}
