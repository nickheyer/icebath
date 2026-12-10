package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/pkg/clock"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Usage bar rendering constants.
const (
	barWidth = 10
	barFill  = "|"
	barEmpty = " "
)

// UsageWindow describes a single quota window for an account (such as session or weekly limits).
type UsageWindow struct {
	Label string
	// Used is the percentage consumed, or nil if unknown.
	Used *float64
	// Resets is the reset timestamp, or nil if unknown.
	Resets *time.Time
	// Detail is fallback text shown when Resets is nil.
	Detail string
	// Model indicates the window applies only to a specific model family rather than the whole account.
	Model bool
}

// AccountUsage holds account-level quota and usage state returned by a provider.
type AccountUsage struct {
	// Provider is the provider spec name.
	Provider string
	// Source identifies the usage source (e.g. usage_api).
	Source  string
	Fetched time.Time
	Title   string
	Plan    string
	Windows []UsageWindow
	// Details holds extra summary lines (such as credit balance).
	Details []string
	// Unavailable explains why usage could not be read, or empty on success.
	Unavailable string
	// Identity is a stable non-secret account identifier, or empty if unknown.
	Identity string
	// Bars renders windows as aligned progress bars under the plan title.
	Bars bool
	// Raw holds the decoded JSON response body (without headers or credentials), or nil if unavailable.
	Raw map[string]any
}

// Available reports whether u contains usable quota windows or details without an Unavailable error.
func (u *AccountUsage) Available() bool {
	return u != nil && (len(u.Windows) > 0 || len(u.Details) > 0) && u.Unavailable == ""
}

// NewAccountUsage constructs an AccountUsage snapshot stamped at the current UTC time.
func NewAccountUsage(provider, source string, windows []UsageWindow, details []string) *AccountUsage {
	return &AccountUsage{Provider: provider, Source: source, Fetched: time.Now().UTC(), Title: "Account limits", Windows: windows, Details: details}
}

// AccountWindow constructs an account-wide UsageWindow.
func AccountWindow(label string, used *float64, resets *time.Time, detail string) UsageWindow {
	return UsageWindow{Label: label, Used: used, Resets: resets, Detail: detail}
}

// Message converts u into its protobuf representation.
func (u *AccountUsage) Message() *providerv1.AccountUsage {
	message := &providerv1.AccountUsage{Provider: u.Provider, Source: u.Source, Title: u.Title, Plan: u.Plan, Fetched: timestamppb.New(u.Fetched),
		Details: u.Details, Unavailable: u.Unavailable, Bars: u.Bars}
	for _, window := range u.Windows {
		w := &providerv1.UsageWindow{Label: window.Label, Used: window.Used, Detail: window.Detail, Model: window.Model}
		if window.Resets != nil {
			w.Resets = timestamppb.New(*window.Resets)
		}
		message.Windows = append(message.Windows, w)
	}
	if u.Raw != nil {
		if raw, err := json.Marshal(u.Raw); err == nil {
			message.RawJson = string(raw)
		}
	}
	return message
}

// UsageOf converts a protobuf AccountUsage into AccountUsage.
func UsageOf(message *providerv1.AccountUsage) *AccountUsage {
	u := &AccountUsage{Provider: message.GetProvider(), Source: message.GetSource(), Fetched: message.GetFetched().AsTime(), Title: message.GetTitle(),
		Plan: message.GetPlan(), Details: message.GetDetails(), Unavailable: message.GetUnavailable(), Bars: message.GetBars()}
	if raw := message.GetRawJson(); raw != "" {
		if err := json.Unmarshal([]byte(raw), &u.Raw); err != nil {
			u.Raw = nil
		}
	}
	for _, window := range message.GetWindows() {
		w := UsageWindow{Label: window.GetLabel(), Detail: window.GetDetail(), Model: window.GetModel()}
		if window.Used != nil {
			w.Used = new(window.GetUsed())
		}
		if window.GetResets() != nil {
			w.Resets = new(window.GetResets().AsTime())
		}
		u.Windows = append(u.Windows, w)
	}
	return u
}

// Lines formats account usage windows and details for display.
func (u *AccountUsage) Lines(markdown bool) []string {
	if u == nil {
		return nil
	}
	if u.Bars {
		return u.barLines()
	}
	bold := ""
	if markdown {
		bold = "**"
	}
	plan := ""
	if u.Plan != "" {
		plan = " · Plan: " + u.Plan
	}
	lines := []string{bold + u.Title + bold, "Provider: " + u.Provider + plan}
	for _, w := range u.Windows {
		line := w.Label + ": Unknown"
		if w.Used != nil {
			line = fmt.Sprintf("%s: %d%% left, %d%% used", w.Label, max(0, roundEven(100-*w.Used)), max(0, roundEven(*w.Used)))
		}
		switch {
		case w.Resets != nil:
			line += " · resets " + resetStamp(*w.Resets)
		case w.Detail != "":
			line += " · " + w.Detail
		}
		lines = append(lines, line)
	}
	lines = append(lines, u.Details...)
	if u.Unavailable != "" {
		lines = append(lines, "Unavailable: "+u.Unavailable)
	}
	return lines
}

