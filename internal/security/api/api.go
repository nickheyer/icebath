package api

import (
	"net/http"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/api"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/security"
	securityserver "github.com/nickheyer/icebath/v2/internal/security/server"
)

// Programs reach the security audit over the HTTP API, as a pipeline checks an installation: the last report, an audit now, the repairs
// icebath can make and the dismissals, each answered as the report in JSON with whether it fails
func Register(host *api.API, audit *security.Security) {
	host.Register(routes{security: audit})
}

type routes struct {
	security *security.Security
}

func (r routes) Routes() []api.Route {
	return []api.Route{
		{Name: "security_report", Method: http.MethodGet, Path: "/api/security", Handle: r.report},
		{Name: "security_audit", Method: http.MethodPost, Path: "/api/security/audit", Handle: r.audit},
		{Name: "security_repair", Method: http.MethodPost, Path: "/api/security/repair", Handle: r.repair},
		{Name: "security_dismiss", Method: http.MethodPost, Path: "/api/security/dismiss", Handle: r.dismiss},
	}
}

// The report as the routes answer it: every part of it, whether a finding that stands is at least as serious as fail_on asked, and how
// many stand at each severity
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

// Answers what the request was refused for, with 400
func refused(w http.ResponseWriter, message string) {
	api.Write(w, http.StatusBadRequest, map[string]any{"error": message})
}

// The severity fail_on names, critical for none; false, with the request refused, for a word that names none
func threshold(w http.ResponseWriter, word string) (security.Severity, bool) {
	severity, err := securityserver.Threshold(strings.TrimSpace(word))
	if err != nil {
		refused(w, "fail_on takes critical, high, medium or low, not "+word+".")
		return 0, false
	}
	return severity, true
}

// The last report of the profile, an audit first when it was never audited or the request asks for one with audit, which offline and
// skip, a comma list of checks, shape as the route of an audit does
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

// Audits the profile now: skip names the checks left out, offline leaves out those that ask the network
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

// Puts right the findings of the ids, every one icebath can put right for none, answering what each repair came to and the audit after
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
	repaired, report, err := r.security.Repair(req.Context(), cfg, body.IDs)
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

// Dismisses the findings of the ids, or counts them again with restore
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
		refused(w, "Name the findings in ids, as the report gives them.")
		return nil
	}
	fail, ok := threshold(w, body.FailOn)
	if !ok {
		return nil
	}
	report, err := r.security.Dismiss(cfg, body.IDs, api.Flag(body.Restore, false))
	if err != nil {
		return err
	}
	api.Write(w, http.StatusOK, answered(report, fail))
	return nil
}
