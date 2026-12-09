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

// Cells of a usage bar, and what fills them
const (
	barWidth = 10
	barFill  = "|"
	barEmpty = " "
)

// One quota window of an account, such as its session or its week
type UsageWindow struct {
	Label string
	// Share used in percent, nil when the provider didn't say
	Used *float64
	// When the window starts over, nil when not known
	Resets *time.Time
	// What to show when the reset is not known
	Detail string
	// Whether the window caps the whole account or one family of its models
	Model bool
}

// What a provider says of the limits of an account
type AccountUsage struct {
	// Kind of the provider asked
	Provider string
	// Where the reading came from, such as usage_api
	Source  string
	Fetched time.Time
	Title   string
	Plan    string
	Windows []UsageWindow
	// Lines of their own after the windows, such as a credit balance
	Details []string
	// Why the account's limits can't be read, empty when they could
	Unavailable string
	// Stable non secret id of the account, empty when not known
	Identity string
	// Windows shown as bars under the plan's name, as for a plan sold by its usage windows
	Bars bool
	// Raw is the decoded body the provider answered with, no headers and no credential, for an integration that reads a field the reading
	// does not carry. nil when the reading fetched no JSON body
	Raw map[string]any
}

// Available reports whether the reading says something of the account: a window or a line of its own, and no reason it can't be read
func (u *AccountUsage) Available() bool {
	return u != nil && (len(u.Windows) > 0 || len(u.Details) > 0) && u.Unavailable == ""
}

// Reading of an account fetched now, titled as account limits
func NewAccountUsage(provider, source string, windows []UsageWindow, details []string) *AccountUsage {
	return &AccountUsage{Provider: provider, Source: source, Fetched: time.Now().UTC(), Title: "Account limits", Windows: windows, Details: details}
}

// Window of the whole account
func AccountWindow(label string, used *float64, resets *time.Time, detail string) UsageWindow {
	return UsageWindow{Label: label, Used: used, Resets: resets, Detail: detail}
}

// Reading as the provider service sends it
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

// Reading the provider service sent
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

// Lines of the reading: bars under the plan's name for a plan sold by its windows, otherwise each window's share left and when it resets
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
		line := w.Label + ": Not known"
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
		lines = append(lines, "Not available: "+u.Unavailable)
	}
	return lines
}

// Plain stacked bars with no emoji or markdown, so their columns line up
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
		line := w.Label + strings.Repeat(" ", width-utf8.RuneCountInString(w.Label)) + "  Not known"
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
		lines = append(lines, "Not available: "+u.Unavailable)
	}
	return lines
}

func roundEven(v float64) int {
	return int(math.RoundToEven(v))
}

// Local time of a reset with the time left, now when it is past
func resetStamp(at time.Time) string {
	stamp := at.Local().Format("2006-01-02 15:04 MST")
	left := time.Until(at)
	if left <= 0 {
		return "now, at " + stamp
	}
	return "in " + roughly(left) + ", at " + stamp
}

// Bracketed bar whose filled cells show the share, never empty above nothing nor full below all of it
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

// Share used as a whole percent rounded down, a sliver reading as under one percent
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

// When a window starts over, as resets in a length of time in words. Resets soon once that is under a minute
func ResetsIn(at, now time.Time) string {
	left := at.Sub(now)
	if left < time.Minute {
		return "resets soon"
	}
	return "resets in " + roughly(left)
}

// Length of time in words, in its two largest units of days, hours and minutes, rounded down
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

// UsageTime reads a moment a usage answer states: a JSON number as seconds since the epoch, a text as an ISO 8601 time, one that names
// no zone being in UTC. false for anything else, for an empty text and for a moment outside the years 1 to 9999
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

// An error that carries the HTTP status a server answered with
type statusError interface {
	error
	HTTPStatus() int
}

// UsageFailure names why a usage read failed with no text a provider, a transport or a plugin chose, as that text can carry a credential
// no redaction recognizes: the HTTP status with its standard phrase, the sentence of a failure icebath worded itself, otherwise the Go
// types of the error and of each cause it wraps. Empty for no error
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
		// A context's own errors have a fixed text, and a wrapper fmt.Errorf makes names nothing of the cause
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

// Line of a failure that carries an HTTP status: its type, the status and the standard phrase of the status
func statusFailure(failure error, status int) string {
	return strings.TrimRight(fmt.Sprintf("%s: HTTP %d %s", typeName(failure), status, http.StatusText(status)), " ")
}

// Go type of an error with its package and without the pointer, such as net.OpError
func typeName(err error) string {
	return strings.TrimPrefix(fmt.Sprintf("%T", err), "*")
}
