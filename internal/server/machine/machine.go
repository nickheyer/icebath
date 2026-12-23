package machine

import (
	"context"
	"math"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/server"
	machinev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/machine/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/machine/v1/machinev1connect"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

type service struct{}

// Register mounts the Connect MachineService on host. Its answer is the same for every profile because hardware and the OS account
// belong to the host.
func Register(host *server.Server) {
	host.Register(service{})
}

func (service) Mount(services *connect.Server) {
	machinev1connect.RegisterMachineServiceHandler(services, service{})
}

func (service) Facts(context.Context, *machinev1.FactsRequest) (*machinev1.FactsResponse, error) {
	return Facts(), nil
}

// Facts measures this machine: OS, architecture, CPU, memory, GPU class, NVIDIA platform and the account's first UI language.
func Facts() *machinev1.FactsResponse {
	host := proc.ReadHost()
	platform := proc.NvidiaPlatform()
	wsl, contained := proc.WSL(), proc.Contained()
	measured := &machinev1.Machine{OsFamily: host.OS, OsRelease: proc.OSRelease(), CpuModel: host.CPUModel, Vendor: host.CPUVendor,
		Wsl: &wsl, Container: &contained}
	if host.NativeArch != "unknown" {
		measured.NativeArch = host.NativeArch
	}
	if host.RAM > 0 {
		gib := int64(math.Round(float64(host.RAM) / (1 << 30)))
		measured.RamGb = &gib
	}
	if host.GPUClass != proc.GPUUnknown {
		measured.GpuClass = host.GPUClass
	}
	return &machinev1.FactsResponse{Machine: measured, MachineKind: proc.MachineKind(host.OS, platform), HasNvidiaGpu: host.GPUClass == proc.NVIDIA,
		NvidiaPlatform: platform, Locale: proc.Locale()}
}
