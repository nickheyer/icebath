package server

import (
	"context"
	"fmt"
	"runtime"
	"slices"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	cuconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/cua"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/drivers"
	"github.com/lotekrelay/icebath/v2/internal/server"
	computerusev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/computeruse/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/computeruse/v1/computerusev1connect"
)

// Verbs is what ComputerUseService does, shared with /computer so the RPC and the slash command run the same code and answer with the
// same typed results.
type Verbs struct {
	driver  *cua.Driver
	catalog *drivers.Catalog
}

// NewVerbs returns the verbs for the built-in driver and for the drivers catalog finds for a profile.
func NewVerbs(driver *cua.Driver, catalog *drivers.Catalog) *Verbs {
	return &Verbs{driver: driver, catalog: catalog}
}

// other returns the selected driver when it is not the built-in cua-driver, and the error that says why that driver cannot be found.
func (v *Verbs) other(cfg *config.Config) (drivers.Driver, bool, error) {
	if drivers.Selected(cfg) == cuconfig.Cua {
		return drivers.Driver{}, false, nil
	}
	d, err := v.catalog.Active(cfg)
	return d, true, err
}

// Status reports the selected driver. For the built-in cua-driver that is its program, the version and runtime contract the program
// reports, whether its servers answer, and its macOS privacy permissions. For a driver an extension provides it is whether the driver
// can run and whether the extension runs.
func (v *Verbs) Status(ctx context.Context, cfg *config.Config) (*computerusev1.DriverStatus, error) {
	d, other, err := v.other(cfg)
	if !other {
		return v.driver.Status(ctx, cfg)
	}
	st := &computerusev1.DriverStatus{Name: drivers.Selected(cfg), Platform: runtime.GOOS, Supported: true}
	if err != nil {
		st.Problem = err.Error()
		return st, nil
	}
	st.Title, st.Extension, st.ExtensionTitle, st.Installed, st.Doctor = d.Title, d.Extension, d.From, true, d.Doctor != nil
	st.Ready = d.Available != nil && d.Available(ctx, cfg)
	if d.Running != nil {
		st.Running = computerusev1.Serving_SERVING_DOWN
		if d.Running(cfg) {
			st.Running = computerusev1.Serving_SERVING_UP
		}
	}
	return st, nil
}

// Health runs the selected driver's health checks, limited to the checks include names when it names any and without those skip
// names. A driver an extension provides without checks is checked for whether it can run.
func (v *Verbs) Health(ctx context.Context, cfg *config.Config, include, skip []string) (*computerusev1.DoctorResponse, error) {
	d, other, err := v.other(cfg)
	switch {
	case !other:
		return v.driver.Doctor(ctx, cfg, include, skip)
	case err != nil:
		return &computerusev1.DoctorResponse{Driver: drivers.Selected(cfg), Verdict: computerusev1.Verdict_VERDICT_UNAVAILABLE,
			Problem: err.Error()}, nil
	case d.Doctor != nil:
		return d.Doctor(ctx, cfg, include, skip)
	}
	return reach(ctx, cfg, d), nil
}

// reach is the health report for a driver an extension provides without checks: one check of whether the driver can run.
func reach(ctx context.Context, cfg *config.Config, d drivers.Driver) *computerusev1.DoctorResponse {
	check := &computerusev1.Check{Name: "available", Status: computerusev1.CheckStatus_CHECK_STATUS_PASS, Reported: "pass",
		Detail: fmt.Sprintf("The %s driver from the %s extension can run.", d.Title, d.From)}
	response := &computerusev1.DoctorResponse{Driver: d.Name, Verdict: computerusev1.Verdict_VERDICT_OK, Checks: []*computerusev1.Check{check}}
	if d.Available == nil || !d.Available(ctx, cfg) {
		response.Verdict = computerusev1.Verdict_VERDICT_FAILED
		check.Status, check.Reported = computerusev1.CheckStatus_CHECK_STATUS_FAIL, "fail"
		check.Detail = fmt.Sprintf("The %s driver from the %s extension cannot run right now.", d.Title, d.From)
		check.Fix = fmt.Sprintf("Check the %s extension with /extensions, or set %s to another driver.", d.From, cuconfig.Backend)
	}
	return response
}

// Permissions reports the selected driver's macOS privacy permissions and asks for nothing. Only the built-in cua-driver reports them.
func (v *Verbs) Permissions(ctx context.Context, cfg *config.Config) (*computerusev1.DriverPermissions, error) {
	if d, other, err := v.other(cfg); other {
		return unknown(cfg, d, err, "reports its permissions"), nil
	}
	return v.driver.Permissions(ctx, cfg)
}

