package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// failedWith invokes fail on err and returns the resulting HTTP status, headers, and JSON error object.
func failedWith(t *testing.T, err error) (int, http.Header, map[string]any) {
	t.Helper()
	recorder := httptest.NewRecorder()
	fail(recorder, err)
	var body struct {
		Error map[string]any `json:"error"`
	}
	if decodeErr := json.Unmarshal(recorder.Body.Bytes(), &body); decodeErr != nil || body.Error == nil {
		t.Fatalf("invalid error payload for %v: %q", err, recorder.Body.String())
	}
	return recorder.Code, recorder.Header(), body.Error
}

// crossed simulates a Connect error transmitted across an RPC boundary (preserving code, message, and details without Go error chain).
func crossed(t *testing.T, err error) error {
	t.Helper()
	local, ok := errors.AsType[*connect.Error](err)
	if !ok {
		t.Fatalf("expected *connect.Error in %v", err)
	}
	sent := connect.NewError(local.Code(), local.Message())
	for _, detail := range local.Details() {
		sent = sent.WithDetail(&connect.ErrorDetail{Type: detail.Type, Value: detail.Value})
	}
	return sent.WithRemote()
}

// TestRefusalsAnswerWithTheirReason verifies HTTP status, error type, code, field, detail, message, and Retry-After headers
// for local and remote session store refusals.
func TestRefusalsAnswerWithTheirReason(t *testing.T) {
	cases := []struct {
		reason string
		status int
		kind   string
		retry  string
	}{
		{fault.ReasonInvalidParams, http.StatusBadRequest, invalidRequest, ""},
		{fault.ReasonPermissionDenied, http.StatusForbidden, invalidRequest, ""},
		{fault.ReasonNotFound, http.StatusNotFound, notFound, ""},
		{fault.ReasonSessionDeleted, http.StatusGone, invalidRequest, ""},
		{fault.ReasonQueueFull, http.StatusTooManyRequests, rateLimited, ""},
		{fault.ReasonStorageUnavailable, http.StatusServiceUnavailable, serverError, "1"},
		{fault.ReasonChainMoved, http.StatusServiceUnavailable, serverError, "1"},
		{fault.ReasonAdmissionConflict, http.StatusConflict, invalidRequest, ""},
		{fault.ReasonAdmissionStarted, http.StatusConflict, invalidRequest, ""},
		{fault.ReasonOwnershipConflict, http.StatusConflict, invalidRequest, ""},
		{fault.ReasonRevisionConflict, http.StatusConflict, invalidRequest, ""},
		{fault.ReasonCoordinationRequired, http.StatusConflict, invalidRequest, ""},
		{fault.ReasonSessionBusy, http.StatusConflict, invalidRequest, ""},
		{fault.ReasonSessionIdle, http.StatusConflict, invalidRequest, ""},
		{fault.ReasonSessionPinned, http.StatusConflict, invalidRequest, ""},
		{fault.ReasonStaleEpoch, http.StatusConflict, invalidRequest, ""},
		{fault.ReasonStaleGeneration, http.StatusConflict, invalidRequest, ""},
		{fault.ReasonUnknownExecution, http.StatusConflict, invalidRequest, ""},
		{fault.ReasonProducerNotStarted, http.StatusConflict, invalidRequest, ""},
		{fault.ReasonWorkerNotLive, http.StatusConflict, invalidRequest, ""},
		{fault.ReasonUnsupportedProducer, http.StatusConflict, invalidRequest, ""},
		{"unlisted_code", http.StatusConflict, invalidRequest, ""},
	}
	for _, c := range cases {
		refusal := fault.Refuse(c.reason, "session_id", "s1 refused the request")
		for _, err := range []error{fmt.Errorf("admit: %w", refusal), fmt.Errorf("call: %w", crossed(t, refusal))} {
			status, headers, told := failedWith(t, err)
			if status != c.status || told["type"] != c.kind || told["code"] != c.reason || told["param"] != nil {
				t.Errorf("%s (%v) returned %d %v %v %v, want %d %s %s", c.reason, err, status, told["type"], told["code"], told["param"],
					c.status, c.kind, c.reason)
			}
			if told["field"] != "session_id" || told["detail"] != "s1 refused the request" {
				t.Errorf("%s (%v) returned field=%v detail=%v", c.reason, err, told["field"], told["detail"])
			}
			if told["message"] != refusal.Error() {
				t.Errorf("%s (%v) returned message %q, want %q", c.reason, err, told["message"], refusal.Error())
			}
			if got := headers.Get("Retry-After"); got != c.retry {
				t.Errorf("%s (%v) returned Retry-After %q, want %q", c.reason, err, got, c.retry)
			}
		}
	}

	typed := []struct {
		err    error
		status int
		code   string
		field  string
	}{
		{&fault.Stale{Kind: fault.StaleEpoch, Entity: "authority", Field: "epoch", Detail: "epoch 3 is retired"}, http.StatusConflict,
			fault.ReasonStaleEpoch, "epoch"},
		{&fault.UnknownExecution{Entity: "session", ID: "s1", Field: "admission"}, http.StatusConflict, fault.ReasonUnknownExecution,
			"admission"},
		{&fault.ProofRejected{Entity: "worker_execution", ID: "w1", Field: "proof"}, http.StatusForbidden, fault.ReasonPermissionDenied,
			"proof"},
		{&fault.Retired{Session: "s1"}, http.StatusGone, fault.ReasonSessionDeleted, ""},
		{&fault.Retired{Session: "s1", Reason: fault.ReasonNotFound}, http.StatusNotFound, fault.ReasonNotFound, ""},
		{&fault.HandoffUnsettled{Reason: fault.ReasonSessionBusy}, http.StatusConflict, fault.ReasonSessionBusy, ""},
		{fault.Busy(fault.CompressionInProgress("s1")), http.StatusConflict, fault.ReasonSessionBusy, "compression"},
	}
	for _, c := range typed {
		status, _, told := failedWith(t, c.err)
		if status != c.status || told["code"] != c.code || told["message"] != c.err.Error() {
			t.Errorf("%v returned %d %v %q, want %d %s", c.err, status, told["code"], told["message"], c.status, c.code)
		}
		if field, has := told["field"]; c.field == "" && has || c.field != "" && field != c.field {
			t.Errorf("%v returned field %v, want %q", c.err, field, c.field)
		}
	}
	if _, _, told := failedWith(t, fault.Refuse(fault.ReasonSessionBusy, "", "")); told["field"] != nil || told["detail"] != nil {
		t.Errorf("refusal without field or detail returned %v", told)
	}
}

