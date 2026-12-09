package app

import (
	"errors"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
)

// rangeTakes refuses a range typed wrong with the forms a range takes.
const rangeTakes = "10-200, 10+, -200 or 10"

// endings lists why sessions ended, for the Delete, Archive and Export filters.
// A filter without one takes every ending.
var endings = []cards.Choice{
	{Value: sessions.EndNewSession, Label: "New", Meaning: "Left for a new session"},
	{Value: sessions.EndCompression, Label: "Summarized", Meaning: "Continued in a new session with a summary of this one"},
	{Value: sessions.EndReset, Label: "Reset", Meaning: "Reset in a chat app"},
	{Value: sessions.EndSwitch, Label: "Switched", Meaning: "Left for another session in a chat app"},
	{Value: sessions.EndIdle, Label: "Idle", Meaning: "Sat idle too long in a chat app"},
	{Value: sessions.EndDaily, Label: "Daily", Meaning: "Started over for the day in a chat app"},
	{Value: sessions.EndSuspended, Label: "Suspended", Meaning: "Suspended in a chat app"},
	{Value: sessions.EndResumeExpired, Label: "Expired", Meaning: "Waited too long to be resumed"},
	{Value: sessions.EndDisbanded, Label: "Disbanded", Meaning: "Its room was disbanded"},
	{Value: sessions.EndImported, Label: "Imported", Meaning: "Brought in from another agent"},
}

// conditions returns the condition fields for the Delete, Archive and Export filters. The idle field starts with the value in idle.
// The common fields come first and the rest sit behind the more row.
func conditions(idle string) []cards.Field {
	return []cards.Field{
		{ID: "idle", Label: "Idle", Value: idle, Help: "Sessions last active before this date or idle for longer than this duration."},
		{ID: "title", Label: "Title", Help: "Look for this text in the session title."},
		{ID: "source", Label: "From", Help: "Filter by session source."},
		{ID: "folder", Label: "Folder", Path: cards.PathFolder, Help: "Include sessions from this folder and its subfolders."},
		{ID: "recent", Label: "Recent", More: true, Help: "Only sessions used within this time, or since this date."},
		{ID: "after", Label: "After", More: true, Help: "Only sessions started within this time, or since this date."},
		{ID: "before", Label: "Before", More: true, Help: "Only sessions started longer ago than this, or before this date."},
		{ID: "model", Label: "Model", More: true, Help: "Look for this text in the model name."},
		{ID: "provider", Label: "Provider", More: true, Help: "Only sessions billed through this provider."},
		{ID: "branch", Label: "Branch", More: true, Help: "Look for this text in the Git branch name."},
		{ID: "ended", Label: "Ended", Kind: cards.FieldChoice, Choices: endings, Unset: true, More: true,
			Help: "Only sessions that ended this way."},
		{ID: "user", Label: "User", More: true, Help: "Only sessions for this user id on a chat platform."},
		{ID: "chat", Label: "Chat", More: true, Help: "Only sessions for this chat or channel id on a chat platform."},
		{ID: "kind", Label: "Kind", More: true, Help: "Only sessions with this chat kind."},
		{ID: "messages", Label: "Messages", More: true, Check: whole, Help: "Enter a message count or range, such as 10-200."},
		{ID: "tokens", Label: "Tokens", More: true, Check: whole, Help: "Enter a count or range for input and output tokens combined."},
		{ID: "calls", Label: "Calls", More: true, Check: whole, Help: "Enter a tool call count or range, such as 10+ for at least 10 calls."},
		{ID: "cost", Label: "Cost", More: true, Check: spent, Unit: "US dollars", Help: "Enter an amount or range, such as 0.50-2."},
	}
}