// Grant asks macOS for each privacy permission the built-in driver lacks, and reports the permissions the driver has once the request
// ends.
func (v *Verbs) Grant(ctx context.Context, cfg *config.Config) (*computerusev1.DriverPermissions, error) {
	if d, other, err := v.other(cfg); other {
		return unknown(cfg, d, err, "asks macOS for permissions"), nil
	}
	return v.driver.Grant(ctx, cfg)
}

// unknown returns unknown permission states for a driver an extension provides, or for a selected driver icebath cannot find, with the
// reason in problem. does is what the built-in cua-driver does and other drivers do not, such as "reports its permissions".
func unknown(cfg *config.Config, d drivers.Driver, err error, does string) *computerusev1.DriverPermissions {
	state := computerusev1.PermissionState_PERMISSION_STATE_UNKNOWN
	p := &computerusev1.DriverPermissions{Driver: drivers.Selected(cfg), Accessibility: state, ScreenRecording: state, Capture: state}
	if err != nil {
		p.Problem = err.Error()
		return p
	}
	p.Problem = fmt.Sprintf("Only the built-in cua-driver %s. The selected driver is %s (%s), from the %s extension.", does, d.Title, d.Name,
		d.From)
	return p
}

// Drivers lists the drivers the profile can select, waiting for its extensions to start so their drivers are listed.
func (v *Verbs) Drivers(ctx context.Context, cfg *config.Config) *computerusev1.DriversResponse {
	listed := v.catalog.Settled(ctx, cfg)
	response := &computerusev1.DriversResponse{Selected: drivers.Selected(cfg)}
	if !slices.ContainsFunc(listed, func(d drivers.Driver) bool { return d.Name == response.Selected }) {
		if _, err := v.catalog.Active(cfg); err != nil {
			response.Problem = err.Error()
		}
	}
	for _, d := range listed {
		response.Drivers = append(response.Drivers, &computerusev1.DriverInfo{Name: d.Name, Title: d.Title, About: d.About,
			Available: d.Available(ctx, cfg), Builtin: d.Builtin(), Extension: d.Extension, Doctor: d.Doctor != nil})
	}
	return response
}

type service struct {
	config *config.Config
	verbs  *Verbs
	// Answers of the Grant requests that carried a request ID
	granted server.Receipts[*computerusev1.DriverPermissions]
}

// Register adds ComputerUseService to registry, answering each call with verbs for the profile it names.
func Register(registry *server.Registry, cfg *config.Config, verbs *Verbs) {
	registry.Register(&service{config: cfg, verbs: verbs})
}

// Mount serves ComputerUseService on services.
func (s *service) Mount(services *connect.Server) {
	computerusev1connect.RegisterComputerUseServiceHandler(services, s)
}

// Guards keeps Grant to the user's own word: letting the driver see and operate every app lowers a protection on the server's computer,
// so an agent process never calls it, and a program nothing shows to be the user's waits for /confirm.
func (s *service) Guards() map[string]string {
	return map[string]string{computerusev1connect.ComputerUseServiceGrantProcedure: server.CanLower}
}

// Status reports the selected driver for the profile the request names.
func (s *service) Status(ctx context.Context, request *computerusev1.StatusRequest) (*computerusev1.DriverStatus, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.Status(ctx, cfg)
}

// Doctor runs the selected driver's health checks for the profile the request names.
func (s *service) Doctor(ctx context.Context, request *computerusev1.DoctorRequest) (*computerusev1.DoctorResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.Health(ctx, cfg, request.GetInclude(), request.GetSkip())
}

// Permissions reports the selected driver's macOS privacy permissions for the profile the request names.
func (s *service) Permissions(ctx context.Context, request *computerusev1.PermissionsRequest) (*computerusev1.DriverPermissions, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.Permissions(ctx, cfg)
}

// Grant asks macOS for each permission the built-in driver lacks, for the profile the request names.
func (s *service) Grant(ctx context.Context, request *computerusev1.GrantRequest) (*computerusev1.DriverPermissions, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.granted.Once(ctx, cfg.Profile(), id, func() (*computerusev1.DriverPermissions, error) {
		if id != "" {
			// The first request waits out the system's prompt when its caller goes away, so a repeat reads what the person granted.
			return s.verbs.Grant(context.WithoutCancel(ctx), cfg)
		}
		return s.verbs.Grant(ctx, cfg)
	})
}

// Drivers lists the drivers the profile can select, waiting for its extensions to start so their drivers are listed.
func (s *service) Drivers(ctx context.Context, request *computerusev1.DriversRequest) (*computerusev1.DriversResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.Drivers(ctx, cfg), nil
}
