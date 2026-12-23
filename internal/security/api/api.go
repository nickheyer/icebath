package api

import (
	"errors"
	"net/http"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/api"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
	securityserver "github.com/lotekrelay/icebath/v2/internal/security/server"
)

// Register adds HTTP API endpoints for security reports, audits, repairs, and dismissals.
func Register(host *api.API, audit *security.Security) {
	host.Register(routes{security: audit})
}

type routes struct {
	security *security.Security
}

// Routes returns the HTTP routes of the security audit: the report, an audit, repairs and dismissals.
func (r routes) Routes() []api.Route {
	return []api.Route{
		{Name: "security_report", Method: http.MethodGet, Path: "/api/security", Handle: r.report},
		{Name: "security_audit", Method: http.MethodPost, Path: "/api/security/audit", Handle: r.audit},
		{Name: "security_repair", Method: http.MethodPost, Path: "/api/security/repair", Handle: r.repair},
		{Name: "security_dismiss", Method: http.MethodPost, Path: "/api/security/dismiss", Handle: r.dismiss},
	}
}

// answer wraps a security report with threshold evaluation and per-severity open counts.
type answer struct {
	security.Report
	Failed   bool           `json:"failed"`
	Standing map[string]int `json:"standing"`
}

func answered(report security.Report, threshold security.Severity) answer {
	standing := map[string]int{}
	for severity, n := range report.Counts() {
		standing[severity.String()] = n
	}
	return answer{Report: report, Failed: report.Failed(threshold), Standing: standing}
}

// refused writes a 400 Bad Request JSON error response.
func refused(w http.ResponseWriter, message string) {
	api.Write(w, http.StatusBadRequest, map[string]any{"error": message})
}

// threshold parses fail_on, defaulting to Critical when empty and writing a 400 response if invalid.
func threshold(w http.ResponseWriter, word string) (security.Severity, bool) {
	severity, err := securityserver.Threshold(strings.TrimSpace(word))
	if err != nil {
		refused(w, "fail_on must be critical, high, medium, or low, not "+word+".")
		return 0, false
	}
	return severity, true
}

// report returns the latest audit report, running a new audit first if missing or requested via audit=true.
func (r routes) report(w http.ResponseWriter, req *http.Request, cfg *config.Config) error {
	query := req.URL.Query()
	fail, ok := threshold(w, query.Get("fail_on"))
	if !ok {
		return nil
	}
	report, kept := r.security.Last(cfg)
	if !kept || api.Flag(query.Get("audit"), false) {
		var skip []string
		for _, name := range strings.Split(query.Get("skip"), ",") {
			if name = strings.TrimSpace(name); name != "" {
				skip = append(skip, name)
			}
		}
		var err error
		how := security.Audit{Skip: skip, Offline: api.Flag(query.Get("offline"), false)}
		if report, err = r.security.Audit(req.Context(), cfg, how); err != nil {
			return err
		}
	}
	api.Write(w, http.StatusOK, answered(report, fail))
	return nil
}

// audit runs a new security audit with optional skip and offline filters.
func (r routes) audit(w http.ResponseWriter, req *http.Request, cfg *config.Config) error {
	var body struct {
		Skip    []string `json:"skip"`
		Offline any      `json:"offline"`
		FailOn  string   `json:"fail_on"`
	}
	if req.ContentLength != 0 {
		if err := api.Decode(w, req, &body); err != nil {
			return err
		}
	}
	fail, ok := threshold(w, body.FailOn)
	if !ok {
		return nil
	}
	report, err := r.security.Audit(req.Context(), cfg, security.Audit{Skip: body.Skip, Offline: api.Flag(body.Offline, false)})
	if err != nil {
		return err
	}
	api.Write(w, http.StatusOK, answered(report, fail))
	return nil
}

// repair applies automatic fixes for the given finding IDs (or all fixable findings) and returns the updated report.
func (r routes) repair(w http.ResponseWriter, req *http.Request, cfg *config.Config) error {
	var body struct {
		IDs    []string `json:"ids"`
		FailOn string   `json:"fail_on"`
	}
	if req.ContentLength != 0 {
		if err := api.Decode(w, req, &body); err != nil {
			return err
		}
	}
	fail, ok := threshold(w, body.FailOn)
	if !ok {
		return nil
	}
	repaired, report, err := securityserver.Repair(req.Context(), r.security, cfg, body.IDs, "Repairing security findings")
	if refusedBy(w, err) {
		return nil
	}
	if err != nil {
		return err
	}
	done := make([]map[string]string, 0, len(repaired))
	for _, one := range repaired {
		done = append(done, map[string]string{"id": one.ID, "title": one.Title, "said": one.Said, "failure": one.Failure})
	}
	api.Write(w, http.StatusOK, map[string]any{"repaired": done, "report": answered(report, fail)})
	return nil
}

// dismiss marks finding IDs as dismissed (or restores them when restore=true).
func (r routes) dismiss(w http.ResponseWriter, req *http.Request, cfg *config.Config) error {
	var body struct {
		IDs     []string `json:"ids"`
		Restore any      `json:"restore"`
		FailOn  string   `json:"fail_on"`
	}
	if err := api.Decode(w, req, &body); err != nil {
		return err
	}
	if len(body.IDs) == 0 {
		refused(w, "Specify finding IDs from the report in ids.")
		return nil
	}
	fail, ok := threshold(w, body.FailOn)
	if !ok {
		return nil
	}
	report, err := securityserver.Dismiss(req.Context(), r.security, cfg, body.IDs, api.Flag(body.Restore, false), "Dismissing security findings")
	if refusedBy(w, err) {
		return nil
	}
	if err != nil {
		return err
	}
	api.Write(w, http.StatusOK, answered(report, fail))
	return nil
}

// refusedBy writes the response for a refused repair or dismissal and reports whether err was one: 403 for a caller who may not lower a
// protection, 400 for a finding no check reports.
func refusedBy(w http.ResponseWriter, err error) bool {
	if _, unknown := errors.AsType[*security.UnknownError](err); unknown {
		refused(w, err.Error())
		return true
	}
	if denied, ok := errors.AsType[*connect.Error](err); ok && denied.Code() == connect.CodePermissionDenied {
		api.Write(w, http.StatusForbidden, map[string]any{"error": denied.Message()})
		return true
	}
	return false
}
