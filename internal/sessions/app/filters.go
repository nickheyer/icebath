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
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
)

// How a range of counts is typed, said where one is asked for
const rangeHelp = "A range such as 10-200, 10+ for at least 10, -200 for at most 200, or one number."

// Why sessions ended, as the filter of a cleanup or an export offers them
var endings = []cards.Choice{
	{Value: "", Label: "Any", Meaning: "Whatever ended them"},
	{Value: sessions.EndNewSession, Label: "New", Meaning: "Left for a new session"},
	{Value: sessions.EndCompression, Label: "Summarized", Meaning: "Went on in a session that holds their summary"},
	{Value: sessions.EndUserClosed, Label: "Closed", Meaning: "Closed by you on the sessions screen"},
	{Value: sessions.EndClosed, Label: "Evicted", Meaning: "Closed by the server to stay under its limit, or as it stopped"},
	{Value: sessions.EndOrphan, Label: "Crashed", Meaning: "Left open by a process that died"},
	{Value: sessions.EndDisconnected, Label: "Abandoned", Meaning: "Left idle after their last window went away"},
	{Value: sessions.EndReset, Label: "Reset", Meaning: "Their chat was reset"},
	{Value: sessions.EndSwitch, Label: "Switched", Meaning: "Their chat moved to another session"},
	{Value: sessions.EndIdle, Label: "Idle", Meaning: "Their chat sat idle too long"},
	{Value: sessions.EndDaily, Label: "Daily", Meaning: "Their chat started over for the day"},
	{Value: sessions.EndSuspended, Label: "Suspended", Meaning: "Their chat was suspended"},
	{Value: sessions.EndResumeExpired, Label: "Expired", Meaning: "Their resume waited too long"},
	{Value: sessions.EndImported, Label: "Imported", Meaning: "Brought in from another agent"},
}

// Fields of the conditions that pick sessions, the idle one starting at the days given: the everyday ones first and the rest behind the
// more row, as Delete, Archive and Export ask them
func conditions(idle string) []cards.Field {
	moment := " " + sessions.MomentHelp
	return []cards.Field{
		{ID: "idle", Label: "Idle", Value: idle, Help: "Only sessions last used longer ago than this." + moment},
		{ID: "title", Label: "Title", Help: "Only sessions whose title holds these words, such as scratch."},
		{ID: "source", Label: "From", Help: "Only sessions from this place, such as cli or telegram."},
		{ID: "folder", Label: "Folder", Path: cards.PathFolder, Help: "Only sessions that worked in this folder or one inside it."},
		{ID: "recent", Label: "Recent", More: true, Help: "Only sessions used within this time, or since this date." + moment},
		{ID: "after", Label: "After", More: true, Help: "Only sessions started within this time, or since this date." + moment},
		{ID: "before", Label: "Before", More: true, Help: "Only sessions started longer ago than this, or before this date." + moment},
		{ID: "model", Label: "Model", More: true, Help: "Only sessions whose model name holds these words, such as sonnet."},
		{ID: "provider", Label: "Provider", More: true, Help: "Only sessions billed through this provider, such as openrouter."},
		{ID: "branch", Label: "Branch", More: true, Help: "Only sessions whose git branch holds these words."},
		{ID: "ended", Label: "Ended", Kind: cards.FieldChoice, Choices: endings, More: true, Help: "Only sessions that ended this way."},
		{ID: "user", Label: "User", More: true, Help: "Only sessions of this user id on a chat platform."},
		{ID: "chat", Label: "Chat", More: true, Help: "Only sessions of this chat or channel id on a chat platform."},
		{ID: "kind", Label: "Kind", More: true, Help: "Only sessions of this kind of chat, such as dm or group."},
		{ID: "messages", Label: "Messages", More: true, Check: whole, Help: "Only sessions with this many messages. " + rangeHelp},
		{ID: "tokens", Label: "Tokens", More: true, Check: whole, Help: "Only sessions with this many tokens in and out. " + rangeHelp},
		{ID: "calls", Label: "Calls", More: true, Check: whole, Help: "Only sessions with this many tool calls. " + rangeHelp},
		{ID: "cost", Label: "Cost", More: true, Check: spent, Help: "Only sessions that cost this many US dollars. " + rangeHelp},
	}
}

// The filter the condition fields name, and whether it names any condition besides how long sessions sat idle; an error says which value
// names no time, or which times can match no session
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
		return nil, false, errors.New("No session can match, because one started since " + render.When(after) + " can't have started before " +
			render.When(before) + ".")
	}
	if since, before := filter.ActiveAfter.AsTime(), filter.ActiveBefore.AsTime(); filter.ActiveAfter != nil && filter.ActiveBefore != nil &&
		!since.Before(before) {
		return nil, false, errors.New("No session can match, because one used since " + render.When(since) + " can't be last used before " +
			render.When(before) + ".")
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

// Bounds a range names: 10-200 between two numbers, 10+ or 10- at least one, -200 at most one, a number alone exactly it; nil for a bound it
// leaves open, false for text that names no range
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

// Why the text is no range of whole numbers, empty when it is one or empty
func whole(text string) string {
	low, high, ok := span(text)
	for _, bound := range []*float64{low, high} {
		if bound != nil && *bound != math.Trunc(*bound) {
			ok = false
		}
	}
	if !ok {
		return "Type a range of whole numbers. " + rangeHelp
	}
	return ""
}

// Why the text is no range of dollars, empty when it is one or empty
func spent(text string) string {
	if _, _, ok := span(text); !ok {
		return "Type a range of dollars. " + rangeHelp
	}
	return ""
}

// Whole number of a bound, nil for one left open
func wholeOf(bound *float64) *int64 {
	if bound == nil {
		return nil
	}
	n := int64(*bound)
	return &n
}

// Full path of what the person typed: ~ for the home folder, and a path that is not full inside the folder the window works in; a folder
// typed with its separator after it keeps it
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