// barLines formats usage windows as plain aligned ASCII bars without markdown.
func (u *AccountUsage) barLines() []string {
	lines := []string{u.Title, "Provider: " + u.Provider}
	if u.Plan != "" {
		lines = []string{u.Plan}
	}
	width := 0
	for _, w := range u.Windows {
		width = max(width, utf8.RuneCountInString(w.Label))
	}
	for _, w := range u.Windows {
		line := w.Label + strings.Repeat(" ", width-utf8.RuneCountInString(w.Label)) + "  Unknown"
		if w.Used != nil {
			used := min(max(*w.Used, 0), 100) / 100
			line = w.Label + strings.Repeat(" ", width-utf8.RuneCountInString(w.Label)) + "  " + Bar(used, barWidth) + "  " + PercentUsed(used) + " used"
		}
		switch {
		case w.Resets != nil:
			line += "  ·  " + ResetsIn(*w.Resets, time.Now())
		case w.Detail != "":
			line += "  ·  " + w.Detail
		}
		lines = append(lines, line)
	}
	lines = append(lines, u.Details...)
	if u.Unavailable != "" {
		lines = append(lines, "Unavailable: "+u.Unavailable)
	}
	return lines
}

func roundEven(v float64) int {
	return int(math.RoundToEven(v))
}

// resetStamp formats a reset timestamp with relative remaining time.
func resetStamp(at time.Time) string {
	stamp := at.Local().Format("2006-01-02 15:04 MST")
	left := time.Until(at)
	if left <= 0 {
		return "now, at " + stamp
	}
	return "in " + roughly(left) + ", at " + stamp
}

// Bar renders a bracketed ASCII progress bar for fraction in [0, 1], keeping partial fill distinct from empty and full.
func Bar(fraction float64, width int) string {
	fraction = min(max(fraction, 0), 1)
	filled := int(math.RoundToEven(fraction * float64(width)))
	if fraction > 0 && filled == 0 {
		filled = 1
	}
	if fraction < 1 && filled == width {
		filled = width - 1
	}
	return "[" + strings.Repeat(barFill, filled) + strings.Repeat(barEmpty, width-filled) + "]"
}

// PercentUsed formats fraction in [0, 1] as a rounded percentage string, reporting small positive fractions as "under 1%".
func PercentUsed(fraction float64) string {
	points := int64(math.Round(min(max(fraction, 0), 1)*10000*1e6) / 1e6)
	switch {
	case points <= 0:
		return "0%"
	case points < 100:
		return "under 1%"
	}
	return fmt.Sprintf("%d%%", points/100)
}

// ResetsIn formats the duration until at relative to now.
func ResetsIn(at, now time.Time) string {
	left := at.Sub(now)
	if left < time.Minute {
		return "resets soon"
	}
	return "resets in " + roughly(left)
}

// roughly formats d using its two largest units among days, hours, and minutes.
func roughly(d time.Duration) string {
	days, hours, minutes := int(d/(24*time.Hour)), int(d%(24*time.Hour)/time.Hour), int(d%time.Hour/time.Minute)
	pair := func(big int, bigName string, small int, smallName string) string {
		if small == 0 {
			return strs.Count(big, bigName)
		}
		return strs.Count(big, bigName) + " and " + strs.Count(small, smallName)
	}
	switch {
	case days > 0:
		return pair(days, "day", hours, "hour")
	case hours > 0:
		return pair(hours, "hour", minutes, "minute")
	}
	return strs.Count(max(minutes, 1), "minute")
}

// UsageTime parses a usage timestamp from Unix epoch seconds or ISO 8601 text (UTC default).
func UsageTime(value any) (time.Time, bool) {
	switch v := value.(type) {
	case string:
		return clock.ISO(v, time.UTC)
	case json.Number:
		n, err := v.Float64()
		if err != nil {
			return time.Time{}, false
		}
		return epoch(n, false)
	case float64:
		return epoch(v, false)
	case float32:
		return epoch(float64(v), false)
	case int:
		return epoch(float64(v), false)
	case int64:
		return epoch(float64(v), false)
	}
	return time.Time{}, false
}

type statusError interface {
	error
	HTTPStatus() int
}

// UsageFailure summarizes a usage fetch error without exposing provider message text that might contain unredacted credentials.
func UsageFailure(err error) string {
	if err == nil {
		return ""
	}
	if failure, ok := errors.AsType[*APIError](err); ok && failure.StatusCode > 0 {
		return statusFailure(failure, failure.StatusCode)
	}
	if failure, ok := errors.AsType[statusError](err); ok && failure.HTTPStatus() > 0 {
		return statusFailure(failure, failure.HTTPStatus())
	}
	if failure, ok := errors.AsType[*APIError](err); ok && failure.Own {
		return failure.Error()
	}
	var names []string
	for cause := err; cause != nil; cause = errors.Unwrap(cause) {
		// Context errors have fixed messages; skip fmt.wrapError wrappers to preserve the underlying cause type.
		switch name := typeName(cause); {
		case cause == context.DeadlineExceeded, cause == context.Canceled:
			names = append(names, cause.Error())
		case name != "fmt.wrapError" && name != "fmt.wrapErrors":
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return typeName(err)
	}
	return strings.Join(names, ": ")
}

// statusFailure formats an HTTP status error summary.
func statusFailure(failure error, status int) string {
	return strings.TrimRight(fmt.Sprintf("%s: HTTP %d %s", typeName(failure), status, http.StatusText(status)), " ")
}

// typeName returns the Go type name of err without a leading pointer asterisk.
func typeName(err error) string {
	return strings.TrimPrefix(fmt.Sprintf("%T", err), "*")
}