// TestStoreFailuresAnswerUnavailable verifies that session store failures return 503 storage_unavailable with Retry-After: 1
// and never expose the raw driver error.
func TestStoreFailuresAnswerUnavailable(t *testing.T) {
	driver := errors.New("database is locked")
	full := &fault.StoreError{Kind: fault.ErrDiskFull, Err: driver}
	failures := []struct {
		err     error
		message string
	}{
		{fault.Contention("The session database is busy with another writer, so nothing was saved.", driver),
			"The session database is busy with another writer, so nothing was saved."},
		{fmt.Errorf("save: %w", full), full.Error()},
		{&fault.StoreError{Kind: fault.ErrQuarantined}, fault.ErrQuarantined.Error()},
		{&fault.StoreError{Kind: fault.ErrUnavailable}, fault.ErrUnavailable.Error()},
		{&fault.StoreError{Kind: fault.ErrDeletedWAL}, fault.ErrDeletedWAL.Error()},
		{&fault.Drift{Err: driver}, fault.ErrDrift.Error()},
		{fault.ErrUnavailable.With("The session database cannot be opened."), "The session database cannot be opened."},
	}
	for _, c := range failures {
		status, headers, told := failedWith(t, c.err)
		if status != http.StatusServiceUnavailable || told["type"] != serverError || told["code"] != fault.ReasonStorageUnavailable ||
			headers.Get("Retry-After") != "1" {
			t.Errorf("%v returned %d %v %v with Retry-After=%q", c.err, status, told["type"], told["code"], headers.Get("Retry-After"))
		}
		if told["message"] != c.message || told["field"] != nil || told["detail"] != nil {
			t.Errorf("%v returned %v, want message %q", c.err, told, c.message)
		}
	}
}

// TestOtherFailuresKeepTheirAnswer verifies standard API failures, plain errors, and secret redaction in error messages.
func TestOtherFailuresKeepTheirAnswer(t *testing.T) {
	status, headers, told := failedWith(t, missing("route_not_found", "No route matches %s.", "/v1/nowhere"))
	if status != http.StatusNotFound || told["type"] != notFound || told["code"] != "route_not_found" ||
		told["message"] != "No route matches /v1/nowhere." || headers.Get("Retry-After") != "" {
		t.Errorf("missing route returned %d %v", status, told)
	}
	if _, has := told["field"]; has {
		t.Errorf("missing route unexpectedly included field: %v", told)
	}
	limited := &failure{Status: http.StatusTooManyRequests, Kind: rateLimited, Code: "rate_limit_exceeded", Param: "model",
		Message: "Too many requests.", Headers: map[string]string{"Retry-After": "7"}}
	if status, headers, told := failedWith(t, limited); status != http.StatusTooManyRequests || told["param"] != "model" ||
		headers.Get("Retry-After") != "7" {
		t.Errorf("rate-limited failure returned %d %v with Retry-After=%q", status, told, headers.Get("Retry-After"))
	}
	if status, _, told := failedWith(t, errors.New("The worker stopped.")); status != http.StatusInternalServerError ||
		told["type"] != serverError || told["code"] != "internal_error" || told["message"] != "The worker stopped." {
		t.Errorf("plain error returned %d %v", status, told)
	}

	secret := "ghp_" + strings.Repeat("a1", 18)
	for _, err := range []error{
		errors.New("The provider rejected key " + secret + "."),
		fault.Contention("The store at "+secret+" is busy.", nil),
	} {
		if _, _, told := failedWith(t, err); strings.Contains(fmt.Sprint(told["message"]), secret) {
			t.Errorf("%v leaked secret in %q", err, told["message"])
		}
	}
}
