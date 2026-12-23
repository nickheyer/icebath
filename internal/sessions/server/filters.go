package server

import (
	"context"
	"fmt"
	"maps"
	"math"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsconfig "github.com/lotekrelay/icebath/v2/internal/sessions/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Keys of the conditions a filter of sessions takes as text.
const (
	condIdle     = "idle"
	condTitle    = "title"
	condSource   = "source"
	condFolder   = "folder"
	condRecent   = "recent"
	condAfter    = "after"
	condBefore   = "before"
	condModel    = "model"
	condProvider = "provider"
	condBranch   = "branch"
	condEnded    = "ended"
	condUser     = "user"
	condChat     = "chat"
	condKind     = "kind"
	condMessages = "messages"
	condTokens   = "tokens"
	condCalls    = "calls"
	condCost     = "cost"
	condArchived = "archived"
	condPinned   = "pinned"
	condRunning  = "running"
)

// rangeTakes says the text a count or amount condition takes.
const rangeTakes = "Enter a number or a range, such as 10, 10-200, 10+ for at least 10, or -200 for at most 200."

// archiveIdle is the idle text, in days, an archive filter starts with.
const archiveIdle = "14"

// keptDays is the retention, in days, a delete filter starts with and a prune with no condition keeps to when the profile's
// sessions.retention_days is 0.
const keptDays = 90

// shownTime is how a filter summary and a problem write a time.
const shownTime = "2006-01-02 15:04"

// endings lists the reasons a session ends for, as the choices of the ended condition.
func endings() []*sessionsv1.ConditionChoice {
	return []*sessionsv1.ConditionChoice{
		{Value: sessions.EndNewSession, Title: "New", Help: "Left for a new session"},
		{Value: sessions.EndCompression, Title: "Summarized", Help: "Continued in a new session with a summary"},
		{Value: sessions.EndReset, Title: "Reset", Help: "Reset in a chat app"},
		{Value: sessions.EndSwitch, Title: "Switched", Help: "Left for another session in a chat app"},
		{Value: sessions.EndIdle, Title: "Idle", Help: "Sat idle too long in a chat app"},
		{Value: sessions.EndDaily, Title: "Daily", Help: "Started over for the day in a chat app"},
		{Value: sessions.EndSuspended, Title: "Suspended", Help: "Suspended in a chat app"},
		{Value: sessions.EndResumeExpired, Title: "Expired", Help: "Waited too long to be resumed"},
		{Value: sessions.EndDisbanded, Title: "Disbanded", Help: "Room was disbanded"},
		{Value: sessions.EndImported, Title: "Imported", Help: "Imported from another agent"},
	}
}

// keptFor returns the retention of cfg's profile in whole days, or keptDays when the profile keeps sessions forever.
func keptFor(cfg *config.Config) int {
	if cfg == nil {
		return keptDays
	}
	if days := int(cfg.GetDuration(sessionsconfig.RetentionDays) / (24 * time.Hour)); days > 0 {
		return days
	}
	return keptDays
}

// conditions returns the conditions of use, the ones most filters set first, with the text each starts with for cfg's profile.
func conditions(cfg *config.Config, use sessionsv1.FilterUse) []*sessionsv1.Condition {
	kinds := struct{ text, time, count, amount, choice, folder, toggle sessionsv1.ConditionKind }{
		sessionsv1.ConditionKind_CONDITION_KIND_TEXT, sessionsv1.ConditionKind_CONDITION_KIND_TIME,
		sessionsv1.ConditionKind_CONDITION_KIND_RANGE, sessionsv1.ConditionKind_CONDITION_KIND_AMOUNT,
		sessionsv1.ConditionKind_CONDITION_KIND_CHOICE, sessionsv1.ConditionKind_CONDITION_KIND_FOLDER,
		sessionsv1.ConditionKind_CONDITION_KIND_SWITCH}
	idle := ""
	switch use {
	case sessionsv1.FilterUse_FILTER_USE_DELETE:
		idle = strconv.Itoa(keptFor(cfg))
	case sessionsv1.FilterUse_FILTER_USE_ARCHIVE:
		idle = archiveIdle
	}
	out := []*sessionsv1.Condition{
		{Key: condIdle, Title: "Idle", Kind: kinds.time, Value: idle,
			Help: "Sessions last used before this date, or idle for longer than this time. " + sessions.MomentHelp},
		{Key: condTitle, Title: "Title", Kind: kinds.text, Help: "Sessions whose title holds this text."},
		{Key: condSource, Title: "From", Kind: kinds.text, Help: "Sessions created or used on this surface, such as a chat app."},
		{Key: condFolder, Title: "Folder", Kind: kinds.folder, Help: "Sessions that ran in this folder or a folder inside it."},
		{Key: condRecent, Title: "Recent", Kind: kinds.time, Help: "Sessions used within this time, or since this date."},
		{Key: condAfter, Title: "After", Kind: kinds.time, Help: "Sessions started within this time, or since this date."},
		{Key: condBefore, Title: "Before", Kind: kinds.time, Help: "Sessions started longer ago than this, or before this date."},
		{Key: condModel, Title: "Model", Kind: kinds.text, Help: "Sessions whose model name holds this text."},
		{Key: condProvider, Title: "Provider", Kind: kinds.text, Help: "Sessions billed through this provider."},
		{Key: condBranch, Title: "Branch", Kind: kinds.text, Help: "Sessions whose Git branch name holds this text."},
		{Key: condEnded, Title: "Ended", Kind: kinds.choice, Choices: endings(), Help: "Sessions that ended this way."},
		{Key: condUser, Title: "User", Kind: kinds.text, Help: "Sessions of this user ID on a chat app."},
		{Key: condChat, Title: "Chat", Kind: kinds.text, Help: "Sessions of this chat or channel ID on a chat app."},
		{Key: condKind, Title: "Kind", Kind: kinds.text, Help: "Sessions of this chat kind, such as dm or group."},
		{Key: condMessages, Title: "Messages", Kind: kinds.count, Help: "A message count or range, such as 10-200."},
		{Key: condTokens, Title: "Tokens", Kind: kinds.count, Help: "A count or range of input and output tokens together."},
		{Key: condCalls, Title: "Calls", Kind: kinds.count, Help: "A tool call count or range, such as 10+ for at least 10 calls."},
		{Key: condCost, Title: "Cost", Kind: kinds.amount, Unit: "US dollars", Help: "An amount or range, such as 0.50-2."},
	}
	switch use {
	case sessionsv1.FilterUse_FILTER_USE_UNSPECIFIED, sessionsv1.FilterUse_FILTER_USE_DELETE:
		out = append(out,
			&sessionsv1.Condition{Key: condArchived, Title: "Archived", Kind: kinds.toggle, Value: "false", Help: "Include archived sessions."},
			&sessionsv1.Condition{Key: condPinned, Title: "Pinned", Kind: kinds.toggle, Value: "false", Help: "Include pinned sessions."})
	case sessionsv1.FilterUse_FILTER_USE_ARCHIVE:
		out = append(out, &sessionsv1.Condition{Key: condRunning, Title: "Running", Kind: kinds.toggle, Value: "false",
			Help: "Include sessions a live process runs now."})
	}
	return out
}

// Conditions lists the conditions of the use asked about, with the text each starts with for the profile.
func (s *service) Conditions(ctx context.Context, request *sessionsv1.ConditionsRequest) (*sessionsv1.ConditionsResponse, error) {
	cfg, err := s.profileConfig(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return &sessionsv1.ConditionsResponse{Conditions: conditions(cfg, request.GetUse())}, nil
}

// ParseFilter reads condition text into a filter for the profile asked about, reporting every problem at once.
func (s *service) ParseFilter(ctx context.Context, request *sessionsv1.ParseFilterRequest) (*sessionsv1.ParseFilterResponse, error) {
	cfg, err := s.profileConfig(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return parseFilter(cfg, request, time.Now()), nil
}

// parseFilter reads the condition text of request into a filter of cfg's profile as of now, following the rules of its use: a delete
// filter leaves out archived and pinned sessions unless their switches are on, an archive filter needs a condition besides idle, and an
// export filter with any condition also matches pinned and archived sessions. The filter is unset when any problem was found.
func parseFilter(cfg *config.Config, request *sessionsv1.ParseFilterRequest, now time.Time) *sessionsv1.ParseFilterResponse {
	values, use := request.GetValues(), request.GetUse()
	out := &sessionsv1.ParseFilterResponse{}
	problem := func(key, text string) {
		out.Problems = append(out.Problems, &sessionsv1.FilterProblem{Key: key, Error: text})
	}
	known := map[string]bool{}
	var keys []string
	for _, condition := range conditions(cfg, use) {
		known[condition.GetKey()] = true
		keys = append(keys, condition.GetKey())
	}
	for _, key := range slices.Sorted(maps.Keys(values)) {
		if !known[key] {
			problem(key, fmt.Sprintf("A filter here has no condition named %s. Use %s.", strs.Typed(key), strs.Or(keys)))
		}
	}
	zone := time.Local
	if named := strings.TrimSpace(request.GetZone()); named != "" {
		loaded, err := time.LoadLocation(named)
		if err != nil {
			problem("", fmt.Sprintf("Time zone %s is not known. Name one such as Europe/Berlin or UTC.", strs.Typed(named)))
		} else {
			zone = loaded
		}
	}
	text := func(key string) string {
		if !known[key] {
			return ""
		}
		return strings.TrimSpace(values[key])
	}
	profile := ""
	if cfg != nil {
		profile = cfg.Profile()
	}
	filter := &sessionsv1.Filter{Profile: profile, Title: text(condTitle), Source: text(condSource), Model: text(condModel),
		Provider: text(condProvider), Branch: text(condBranch), EndReason: text(condEnded), UserId: text(condUser), ChatId: text(condChat),
		ChatType: text(condKind)}
	if ended := filter.GetEndReason(); ended != "" && !slices.ContainsFunc(endings(), func(c *sessionsv1.ConditionChoice) bool {
		return c.GetValue() == ended
	}) {
		var choices []string
		for _, choice := range endings() {
			choices = append(choices, choice.GetValue())
		}
		problem(condEnded, fmt.Sprintf("Sessions do not end for %s. Use %s.", strs.Typed(ended), strs.Or(choices)))
	}
	if folder, err := folderOf(text(condFolder), request.GetBase()); err != "" {
		problem(condFolder, err)
	} else {
		filter.Directory = folder
	}
	for _, moment := range []struct {
		key  string
		into **timestamppb.Timestamp
	}{{condIdle, &filter.ActiveBefore}, {condRecent, &filter.ActiveAfter}, {condBefore, &filter.StartedBefore}, {condAfter, &filter.StartedAfter}} {
		raw := text(moment.key)
		if raw == "" {
			continue
		}
		at, ok := sessions.Moment(raw, now, zone)
		if !ok {
			problem(moment.key, fmt.Sprintf("%s is not a time. %s", strs.Typed(raw), sessions.MomentHelp))
			continue
		}
		*moment.into = timestamppb.New(at)
	}
	// After and Before bound when a session started, Recent and Idle when it was last used: each pair matches only a time between its
	// two bounds, so a lower bound at or past its upper bound matches no session.
	shown := func(at *timestamppb.Timestamp) string { return at.AsTime().In(zone).Format(shownTime) }
	if filter.StartedAfter != nil && filter.StartedBefore != nil && !filter.GetStartedAfter().AsTime().Before(filter.GetStartedBefore().AsTime()) {
		problem(condAfter, fmt.Sprintf("After (%s) must be earlier than Before (%s), because no session started after the first and before "+
			"the second.", shown(filter.GetStartedAfter()), shown(filter.GetStartedBefore())))
	}
	if filter.ActiveAfter != nil && filter.ActiveBefore != nil && !filter.GetActiveAfter().AsTime().Before(filter.GetActiveBefore().AsTime()) {
		problem(condRecent, fmt.Sprintf("Recent (%s) must be earlier than the Idle cutoff (%s), because no session was last used after the "+
			"first and also idle since the second.", shown(filter.GetActiveAfter()), shown(filter.GetActiveBefore())))
	}
	for _, counted := range []struct {
		key       string
		low, high **int64
	}{{condMessages, &filter.MinMessages, &filter.MaxMessages}, {condTokens, &filter.MinTokens, &filter.MaxTokens},
		{condCalls, &filter.MinToolCalls, &filter.MaxToolCalls}} {
		low, high, ok := span(text(counted.key))
		if !ok || !whole(low) || !whole(high) {
			problem(counted.key, "Enter a whole number or a range of whole numbers, such as 10, 10-200, 10+ for at least 10, or -200 "+
				"for at most 200.")
			continue
		}
		*counted.low, *counted.high = wholeOf(low), wholeOf(high)
	}
	if low, high, ok := span(text(condCost)); ok {
		filter.MinCost, filter.MaxCost = low, high
	} else {
		problem(condCost, rangeTakes)
	}
	switches := map[string]bool{}
	for _, key := range []string{condArchived, condPinned, condRunning} {
		raw := strings.ToLower(text(key))
		on, ok := switched(raw)
		if !ok {
			problem(key, fmt.Sprintf("%s takes true or false, not %s.", strs.Capital(key), strs.Typed(raw)))
		}
		switches[key] = on
	}
	out.Narrowed = narrowed(filter)
	switch use {
	case sessionsv1.FilterUse_FILTER_USE_UNSPECIFIED, sessionsv1.FilterUse_FILTER_USE_DELETE:
		filter.IncludeArchived, filter.IncludePinned = switches[condArchived], switches[condPinned]
	case sessionsv1.FilterUse_FILTER_USE_ARCHIVE:
		filter.IncludeOwned = switches[condRunning]
		if !out.GetNarrowed() {
			problem("", "Add at least one condition besides idle so archiving does not match every session.")
		}
	case sessionsv1.FilterUse_FILTER_USE_EXPORT:
		if out.GetNarrowed() || filter.ActiveBefore != nil {
			filter.IncludeArchived, filter.IncludePinned = true, true
		}
	}
	out.Summary = describe(filter, zone)
	if len(out.GetProblems()) == 0 {
		out.Filter = filter
	}
	return out
}

// folderOf reads the folder condition text: an absolute folder, one starting with ~ for the home folder of the server's user, or one
// relative to base. It returns the folder, or a problem when the text names a relative folder and no base. A trailing separator stays.
func folderOf(text, base string) (string, string) {
	if text == "" {
		return "", ""
	}
	path := fsx.ExpandHome(text)
	if filepath.IsAbs(path) {
		return path, ""
	}
	base = strings.TrimSpace(base)
	if base == "" {
		return "", fmt.Sprintf("Folder %s is relative. Write it as an absolute folder or starting with ~.", strs.Typed(text))
	}
	full := filepath.Join(fsx.ExpandHome(base), path)
	if strings.HasSuffix(text, "/") || strings.HasSuffix(text, string(filepath.Separator)) {
		full += string(filepath.Separator)
	}
	return full, ""
}

// switched reads a switch condition: empty is off, and true, yes and on or false, no and off say which.
func switched(text string) (bool, bool) {
	switch text {
	case "", "false", "no", "off", "0":
		return false, true
	case "true", "yes", "on", "1":
		return true, true
	}
	return false, false
}

// span reads a range ("10-200", "10+", "-200", or "10") into its lower and upper bounds, either of which may be open. Empty text is no
// range.
func span(text string) (*float64, *float64, bool) {
	text = strings.ReplaceAll(strings.TrimSpace(text), " ", "")
	if text == "" {
		return nil, nil, true
	}
	number := func(part string) (*float64, bool) {
		if part == "" {
			return nil, true
		}
		n, err := strconv.ParseFloat(part, 64)
		if err != nil || n < 0 || math.IsNaN(n) || math.IsInf(n, 0) {
			return nil, false
		}
		return &n, true
	}
	if at, ok := strings.CutSuffix(text, "+"); ok {
		low, fine := number(at)
		return low, nil, fine && low != nil
	}
	first, second, ranged := strings.Cut(text, "-")
	if !ranged {
		n, fine := number(text)
		return n, n, fine
	}
	low, lowOK := number(first)
	high, highOK := number(second)
	if !lowOK || !highOK || low == nil && high == nil || low != nil && high != nil && *low > *high {
		return nil, nil, false
	}
	return low, high, true
}

// whole reports whether bound is open or a whole number.
func whole(bound *float64) bool {
	return bound == nil || *bound == math.Trunc(*bound)
}

// wholeOf converts an open or whole bound to an int64 bound.
func wholeOf(bound *float64) *int64 {
	if bound == nil {
		return nil
	}
	n := int64(*bound)
	return &n
}

// narrowed reports whether filter has a condition besides its idle cutoff: named sessions, any other time bound, any text, count or
// cost condition, or a source, folder or relation limit.
func narrowed(f *sessionsv1.Filter) bool {
	return len(f.GetIds()) > 0 || f.GetTitle() != "" || f.GetSource() != "" || len(f.GetExcludeSources()) > 0 || f.GetDirectory() != "" ||
		f.GetWorkspace() != "" || f.GetWorkspaceKey() != "" || f.GetFolder() != "" || f.GetSearch() != "" || f.GetModel() != "" ||
		f.GetProvider() != "" || f.GetBranch() != "" || f.GetEndReason() != "" || f.GetUserId() != "" || f.GetChatId() != "" ||
		f.GetChatType() != "" || len(f.GetRelations()) > 0 || f.GetOnlyPinned() || f.GetOnlyArchived() || f.GetOnlyOwned() ||
		f.ActiveAfter != nil || f.StartedBefore != nil || f.StartedAfter != nil || f.MinMessages != nil || f.MaxMessages != nil ||
		f.MinTokens != nil || f.MaxTokens != nil || f.MinToolCalls != nil || f.MaxToolCalls != nil || f.MinCost != nil || f.MaxCost != nil
}

// conditioned reports whether filter sets any condition at all, its idle cutoff included.
func conditioned(f *sessionsv1.Filter) bool {
	return narrowed(f) || f.ActiveBefore != nil
}

// describe writes filter in words for a preview, with its times in zone.
func describe(f *sessionsv1.Filter, zone *time.Location) string {
	var parts []string
	add := func(on bool, text string) {
		if on {
			parts = append(parts, text)
		}
	}
	shown := func(at *timestamppb.Timestamp) string { return at.AsTime().In(zone).Format(shownTime) }
	number := func(n int64) string { return strs.Number(float64(n)) }
	quoted := func(text string) string { return `"` + strs.Typed(text) + `"` }
	add(len(f.GetIds()) > 0, "with "+strs.Count(len(f.GetIds()), "chosen ID"))
	add(f.ActiveBefore != nil, "last used before "+shown(f.GetActiveBefore()))
	add(f.ActiveAfter != nil, "last used after "+shown(f.GetActiveAfter()))
	add(f.StartedBefore != nil, "started before "+shown(f.GetStartedBefore()))
	add(f.StartedAfter != nil, "started after "+shown(f.GetStartedAfter()))
	add(f.GetSource() != "", "from "+quoted(f.GetSource()))
	add(f.GetTitle() != "", "with "+quoted(f.GetTitle())+" in the title")
	add(f.GetEndReason() != "", "ended for "+quoted(f.GetEndReason()))
	add(f.GetDirectory() != "", "in folder "+quoted(f.GetDirectory()))
	add(f.MinMessages != nil, "with at least "+number(f.GetMinMessages())+" messages")
	add(f.MaxMessages != nil, "with at most "+number(f.GetMaxMessages())+" messages")
	add(f.GetModel() != "", "with "+quoted(f.GetModel())+" in the model")
	add(f.GetProvider() != "", "from provider "+quoted(f.GetProvider()))
	add(f.GetUserId() != "", "from user "+quoted(f.GetUserId()))
	add(f.GetChatId() != "", "in chat "+quoted(f.GetChatId()))
	add(f.GetChatType() != "", "with chat kind "+quoted(f.GetChatType()))
	add(f.GetBranch() != "", "on a Git branch holding "+quoted(f.GetBranch()))
	add(f.MinTokens != nil, "with at least "+number(f.GetMinTokens())+" tokens")
	add(f.MaxTokens != nil, "with at most "+number(f.GetMaxTokens())+" tokens")
	add(f.MinCost != nil, "costing at least $"+strs.Number(f.GetMinCost()))
	add(f.MaxCost != nil, "costing at most $"+strs.Number(f.GetMaxCost()))
	add(f.MinToolCalls != nil, "with at least "+number(f.GetMinToolCalls())+" tool calls")
	add(f.MaxToolCalls != nil, "with at most "+number(f.GetMaxToolCalls())+" tool calls")
	add(f.GetIncludeArchived(), "archived ones included")
	add(f.GetIncludePinned(), "pinned ones included")
	add(f.GetIncludeOwned(), "running ones included")
	if len(parts) == 0 {
		return "no condition, matching every session"
	}
	return strings.Join(parts, ", ")
}