// filtered builds the filter from the condition field values and reports whether it sets any condition besides the idle time. The error
// identifies the value that is not a time, or the times that no session can match.
func (s *storage) filtered(values map[string]string) (*sessionsv1.Filter, bool, error) {
	text := func(id string) string { return strings.TrimSpace(values[id]) }
	filter := &sessionsv1.Filter{Profile: s.profile, Title: text("title"), Source: text("source"), Directory: s.path(values["folder"]),
		Model: text("model"), Provider: text("provider"), Branch: text("branch"), EndReason: text("ended"), UserId: text("user"),
		ChatId: text("chat"), ChatType: text("kind")}
	now := time.Now()
	for _, moment := range []struct {
		id   string
		into **timestamppb.Timestamp
	}{{"idle", &filter.ActiveBefore}, {"recent", &filter.ActiveAfter}, {"before", &filter.StartedBefore}, {"after", &filter.StartedAfter}} {
		raw := text(moment.id)
		if raw == "" {
			continue
		}
		at, ok := sessions.Moment(raw, now, time.Local)
		if !ok {
			return nil, false, errors.New("“" + raw + "” is not a time. " + sessions.MomentHelp)
		}
		*moment.into = timestamppb.New(at)
	}
	if after, before := filter.StartedAfter.AsTime(), filter.StartedBefore.AsTime(); filter.StartedAfter != nil && filter.StartedBefore != nil &&
		!after.Before(before) {
		return nil, false, errors.New("After (" + strs.When(after) + ") must be earlier than Before (" + strs.When(before) + ").")
	}
	if since, before := filter.ActiveAfter.AsTime(), filter.ActiveBefore.AsTime(); filter.ActiveAfter != nil && filter.ActiveBefore != nil &&
		!since.Before(before) {
		return nil, false, errors.New("Recent (" + strs.When(since) + ") must be earlier than the Idle cutoff (" + strs.When(before) + ").")
	}
	for _, counted := range []struct {
		id        string
		low, high **int64
	}{{"messages", &filter.MinMessages, &filter.MaxMessages}, {"tokens", &filter.MinTokens, &filter.MaxTokens},
		{"calls", &filter.MinToolCalls, &filter.MaxToolCalls}} {
		low, high, _ := span(text(counted.id))
		*counted.low, *counted.high = wholeOf(low), wholeOf(high)
	}
	filter.MinCost, filter.MaxCost, _ = span(text("cost"))
	narrowed := filter.GetTitle() != "" || filter.GetSource() != "" || filter.GetDirectory() != "" || filter.GetModel() != "" ||
		filter.GetProvider() != "" || filter.GetBranch() != "" || filter.GetEndReason() != "" || filter.GetUserId() != "" ||
		filter.GetChatId() != "" || filter.GetChatType() != "" || filter.ActiveAfter != nil || filter.StartedBefore != nil ||
		filter.StartedAfter != nil || filter.MinMessages != nil || filter.MaxMessages != nil || filter.MinTokens != nil ||
		filter.MaxTokens != nil || filter.MinToolCalls != nil || filter.MaxToolCalls != nil || filter.MinCost != nil || filter.MaxCost != nil
	return filter, narrowed, nil
}

// span parses a range into its low and high bounds. 10-200 means between the two numbers, 10+ or 10- means at least 10, -200 means at
// most 200, and a single number means exactly that number. An open bound is nil, and the third result is false when the text is not a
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

// whole returns the accepted range forms when the text is not a range of whole numbers, and an empty string when the text is empty or a
// valid range.
func whole(text string) string {
	low, high, ok := span(text)
	for _, bound := range []*float64{low, high} {
		if bound != nil && *bound != math.Trunc(*bound) {
			ok = false
		}
	}
	if !ok {
		return rangeTakes
	}
	return ""
}

// spent returns the accepted range forms when the text is not a dollar range, and an empty string when the text is empty or a valid
// range.
func spent(text string) string {
	if _, _, ok := span(text); !ok {
		return rangeTakes
	}
	return ""
}

// wholeOf returns the bound as a whole number, or nil when the bound is open.
func wholeOf(bound *float64) *int64 {
	if bound == nil {
		return nil
	}
	n := int64(*bound)
	return &n
}

// path returns the full path for the text the user typed. It expands ~ to the home folder and resolves a relative path against the
// window working folder. A trailing separator on a typed folder stays on the result.
func (s *storage) path(text string) string {
	text = strings.TrimSpace(text)
	path := fsx.ExpandHome(text)
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	base := s.kit.Env.ProjectDir
	if s.kit.Env.WorkDir != nil {
		base = s.kit.Env.WorkDir()
	}
	if base == "" {
		return path
	}
	full := filepath.Join(base, path)
	if strings.HasSuffix(text, "/") || strings.HasSuffix(text, string(filepath.Separator)) {
		full += string(filepath.Separator)
	}
	return full
}
