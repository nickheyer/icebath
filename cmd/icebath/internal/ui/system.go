package ui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"connectrpc.com/connect/v2"
	m "github.com/lotekrelay/matrix"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2"
	"github.com/lotekrelay/icebath/v2/cmd/icebath/internal/state"
	approvalsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/approvals/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/approvals/v1/approvalsv1connect"
	backupv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/backup/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/backup/v1/backupv1connect"
	configv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	doctorv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/doctor/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/doctor/v1/doctorv1connect"
	installv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/install/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/install/v1/installv1connect"
	logsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/logs/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/logs/v1/logsv1connect"
	packagesv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/packages/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/packages/v1/packagesv1connect"
	pausev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/pause/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/pause/v1/pausev1connect"
	peersv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/peers/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/peers/v1/peersv1connect"
	profilev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
	remotev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/remote/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/remote/v1/remotev1connect"
	secretsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/secrets/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/secrets/v1/secretsv1connect"
	securityv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/security/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/security/v1/securityv1connect"
	setupv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/setup/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/setup/v1/setupv1connect"
	statusv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/status/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/status/v1/statusv1connect"
	toolsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/tools/v1/toolsv1connect"
	updatev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/update/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/update/v1/updatev1connect"
	vaultv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/vault/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/vault/v1/vaultv1connect"
)

type systemProps struct {
	app           *state.App
	layout        Layout
	activeTab     string // "setup", "security", "tools", "doctor", "profiles", "logs"
	onTab         func(string)
	openProviders func()
	openSettings  func(sec, key string)
	openChat      func()
	openWorkspace func(tab string)
	linkRev       uint64
	profile       string
}

var systemComp = m.Component(func(c *m.Ctx, p systemProps) m.Node {
	th := m.UseTheme(c)
	L := p.layout
	tab := cmp.Or(p.activeTab, "setup")

	subTabs := []subTab{
		{ID: "setup", Label: "Setup"},
		{ID: "security", Label: "Security"},
		{ID: "tools", Label: "Tools & Programs"},
		{ID: "doctor", Label: "Doctor & Status"},
		{ID: "profiles", Label: "Profiles & Peers"},
		{ID: "logs", Label: "Logs"},
	}

	sub := sysSubProps{
		app:           p.app,
		layout:        L,
		linkRev:       p.linkRev,
		profile:       p.profile,
		onTab:         p.onTab,
		openProviders: p.openProviders,
		openSettings:  p.openSettings,
		openChat:      p.openChat,
		openWorkspace: p.openWorkspace,
	}

	var body m.Node
	switch tab {
	case "security":
		body = sysSecurityComp(sub)
	case "tools":
		body = sysToolsComp(sub)
	case "doctor":
		body = sysDoctorComp(sub)
	case "profiles":
		body = sysProfilesComp(sub)
	case "logs":
		body = sysLogsComp(sub)
	default:
		body = sysSetupComp(sub)
	}

	return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Col()},
		renderSubNav(L, th, "sys", tab, subTabs, p.onTab),
		m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)).Clip()}, body),
	)
})

type sysSubProps struct {
	app           *state.App
	layout        Layout
	linkRev       uint64
	profile       string
	onTab         func(string)
	openProviders func()
	openSettings  func(sec, key string)
	openChat      func()
	openWorkspace func(tab string)
}

const (
	toolsColNameW          = 26
	toolsColNameCompactW   = 20
	toolsColGroupW         = 14
	toggleChipColW         = 3
	secNarrowBreakpoint    = 110
	toolsSplitBreakpoint   = 124
	doctorNarrowBreakpoint = 100
	doctorWideCardBreak    = 176
	profSplitBreakpoint    = 115
	profCardInnerBreak     = 76
	remCardInnerBreak      = 68
	logsInlineBreakpoint   = 100
	logsMergedBreakpoint   = 120
	logsMaxLines           = 500
	logsSearchInputW       = 34
	logsMergedSearchInputW = 20
	setupPickerTallMaxH    = 10
)

// cardScrollPad keeps at least 1 row of top and bottom breathing room around card columns,
// using ScrollGap on the right when a vertical scrollbar is shown and PaneX when static.
func cardScrollPad(l Layout, scrolling bool) m.Style {
	py := max(1, l.PaneY)
	rightPad := l.PaneX
	if scrolling {
		rightPad = l.ScrollGap
	}
	return m.NewStyle().WPct(100).PadTRBL(py, rightPad, py, l.PaneX)
}

// cleanProgramNote removes raw /programs slash hints when inline action buttons already handle them.
func cleanProgramNote(raw string, stripInstall, stripCheck bool) string {
	note := oneLineSummary(raw)
	if note == "" || (!stripInstall && !stripCheck) {
		return note
	}
	lowerAll := strings.ToLower(note)
	needStrip := (stripInstall && strings.Contains(lowerAll, "/programs install")) ||
		(stripCheck && strings.Contains(lowerAll, "/programs check"))
	if !needStrip {
		return note
	}
	parts := strings.Split(note, ". ")
	var kept []string
	for _, part := range parts {
		s := strings.TrimSpace(part)
		if s == "" {
			continue
		}
		lower := strings.ToLower(s)
		if stripInstall && strings.Contains(lower, "/programs install") {
			continue
		}
		if stripCheck && strings.Contains(lower, "/programs check") {
			continue
		}
		kept = append(kept, strings.TrimSuffix(s, "."))
	}
	if len(kept) == 0 {
		return ""
	}
	return strings.Join(kept, ". ") + "."
}

// formatBackupSchedule turns raw schedule modes into concise capitalized labels.
func formatBackupSchedule(raw string) string {
	sched := strings.TrimSpace(state.CleanText(raw))
	switch strings.ToLower(sched) {
	case "":
		return ""
	case "off":
		return "Manual"
	case "snapshot":
		return "Auto-snapshot"
	case "full":
		return "Auto-backup"
	default:
		return humanLabel(sched)
	}
}

// formatBackupScheduleCompact returns ultra-concise schedule tags for 3-column Status cards.
func formatBackupScheduleCompact(raw string) string {
	sched := strings.TrimSpace(state.CleanText(raw))
	switch strings.ToLower(sched) {
	case "", "off":
		return "Manual"
	case "snapshot":
		return "Auto"
	case "full":
		return "Auto full"
	default:
		return humanLabel(sched)
	}
}

// compactUpdateVersion returns a concise version label without dirty-tree suffixes
// so narrow 3-column Updates cards display version and channel untruncated.
func compactUpdateVersion(b *updatev1.Build) string {
	if b == nil {
		return "unknown"
	}
	raw := strings.TrimSpace(state.CleanText(cmp.Or(b.GetShown(), b.GetVersion())))
	if raw == "" {
		return "unknown"
	}
	raw = strings.TrimPrefix(raw, "v")
	if idx := strings.IndexAny(raw, "+ ("); idx > 0 {
		raw = strings.TrimSpace(raw[:idx])
	}
	return cmp.Or(raw, "unknown")
}

func cleanSetupCopy(s string) string {
	s = state.CleanText(s)
	s = strings.ReplaceAll(s, "in /providers", "in Providers")
	s = strings.ReplaceAll(s, "/providers", "Providers")
	return s
}

func isCJKRune(r rune) bool {
	return (r >= 0x2E80 && r <= 0x9FFF) ||
		(r >= 0xAC00 && r <= 0xD7AF) ||
		(r >= 0xF900 && r <= 0xFAFF) ||
		(r >= 0xFF00 && r <= 0xFFEF)
}

// stripCJKGlosses drops parenthetical non-Latin CJK glosses and stray CJK runs
// so table summaries render cleanly in terminal monospace fonts.
func stripCJKGlosses(s string) string {
	runes := []rune(s)
	var out []rune
	for i := 0; i < len(runes); {
		r := runes[i]
		if r == '(' || r == '（' {
			closeR := ')'
			if r == '（' {
				closeR = '）'
			}
			depth := 1
			j := i + 1
			hasCJK := false
			for j < len(runes) && depth > 0 {
				cr := runes[j]
				if isCJKRune(cr) {
					hasCJK = true
				}
				if cr == '(' || cr == '（' {
					depth++
				} else if cr == closeR || cr == ')' || cr == '）' {
					depth--
				}
				j++
			}
			if depth == 0 && hasCJK {
				out = append(out, ' ')
				i = j
				continue
			}
		}
		if isCJKRune(r) {
			out = append(out, ' ')
			i++
			continue
		}
		out = append(out, r)
		i++
	}
	res := string(out)
	res = strings.ReplaceAll(res, "()", "")
	res = strings.Join(strings.Fields(res), " ")
	res = strings.ReplaceAll(res, " ,", ",")
	res = strings.ReplaceAll(res, " .", ".")
	res = strings.ReplaceAll(res, " ;", ";")
	res = strings.ReplaceAll(res, " :", ":")
	for strings.Contains(res, ",,") {
		res = strings.ReplaceAll(res, ",,", ",")
	}
	res = strings.ReplaceAll(res, ", ,", ",")
	res = strings.TrimLeft(res, " ,;/·-")
	res = strings.TrimRight(res, " ,;/·-")
	return strings.TrimSpace(res)
}

// oneLineSummary returns the first non-empty line with basic Markdown markers
// removed, CJK glosses stripped, and whitespace collapsed to one line.
func oneLineSummary(s string) string {
	s = state.CleanText(s)
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		trimmed := strings.TrimLeft(line, "#")
		if len(trimmed) < len(line) && strings.HasPrefix(trimmed, " ") {
			line = strings.TrimSpace(trimmed)
		}
		if strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* ") {
			line = strings.TrimSpace(line[2:])
		}
		line = strings.ReplaceAll(line, "**", "")
		line = strings.ReplaceAll(line, "__", "")
		line = strings.ReplaceAll(line, "`", "")
		line = stripCJKGlosses(line)
		if fields := strings.Fields(line); len(fields) > 0 {
			return strings.Join(fields, " ")
		}
	}
	return ""
}

func humanLogTitle(name, title string) string {
	label := strings.TrimSpace(cmp.Or(title, name))
	switch strings.ToLower(label) {
	case "icebath", "icebath.log":
		return "Server log"
	case "warnings and errors":
		return "Warnings & errors"
	}
	return cmp.Or(label, name)
}

func normalizeLogLevel(tok string) string {
	clean := strings.Trim(tok, "[]():,")
	switch strings.ToUpper(clean) {
	case "INFO":
		return "INFO"
	case "WARN", "WARNING":
		return "WARN"
	case "ERROR", "ERR":
		return "ERROR"
	case "FATAL":
		return "FATAL"
	case "DEBUG":
		return "DEBUG"
	case "TRACE":
		return "TRACE"
	}
	return ""
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func looksLikeLogTime(tok string) bool {
	return len(tok) >= 8 && tok[2] == ':' && tok[5] == ':' &&
		isASCIIDigits(tok[0:2]) && isASCIIDigits(tok[3:5]) && isASCIIDigits(tok[6:8])
}

func looksLikeLogDate(tok string) bool {
	if looksLikeLogTime(tok) {
		return true
	}
	return len(tok) >= 10 && isASCIIDigits(tok[0:4]) && (tok[4] == '-' || tok[4] == '/') &&
		isASCIIDigits(tok[5:7]) && (tok[7] == '-' || tok[7] == '/') && isASCIIDigits(tok[8:10])
}

// parseLogLine splits a log line into optional timestamp, normalized severity level, and message body.
func parseLogLine(line string) (ts, level, body string) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return "", "", ""
	}
	if strings.HasPrefix(trimmed, "time=") {
		var bodyParts []string
		rest := trimmed
		for rest != "" {
			tok := rest
			if sp := strings.IndexAny(rest, " \t"); sp >= 0 {
				tok = rest[:sp]
				rest = strings.TrimLeft(rest[sp:], " \t")
			} else {
				rest = ""
			}
			if strings.HasPrefix(tok, "time=") && ts == "" {
				ts = strings.TrimPrefix(tok, "time=")
				continue
			}
			if strings.HasPrefix(tok, "level=") && level == "" {
				if lv := normalizeLogLevel(strings.TrimPrefix(tok, "level=")); lv != "" {
					level = lv
					continue
				}
			}
			if strings.HasPrefix(tok, "msg=\"") && !strings.HasSuffix(tok, "\"") {
				msgParts := []string{tok}
				for rest != "" {
					if sp := strings.IndexAny(rest, " \t"); sp >= 0 {
						next := rest[:sp]
						rest = strings.TrimLeft(rest[sp:], " \t")
						msgParts = append(msgParts, next)
						if strings.HasSuffix(next, "\"") && !strings.HasSuffix(next, "\\\"") {
							break
						}
					} else {
						msgParts = append(msgParts, rest)
						rest = ""
						break
					}
				}
				bodyParts = append(bodyParts, strings.Join(msgParts, " "))
				continue
			}
			bodyParts = append(bodyParts, tok)
		}
		return ts, level, strings.Join(bodyParts, " ")
	}

	rest := trimmed
	nextTok := func() (tok, rem string) {
		if sp := strings.IndexAny(rest, " \t"); sp >= 0 {
			return rest[:sp], strings.TrimLeft(rest[sp:], " \t")
		}
		return rest, ""
	}

	tok, rem := nextTok()
	if looksLikeLogDate(tok) {
		ts = tok
		rest = rem
		if rest != "" {
			t2, r2 := nextTok()
			if looksLikeLogTime(t2) {
				ts += " " + t2
				rest = r2
			}
		}
	}
	if rest != "" {
		tok, rem = nextTok()
		if lv := normalizeLogLevel(tok); lv != "" {
			level = lv
			rest = rem
		}
	}
	return ts, level, rest
}

func formatLogRecord(rec *logsv1.Record) string {
	if rec == nil {
		return ""
	}
	if line := cmp.Or(rec.GetLine(), rec.GetText()); line != "" {
		return state.CleanText(line)
	}
	var parts []string
	if t := rec.GetTime(); t != nil && t.IsValid() {
		parts = append(parts, t.AsTime().Local().Format("15:04:05"))
	}
	if lv := normalizeLogLevel(rec.GetLevel()); lv != "" {
		parts = append(parts, lv)
	}
	if comp := strings.TrimSpace(rec.GetComponent()); comp != "" {
		parts = append(parts, "["+comp+"]")
	}
	if msg := strings.TrimSpace(rec.GetMessage()); msg != "" {
		parts = append(parts, msg)
	}
	return state.CleanText(strings.Join(parts, " "))
}

type logDisplayRow struct {
	key    string
	recIdx int
	ts     string
	level  string
	body   string
	cont   bool
}

func buildLogDisplayRows(lines []string, availW int) (rows []logDisplayRow, tsW int, hasLevel bool, prefixW int) {
	type parsedLog struct {
		ts    string
		level string
		body  string
	}
	parsed := make([]parsedLog, 0, len(lines))
	sharedDate := ""
	allSameDate := true
	hasTimestamp := false
	for _, line := range lines {
		ts, level, body := parseLogLine(line)
		if ts != "" {
			hasTimestamp = true
			if len(ts) >= 11 && ts[4] == '-' && ts[7] == '-' && (ts[10] == ' ' || ts[10] == 'T') {
				d := ts[:10]
				if sharedDate == "" {
					sharedDate = d
				} else if sharedDate != d {
					allSameDate = false
				}
			} else {
				allSameDate = false
			}
		}
		if level != "" {
			hasLevel = true
		}
		parsed = append(parsed, parsedLog{ts: ts, level: level, body: body})
	}
	elideDate := hasTimestamp && allSameDate && sharedDate != ""
	for i := range parsed {
		if elideDate && len(parsed[i].ts) >= 11 {
			parsed[i].ts = strings.TrimSpace(parsed[i].ts[11:])
		}
		if w := m.StringWidth(parsed[i].ts); w > tsW {
			tsW = w
		}
	}
	if tsW > 0 {
		prefixW += tsW + 1
	}
	if hasLevel {
		prefixW += 6
	}
	bodyW := max(20, availW-prefixW)
	rows = make([]logDisplayRow, 0, len(parsed))
	for i, pl := range parsed {
		wrapped := m.WrapText(pl.body, bodyW, m.WrapWord)
		if len(wrapped) == 0 {
			wrapped = []string{""}
		}
		for j, part := range wrapped {
			rows = append(rows, logDisplayRow{
				key:    fmt.Sprintf("lr-%d-%d", i, j),
				recIdx: i,
				ts:     pl.ts,
				level:  pl.level,
				body:   part,
				cont:   j > 0,
			})
		}
	}
	return rows, tsW, hasLevel, prefixW
}

// splitDetectedLine separates any "Detected: ..." summary onto its own line
// so setup inspection cards keep the status sentence readable and highlight detected options.
func splitDetectedLine(said string, offers []string) (body, detected string) {
	body = said
	if idx := strings.Index(said, "Detected: "); idx >= 0 {
		body = strings.TrimSpace(said[:idx])
		rest := strings.TrimSpace(said[idx+len("Detected: "):])
		if rest != "" {
			detected = "Detected: " + rest
		}
	}
	if detected == "" && len(offers) > 0 {
		detected = "Detected: " + strings.Join(offers, ", ")
	}
	return body, detected
}

func cleanStatusSectionTitle(raw string) string {
	title := state.CleanText(raw)
	if strings.EqualFold(title, "icebath") {
		return "icebath"
	}
	return title
}

func condenseStatusValue(val string) string {
	val = state.CleanText(val)
	if l, r, ok := strings.Cut(val, " → "); ok && strings.TrimSpace(l) == strings.TrimSpace(r) {
		val = strings.TrimSpace(l)
	}
	if strings.EqualFold(val, "0 shares") || strings.EqualFold(val, "0 peers") {
		return "0"
	}
	if strings.Contains(strings.ToLower(val), "embeds an icebath server at ") {
		if _, rest, ok := strings.Cut(val, "embeds an icebath server at "); ok {
			if addr, dur, hasDur := strings.Cut(rest, " for "); hasDur {
				addr = strings.TrimSpace(addr)
				dur = strings.TrimRight(strings.TrimSpace(dur), ".")
				if addr != "" && dur != "" {
					return fmt.Sprintf("Embedded server at %s (%s)", addr, dur)
				}
			}
			addr := strings.TrimRight(strings.TrimSpace(rest), ".")
			if addr != "" {
				return "Embedded server at " + addr
			}
		}
	}
	return val
}

// extractSettingsSlashHint parses an inline "/settings <key>" hint out of descriptive copy
// and returns cleaned prose along with the setting key for a direct Settings link.
func extractSettingsSlashHint(raw string) (cleaned, settingKey string) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return "", ""
	}
	low := strings.ToLower(text)
	idx := strings.Index(low, "/settings ")
	if idx < 0 {
		return text, ""
	}
	after := text[idx+len("/settings "):]
	end := 0
	for end < len(after) && !unicode.IsSpace(rune(after[end])) {
		end++
	}
	token := after[:end]
	key := strings.Trim(token, ".,;:!?()[]'\"`")
	if key == "" {
		return text, ""
	}
	before := strings.TrimRight(text[:idx], " \t")
	for _, lead := range []string{"run", "use", "open", "via", "in", "with", "under", "from", "see"} {
		bLow := strings.ToLower(before)
		if strings.HasSuffix(bLow, " "+lead) {
			before = strings.TrimRight(before[:len(before)-len(lead)-1], " \t")
			break
		}
		if bLow == lead {
			before = ""
			break
		}
	}
	rest := strings.TrimLeft(after[end:], " \t")
	rest = strings.TrimLeft(rest, ".,;:")
	rest = strings.TrimSpace(rest)
	before = strings.TrimRight(before, " \t,;:-(")
	switch {
	case before != "" && rest != "":
		cleaned = before + " " + rest
	case before != "":
		cleaned = before
	default:
		cleaned = rest
	}
	cleaned = strings.TrimSpace(strings.Join(strings.Fields(cleaned), " "))
	return cleaned, key
}

// extractSetupSlashHint parses an inline "/setup" or "/setup <step>" command out of status copy
// so status rows render clean prose alongside a direct Setup button.
func extractSetupSlashHint(raw string) (cleaned, setupArg string) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return "", ""
	}
	low := strings.ToLower(text)
	idx := strings.Index(low, "/setup")
	if idx < 0 {
		return text, ""
	}
	endCmd := idx + len("/setup")
	if endCmd < len(text) && !unicode.IsSpace(rune(text[endCmd])) && !strings.ContainsRune(".,;:!?()[]'\"`", rune(text[endCmd])) {
		return text, ""
	}
	after := text[endCmd:]
	arg := ""
	restAfter := after
	trimmedAfter := strings.TrimLeft(after, " \t")
	if strings.HasPrefix(strings.ToLower(trimmedAfter), "model") {
		tokEnd := len("model")
		if tokEnd == len(trimmedAfter) || unicode.IsSpace(rune(trimmedAfter[tokEnd])) || strings.ContainsRune(".,;:!?()[]'\"`", rune(trimmedAfter[tokEnd])) {
			arg = "model"
			restAfter = trimmedAfter[tokEnd:]
		}
	}
	before := strings.TrimRight(text[:idx], " \t")
	for _, lead := range []string{"run", "use", "try", "open", "via", "in", "with"} {
		bLow := strings.ToLower(before)
		if strings.HasSuffix(bLow, " "+lead) {
			before = strings.TrimRight(before[:len(before)-len(lead)-1], " \t")
			break
		}
		if bLow == lead {
			before = ""
			break
		}
	}
	rest := strings.TrimSpace(strings.TrimLeft(restAfter, " \t.,;:"))
	before = strings.TrimRight(before, " \t,;:-(")
	switch {
	case before != "" && rest != "":
		cleaned = before + " " + rest
	case before != "":
		cleaned = before
	case rest != "":
		cleaned = rest
	case arg == "model":
		cleaned = "Configure a model in Setup."
	default:
		cleaned = "Complete configuration in Setup."
	}
	cleaned = strings.TrimSpace(strings.Join(strings.Fields(cleaned), " "))
	return cleaned, cmp.Or(arg, "setup")
}

func humanLabel(raw string) string {
	parts := strings.FieldsFunc(strings.TrimSpace(raw), func(r rune) bool {
		return r == '-' || r == '_' || r == '/' || unicode.IsSpace(r)
	})
	for i, part := range parts {
		runes := []rune(part)
		if len(runes) > 0 {
			runes[0] = unicode.ToUpper(runes[0])
			parts[i] = string(runes)
		}
	}
	return strings.Join(parts, " ")
}

func paneTitleText(th m.Theme, text string) m.Node {
	return m.Text(text, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate().PadTRBL(0, 1, 0, 0))
}

func pluralCount(n int, singular, plural string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", singular)
	}
	return fmt.Sprintf("%d %s", n, plural)
}

func keyedNode(key string, node m.Node) m.Node {
	switch v := node.(type) {
	case *m.Element:
		return v.Key(key)
	case m.Stack:
		return v.Key(key)
	default:
		return m.Box(m.Props{Style: m.NewStyle().WPct(100)}, node).Key(key)
	}
}

func severityColor(th m.Theme, severity string) m.Color {
	switch strings.ToLower(strings.TrimSpace(severity)) {
	case "critical", "high", "error", "fail":
		return th.Error
	case "medium", "warn", "warning":
		return th.Warning
	case "low", "info":
		return th.Primary
	default:
		return th.FGSecondary
	}
}

type streamCancelBox struct {
	mu     sync.Mutex
	cancel context.CancelFunc
}

func (b *streamCancelBox) replace(fn context.CancelFunc) {
	b.mu.Lock()
	prev := b.cancel
	b.cancel = fn
	b.mu.Unlock()
	if prev != nil {
		prev()
	}
}

func (b *streamCancelBox) stop() {
	b.replace(nil)
}

// stripURLPassword removes any embedded userinfo credentials from a server URL before displaying or pre-filling inputs.
func stripURLPassword(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if u, err := url.Parse(raw); err == nil && u.User != nil {
		u.User = nil
		return u.String()
	}
	if !strings.Contains(raw, "://") {
		if u, err := url.Parse("http://" + raw); err == nil && u.User != nil {
			u.User = nil
			return strings.TrimPrefix(u.String(), "http://")
		}
	}
	return raw
}

// sysFormatBytes formats a byte count into a short human-readable size label.
func sysFormatBytes(n int64) string {
	if n < 0 {
		return ""
	}
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/float64(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/float64(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/float64(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

type pendingPkgAction struct {
	verb    string
	label   string
	role    m.ColorRole
	name    string
	title   string
	confirm string
}

type pendingBackupRestore struct {
	kind      string // "snapshot" or "archive"
	target    string // snapshot ID or archive path
	label     string
	trust     bool
	others    bool
	untrusted bool
	key       string
	windows   int32
}

type pendingProfRetry struct {
	kind    string // "rename" or "delete"
	oldName string
	newName string
	windows int32
}

type pkgActionChipProps struct {
	label   string
	role    m.ColorRole
	rowSel  bool
	rowFoc  bool
	busy    bool
	compact bool
	onClick func()
}

// pkgActionChipComp renders a non-focusable hoverable action chip inside managed program rows
// so pressing Tab exits VirtualList cleanly while mouse hover and clicks stay responsive.
var pkgActionChipComp = m.Component(func(c *m.Ctx, p pkgActionChipProps) m.Node {
	th := m.UseTheme(c)
	hovered, setHovered := m.UseState(c, false)
	var rowBG m.Color
	if p.rowSel {
		if p.rowFoc {
			rowBG = th.FGHighlightBG
		} else {
			rowBG = unfocusedSelBG(th)
		}
	}

	var bg m.Color
	fg := th.FGSecondary
	padX := 0
	switch p.role {
	case m.RolePrimary:
		padX = 2
		if p.compact {
			padX = 1
		}
		bg = m.Mix(th.BG, th.Primary, 0.14)
		fg = th.Primary
		if rowBG.IsSet() {
			bg = m.Mix(rowBG, th.Primary, 0.22)
		}
		if p.rowSel && p.rowFoc {
			fg = th.FGHighlightStrong
		}
	case m.RoleWarning:
		padX = 2
		if p.compact {
			padX = 1
		}
		bg = m.Mix(th.BG, th.Warning, 0.14)
		fg = th.Warning
		if rowBG.IsSet() {
			bg = m.Mix(rowBG, th.Warning, 0.22)
		}
		if p.rowSel && p.rowFoc {
			fg = th.FGHighlightStrong
		}
	case m.RoleDanger:
		bg = rowBG
		fg = m.Mix(th.FGSecondary, th.Error, 0.85)
		if p.rowSel && p.rowFoc {
			fg = th.Error
		}
	default:
		bg = rowBG
		fg = th.FGSecondary
		if p.rowSel && p.rowFoc {
			fg = th.FGHighlight
		}
	}

	if p.busy {
		if p.role == m.RolePrimary || p.role == m.RoleWarning {
			bg = m.Mix(th.BG, th.BGSecondary, 0.40)
		} else {
			bg = rowBG
		}
		fg = th.FGDisabled
	} else if hovered {
		switch p.role {
		case m.RolePrimary:
			bg = m.Mix(th.BGSecondary, th.Primary, 0.28)
		case m.RoleWarning:
			bg = m.Mix(th.BGSecondary, th.Warning, 0.28)
		case m.RoleDanger:
			bg = m.Mix(th.BGSecondary, th.Error, 0.24)
		default:
			if rowBG.IsSet() {
				bg = m.Mix(rowBG, th.Primary, 0.18)
			} else {
				bg = m.Mix(th.BG, th.BGSecondary, 0.90)
			}
		}
		fg = th.FGHighlightStrong
	}

	st := m.NewStyle().Fixed().H(1).Row().Align(m.AlignCenter).PadXY(padX, 0)
	txtSt := m.NewStyle().FGColor(fg).NoWrapText()
	if bg.IsSet() {
		st = st.BGColor(bg)
		txtSt = txtSt.BGColor(bg)
	}
	if !p.busy {
		st = st.CursorShape(m.MouseShapePointer)
	}
	return m.Box(m.Props{
		Style:        st,
		OnMouseEnter: func(*m.MouseEvent) { setHovered(true) },
		OnMouseLeave: func(*m.MouseEvent) { setHovered(false) },
		OnClick: func(ev *m.MouseEvent) {
			ev.StopPropagation()
			if !p.busy && p.onClick != nil {
				p.onClick()
			}
		},
	}, m.Text(p.label, txtSt))
})

func pkgActionChip(label string, role m.ColorRole, rowSel, rowFoc, busy, compact bool, onClick func()) m.Node {
	return pkgActionChipComp(pkgActionChipProps{
		label:   label,
		role:    role,
		rowSel:  rowSel,
		rowFoc:  rowFoc,
		busy:    busy,
		compact: compact,
		onClick: onClick,
	})
}

// 1. Setup Wizard (SetupService: Start, Plan, Mark, Prove, Skip, PreviewBlank, ApplyBlank + inline ConfigService.Options picker)
var sysSetupComp = m.Component(func(c *m.Ctx, p sysSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	L := p.layout

	plan, setPlan := m.UseState(c, (*setupv1.PlanResponse)(nil))
	selectedID, setSelectedID := m.UseState(c, "")
	proving, setProving := m.UseState(c, false)
	proveRes, setProveRes := m.UseState(c, (*setupv1.ProveResponse)(nil))
	busy, setBusy := m.UseState(c, false)
	loading, setLoading := m.UseState(c, false)
	loadErr, setLoadErr := m.UseState(c, "")

	// Inline setting option picker state for steps with Step.Setting != "" (such as language.use).
	pickOpts, setPickOpts := m.UseState(c, []*configv1.Option(nil))
	pickLoading, setPickLoading := m.UseState(c, false)
	pickErr, setPickErr := m.UseState(c, "")
	pickNote, setPickNote := m.UseState(c, "")
	pickFilter, setPickFilter := m.UseState(c, "")
	pickIdx, setPickIdx := m.UseState(c, 0)
	pickSaving, setPickSaving := m.UseState(c, false)
	pickRev, setPickRev := m.UseState(c, uint64(0))
	pickSetting, setPickSetting := m.UseState(c, (*configv1.Setting)(nil))
	pickFilterFocused, setPickFilterFocused := m.UseState(c, false)
	pickFilterFocusedRef := m.UseRef(c, false)
	pickListFocused, setPickListFocused := m.UseState(c, false)
	stepsListFocusedRef := m.UseRef(c, false)
	pickSeqRef := m.UseRef(c, &atomic.Uint64{})

	// Blank slate preview/apply state.
	blankOpen, setBlankOpen := m.UseState(c, false)
	blankLoading, setBlankLoading := m.UseState(c, false)
	blankApplying, setBlankApplying := m.UseState(c, false)
	blankResp, setBlankResp := m.UseState(c, (*setupv1.BlankResponse)(nil))
	blankErr, setBlankErr := m.UseState(c, "")
	blankRequestedRef := m.UseRef(c, &atomic.Bool{})
	narrowPane, setNarrowPane := m.UseState(c, "steps")
	pendingFocusIDRef := m.UseRef(c, "")

	winH := win.H
	if winH <= 0 {
		winH = 28
	}
	winW := win.W
	if winW <= 0 {
		winW = 180
	}
	shortH := win.H > 0 && win.H <= 32
	narrowSingle := win.W > 0 && win.W < 100 && winH <= 34

	reload := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setLoading(true)
		setLoadErr("")
		go func() {
			defer setLoading(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			r, err := setupv1connect.NewSetupServiceClient(cli.Conn()).Plan(ctx, &setupv1.PlanRequest{})
			if err != nil {
				setLoadErr(state.ErrorMessage(err))
			} else if r != nil {
				setPlan(r)
			}
		}()
	}
	m.UseEffect(c, func() m.Cleanup {
		blankRequestedRef.Current.Store(false)
		reload()
		return nil
	}, p.linkRev, p.profile)

	var steps []*setupv1.Step
	if plan != nil {
		for _, st := range plan.GetSteps() {
			if st.GetState() != setupv1.StepState_STEP_STATE_HIDDEN && !st.GetFound().GetAbsent() {
				steps = append(steps, st)
			}
		}
	}

	doneCount := 0
	reqUndone := 0
	for _, st := range steps {
		done := st.GetProved() || st.GetFound().GetDone() || st.GetState() == setupv1.StepState_STEP_STATE_DONE || st.GetState() == setupv1.StepState_STEP_STATE_GONE
		if done {
			doneCount++
		} else if st.GetNeeded() && st.GetState() != setupv1.StepState_STEP_STATE_SKIPPED {
			reqUndone++
		}
	}
	hasRequiredUndone := reqUndone > 0

	selIdx := 0
	var cur *setupv1.Step
	for i, st := range steps {
		if st.GetId() == selectedID {
			selIdx = i
			cur = st
			break
		}
	}
	if cur == nil && len(steps) > 0 {
		for i, st := range steps {
			if st.GetNeeded() && !st.GetFound().GetDone() && st.GetState() != setupv1.StepState_STEP_STATE_DONE && st.GetState() != setupv1.StepState_STEP_STATE_GONE && st.GetState() != setupv1.StepState_STEP_STATE_SKIPPED {
				selIdx = i
				cur = st
				break
			}
		}
		if cur == nil {
			cur = steps[0]
		}
	}

	curID := ""
	curSetting := ""
	if cur != nil {
		curID = cur.GetId()
		curSetting = strings.TrimSpace(cur.GetSetting())
	}
	hasInlinePicker := curSetting != "" && (pickLoading || len(pickOpts) > 0 || pickErr != "")

	m.UseKey(c, func(ev *m.KeyEvent) {
		if hasInlinePicker && !anyUIModalOpen() && !pickFilterFocusedRef.Current && !ev.PropagationStopped() && !ev.DefaultPrevented() && ev.Key == m.KeyRune && ev.Rune == '/' && ev.Mod == m.ModNone {
			ev.StopPropagation()
			ev.PreventDefault()
			if narrowSingle && narrowPane != "detail" {
				pendingFocusIDRef.Current = "setup-pick-filter"
				setNarrowPane("detail")
				return
			}
			if appHandle.SetFocus != nil {
				appHandle.SetFocus("setup-pick-filter")
			}
		}
	})

	// Resolve deferred focus targets after switching narrow Setup panes.
	m.UseEffect(c, func() m.Cleanup {
		target := pendingFocusIDRef.Current
		if target == "" || appHandle.SetFocus == nil {
			return nil
		}
		if narrowSingle {
			if target == "setup-steps-list" && narrowPane == "detail" {
				return nil
			}
			if target != "setup-steps-list" && narrowPane != "detail" {
				return nil
			}
		}
		pendingFocusIDRef.Current = ""
		appHandle.SetFocus(target)
		return nil
	}, narrowSingle, narrowPane)

	// Load inline ConfigService.Options and setting metadata whenever the active Setup step targets a setting key.
	m.UseEffect(c, func() m.Cleanup {
		seq := pickSeqRef.Current.Add(1)
		if curSetting == "" {
			setPickOpts(nil)
			setPickSetting(nil)
			setPickErr("")
			setPickNote("")
			setPickLoading(false)
			return nil
		}
		cli := p.app.Client()
		if cli == nil {
			return nil
		}
		key := curSetting
		setPickLoading(true)
		setPickErr("")
		go func() {
			defer func() {
				if pickSeqRef.Current.Load() == seq {
					setPickLoading(false)
				}
			}()
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			cfgSvc := configv1connect.NewConfigServiceClient(cli.Conn())
			getResp, _ := cfgSvc.Get(ctx, &configv1.GetRequest{Key: key})
			resp, err := cfgSvc.Options(ctx, &configv1.OptionsRequest{Key: key})
			if pickSeqRef.Current.Load() != seq {
				return
			}
			if getResp != nil {
				setPickSetting(getResp.GetSetting())
			} else {
				setPickSetting(nil)
			}
			if err != nil {
				setPickErr(state.ErrorMessage(err))
				setPickOpts(nil)
				return
			}
			if resp != nil {
				opts := resp.GetOptions()
				setPickOpts(opts)
				setPickNote(state.CleanText(resp.GetNote()))
				for i, o := range opts {
					if o.GetCurrent() {
						setPickIdx(i)
						break
					}
				}
			}
		}()
		return nil
	}, curSetting, p.linkRev, p.profile, pickRev)

	loadBlankPreview := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setBlankOpen(true)
		setBlankLoading(true)
		setBlankErr("")
		go func() {
			defer setBlankLoading(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			r, err := setupv1connect.NewSetupServiceClient(cli.Conn()).PreviewBlank(ctx, &setupv1.PreviewBlankRequest{})
			if err != nil {
				setBlankErr(state.ErrorMessage(err))
				return
			}
			setBlankResp(r)
		}()
	}

	applyBlankSlate := func() {
		cli := p.app.Client()
		if cli == nil || blankApplying {
			return
		}
		setBlankApplying(true)
		go func() {
			defer setBlankApplying(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 20*time.Second)
			defer cancel()
			r, err := setupv1connect.NewSetupServiceClient(cli.Conn()).ApplyBlank(ctx, &setupv1.ApplyBlankRequest{})
			if err != nil {
				p.app.Notify("error", "Blank Slate", state.ErrorMessage(err))
				return
			}
			setBlankResp(r)
			note := "Applied blank slate."
			if r != nil && r.GetSaid() != "" {
				note = cleanSetupCopy(r.GetSaid())
			}
			p.app.Notify("success", "Blank Slate", note)
			reload()
		}()
	}

	isBlankStepID := func(id string) bool {
		low := strings.ToLower(strings.TrimSpace(id))
		return low == "blank" || low == "blank-slate" || low == "blank_slate"
	}

	// Reset step-scoped state and manage Blank Slate preview open/close in one effect on curID.
	m.UseEffect(c, func() m.Cleanup {
		setProveRes(nil)
		setPickFilter("")
		setPickIdx(0)
		setPickListFocused(false)
		if isBlankStepID(curID) {
			blankRequestedRef.Current.Store(false)
			loadBlankPreview()
		} else if blankRequestedRef.Current.Swap(false) {
			// Keep an explicit Blank way preview open across an immediate curID shift.
		} else {
			setBlankOpen(false)
		}
		return nil
	}, curID, p.linkRev, p.profile)

	markStep := func(about string, action setupv1.MarkAction, okNote string) {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setBusy(true)
		go func() {
			defer setBusy(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			r, err := setupv1connect.NewSetupServiceClient(cli.Conn()).Mark(ctx, &setupv1.MarkRequest{
				About:  about,
				Action: action,
			})
			if err != nil {
				p.app.Notify("error", "Setup", state.ErrorMessage(err))
				return
			}
			if r != nil {
				setPlan(r)
				if action == setupv1.MarkAction_MARK_ACTION_WAY {
					ws := strings.TrimSpace(r.GetWayStep())
					if ws != "" {
						setSelectedID(ws)
					}
					if !isBlankStepID(ws) && strings.EqualFold(about, "blank") {
						blankRequestedRef.Current.Store(true)
						loadBlankPreview()
					}
				}
			}
			if okNote != "" {
				p.app.Notify("success", "Setup", okNote)
			}
		}()
	}

	startSetup := func(rerun bool, way string) {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setBusy(true)
		go func() {
			defer setBusy(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			r, err := setupv1connect.NewSetupServiceClient(cli.Conn()).Start(ctx, &setupv1.StartRequest{
				Rerun: rerun,
				Way:   way,
			})
			if err != nil {
				p.app.Notify("error", "Setup", state.ErrorMessage(err))
				return
			}
			if r != nil {
				setPlan(r)
				ws := strings.TrimSpace(r.GetWayStep())
				if ws != "" {
					setSelectedID(ws)
				}
				if !isBlankStepID(ws) && strings.EqualFold(way, "blank") {
					blankRequestedRef.Current.Store(true)
					loadBlankPreview()
				}
			}
		}()
	}

	skipAll := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setBusy(true)
		go func() {
			defer setBusy(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			if _, err := setupv1connect.NewSetupServiceClient(cli.Conn()).Skip(ctx, &setupv1.SkipRequest{}); err != nil {
				p.app.Notify("error", "Setup", state.ErrorMessage(err))
				return
			}
			p.app.Notify("info", "Setup", "Skipped remaining setup steps.")
			reload()
		}()
	}

	proveStep := func(id string) {
		cli := p.app.Client()
		if cli == nil || id == "" {
			return
		}
		setProving(true)
		setProveRes(nil)
		go func() {
			defer setProving(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 30*time.Second)
			defer cancel()
			r, err := setupv1connect.NewSetupServiceClient(cli.Conn()).Prove(ctx, &setupv1.ProveRequest{Step: id})
			if err != nil {
				p.app.Notify("error", "Verify step", state.ErrorMessage(err))
				return
			}
			setProveRes(r)
			reload()
		}()
	}

	applyPickOption := func(key string, opt *configv1.Option) {
		cli := p.app.Client()
		if cli == nil || key == "" || opt == nil || pickSaving {
			return
		}
		if opt.GetUnavailable() {
			p.app.Notify("warning", key, "This option is currently unavailable.")
			return
		}
		var enc string
		var err error
		if pickSetting != nil && pickSetting.GetKey() == key {
			enc, err = encodeEditValue(pickSetting, opt.GetValue())
		} else {
			enc, err = icebath.EncodeValue(opt.GetValue())
		}
		if err != nil {
			p.app.Notify("error", key, err.Error())
			return
		}
		title := safePickerTitle(state.CleanText(opt.GetTitle()), oneLineSummary(opt.GetDescription()), opt.GetValue())
		sets := opt.GetSets()
		setPickSaving(true)
		go func() {
			defer setPickSaving(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			cfgSvc := configv1connect.NewConfigServiceClient(cli.Conn())
			var note string
			if len(sets) > 0 {
				vals := make([]*configv1.KeyValue, 0, 1+len(sets))
				vals = append(vals, &configv1.KeyValue{Key: key, Value: enc})
				keys := make([]string, 0, len(sets))
				for k := range sets {
					keys = append(keys, k)
				}
				slices.Sort(keys)
				for _, k := range keys {
					vals = append(vals, &configv1.KeyValue{Key: k, Value: sets[k]})
				}
				resp, serr := cfgSvc.SetAll(ctx, &configv1.SetAllRequest{Values: vals})
				if serr != nil {
					p.app.Notify("error", key, state.ErrorMessage(serr))
					return
				}
				if resp != nil {
					note = state.CleanText(resp.GetNote())
				}
			} else {
				resp, serr := cfgSvc.Set(ctx, &configv1.SetRequest{Key: key, Value: enc})
				if serr != nil {
					p.app.Notify("error", key, state.ErrorMessage(serr))
					return
				}
				if resp != nil {
					note = state.CleanText(resp.GetNote())
				}
			}
			p.app.Notify("success", title, cmp.Or(note, "Saved "+key+"."))
			setPickRev(pickRev + 1)
			reload()
		}()
	}

	py := max(1, L.PaneY)

	var leftBody m.Node
	switch {
	case loading && len(steps) == 0:
		leftBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, py)},
			m.Spinner(m.SpinnerProps{Label: "Loading steps…"}),
		)
	case len(steps) == 0:
		emptyMsg := "No setup steps available."
		if loadErr != "" {
			emptyMsg = "Could not load setup steps."
		}
		leftBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, py)},
			m.Text(emptyMsg, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
		)
	default:
		stepsVisH := max(1, winH-16)
		rowRightPad := max(0, L.PaneX-1)
		if len(steps) > stepsVisH {
			rowRightPad = L.ScrollGap
		}
		leftBody = m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)).PadTRBL(py, 0, py, 0),
			OnFocusCapture: func(*m.FocusEvent) {
				stepsListFocusedRef.Current = true
			},
			OnBlurCapture: func(*m.FocusEvent) {
				stepsListFocusedRef.Current = false
			},
			OnKeyDownCapture: func(ev *m.KeyEvent) {
				if !stepsListFocusedRef.Current || ev.Mod != m.ModNone || (ev.Key != m.KeyEnter && ev.Key != m.KeyRight) {
					return
				}
				if appHandle.SetFocus == nil || cur == nil {
					return
				}
				ev.StopPropagation()
				ev.PreventDefault()
				stepID := cur.GetId()
				setting := strings.TrimSpace(cur.GetSetting())
				var targetFocusID string
				switch {
				case hasInlinePicker:
					hasMatch := false
					if len(pickOpts) > 0 {
						pq := strings.ToLower(strings.TrimSpace(pickFilter))
						hasMatch = pq == ""
						if !hasMatch {
							for _, o := range pickOpts {
								rawTitle := state.CleanText(o.GetTitle())
								rawDesc := oneLineSummary(o.GetDescription())
								safeTitle := safePickerTitle(rawTitle, rawDesc, o.GetValue())
								hay := strings.ToLower(safeTitle + " " + rawTitle + " " + o.GetValue() + " " + rawDesc + " " + o.GetGroup() + " " + o.GetBadge())
								if strings.Contains(hay, pq) {
									hasMatch = true
									break
								}
							}
						}
					}
					if hasMatch {
						targetFocusID = "setup-pick-list-" + setting
					} else {
						targetFocusID = "setup-pick-filter"
					}
				case stepID == "model" || strings.HasPrefix(cur.GetSlash(), "/provider"):
					targetFocusID = "setup-open-prov"
				case setting != "" || cur.GetArea() != "":
					targetFocusID = "setup-open-settings"
				case cur.GetSlash() != "":
					targetFocusID = "setup-run-slash"
				case isBlankStepID(stepID) && !blankOpen:
					targetFocusID = "setup-blank-preview"
				case cur.GetState() != setupv1.StepState_STEP_STATE_DONE && cur.GetState() != setupv1.StepState_STEP_STATE_GONE && !cur.GetFound().GetDone() && !cur.GetProved():
					targetFocusID = "setup-reviewed"
				case cur.GetState() == setupv1.StepState_STEP_STATE_SKIPPED:
					targetFocusID = "setup-unskip"
				default:
					targetFocusID = "setup-finish"
				}
				if narrowSingle && narrowPane != "detail" {
					pendingFocusIDRef.Current = targetFocusID
					setNarrowPane("detail")
					return
				}
				appHandle.SetFocus(targetFocusID)
			},
		}, m.VirtualList(m.VirtualListProps[*setupv1.Step]{
			ID:         "setup-steps-list",
			AutoFocus:  !narrowSingle || narrowPane != "detail",
			Items:      steps,
			Selected:   &selIdx,
			ItemHeight: 1,
			ItemKey:    func(s *setupv1.Step) string { return s.GetId() },
			Style:      m.NewStyle().WPct(100).HPct(100),
			OnSelect: func(_ int, s *setupv1.Step) {
				blankRequestedRef.Current.Store(false)
				setSelectedID(s.GetId())
			},
			RenderItem: func(s *setupv1.Step, _ int, selected, focused bool) m.Node {
				mark := "◦"
				markCol := th.FGSecondary
				titleCol := th.FG
				neutralMark := true
				switch {
				case s.GetProved() || s.GetFound().GetDone() || s.GetState() == setupv1.StepState_STEP_STATE_DONE:
					mark, markCol, neutralMark = "✓", th.Success, false
				case s.GetState() == setupv1.StepState_STEP_STATE_GONE:
					mark, markCol, titleCol = "✓", th.FGSecondary, th.FGSecondary
				case s.GetState() == setupv1.StepState_STEP_STATE_SKIPPED:
					mark, markCol, titleCol = "-", th.FGSecondary, th.FGSecondary
				case s.GetNeeded():
					mark, markCol, neutralMark = "●", th.Warning, false
				}
				if selected && neutralMark {
					markCol = th.FG
					if focused {
						markCol = th.FGHighlightStrong
					}
				}
				markStyle := m.NewStyle().W(2).Fixed().FGColor(markCol).NoWrapText()
				titleStyle := m.NewStyle().Grow(1).MinW(0).FGColor(titleCol).Truncate()
				if selected {
					if focused {
						titleStyle = titleStyle.FGColor(th.FGHighlightStrong).Bold()
					} else {
						titleStyle = titleStyle.FGColor(th.FG)
					}
				}
				content := m.HStack(
					m.Text(mark, markStyle),
					m.Text(state.CleanText(s.GetTitle()), titleStyle),
				).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter))
				return listRowFocus(L, th, selected, focused, rowRightPad, content)
			},
		}))
	}

	footerText := "Waiting for setup plan"
	if len(steps) > 0 {
		footerText = fmt.Sprintf("%d/%d done", doneCount, len(steps))
		if reqUndone > 0 {
			footerText += fmt.Sprintf(" · %d required", reqUndone)
		} else {
			footerText += " · ready"
		}
	}

	started := plan != nil && (plan.GetResumed() || plan.GetProgress().GetStarted() != nil)
	startLabel := "Start Setup"
	if !narrowSingle && L.ListColW <= 28 {
		startLabel = "Start"
	}
	startVariant, startRole := m.ButtonSolid, m.RolePrimary
	if started {
		startLabel = "Restart"
		startVariant, startRole = m.ButtonFlat, m.RoleDefault
	}

	footerActions := m.HStack(
		uiBtn("setup-start", startLabel, startVariant, startRole, busy, func() {
			startSetup(started, "")
		}),
		uiBtn("setup-skip-all", "Skip All", m.ButtonText, m.RoleDefault, busy, skipAll),
	).Gap(0).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(L.GapInline, 0).WrapItems())

	leftFooter := m.VStack(
		m.Text(footerText, m.NewStyle().FGColor(th.FGSecondary).Truncate()),
		footerActions,
	).Gap(1).Style(m.NewStyle().WPct(100).Fixed().PadTRBL(py, L.PaneX, py, L.PaneX))

	leftCol := m.Box(m.Props{Style: L.listColStyle(th)},
		paneHeader(L, th, paneTitleText(th, "Setup Steps"), refreshBtn("setup-refresh", "Refresh", reload)),
		leftBody,
		m.Divider(),
		leftFooter,
	)

	rightHeaderTitle := "Setup"
	var rightHeaderTag m.Node
	if cur != nil {
		rightHeaderTitle = state.CleanText(cur.GetTitle())
		stLabel, stCol := "Optional", th.FGSecondary
		switch {
		case cur.GetProved():
			stLabel, stCol = "Verified", th.Success
		case cur.GetFound().GetDone() || cur.GetState() == setupv1.StepState_STEP_STATE_DONE:
			stLabel, stCol = "Configured", th.Success
		case cur.GetState() == setupv1.StepState_STEP_STATE_GONE:
			stLabel, stCol = "Reviewed", th.FGSecondary
		case cur.GetState() == setupv1.StepState_STEP_STATE_SKIPPED:
			stLabel, stCol = "Skipped", th.FGSecondary
		case cur.GetNeeded():
			stLabel, stCol = "Required", th.Warning
		}
		rightHeaderTag = statusTag(th, stLabel, stCol)
	}

	finishDisabled := busy || plan == nil || hasRequiredUndone
	finishVariant, finishRole := m.ButtonSolid, m.RoleSuccess
	if finishDisabled {
		finishVariant, finishRole = m.ButtonFlat, m.RoleDefault
	}
	stepPos := ""
	if len(steps) > 0 {
		if narrowSingle && cur != nil {
			stepPos = fmt.Sprintf("%s · Step %d of %d", rightHeaderTitle, selIdx+1, len(steps))
		} else {
			stepPos = fmt.Sprintf("Step %d of %d", selIdx+1, len(steps))
		}
	}

	var topRightControls []m.Node
	var topRightWidths []int
	if plan != nil && len(plan.GetWays()) > 0 {
		activeWay := plan.GetWay()
		for _, w := range plan.GetWays() {
			wayID := w.GetId()
			wayTitle := cmp.Or(state.CleanText(w.GetTitle()), humanLabel(wayID))
			isWay := wayID == activeWay
			topRightWidths = append(topRightWidths, m.StringWidth(wayTitle)+2)
			topRightControls = append(topRightControls, segmentedChip("setup-way-"+wayID, wayTitle, m.Color{}, isWay, func() {
				if busy {
					return
				}
				if started {
					markStep(wayID, setupv1.MarkAction_MARK_ACTION_WAY, "Switched setup mode to "+wayTitle+".")
				} else {
					startSetup(false, wayID)
				}
			}))
		}
		topRightWidths = append(topRightWidths, 1)
		topRightControls = append(topRightControls, m.Text("│", m.NewStyle().FGColor(th.Border).NoWrapText().Fixed()))
	}
	topRightWidths = append(topRightWidths, m.StringWidth("Finish")+4)
	topRightControls = append(topRightControls, uiBtn("setup-finish", "Finish", finishVariant, finishRole, finishDisabled, func() {
		markStep("", setupv1.MarkAction_MARK_ACTION_FINISH, "Setup finished.")
	}))

	rightContentW := max(20, (winW-L.ListColW)-2*L.PaneX)
	if narrowSingle {
		rightContentW = max(20, winW-2*L.PaneX)
	}

	var headerBlock []m.Node
	headerBlockH := 0
	if rightContentW < 64 {
		if stepPos != "" {
			headerBlock = append(headerBlock, m.Text(stepPos, m.NewStyle().FGColor(th.FGSecondary).Truncate()))
			headerBlockH++
		}
		headerBlock = append(headerBlock, m.HStack(topRightControls...).Gap(0).Style(
			m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(L.GapInline, 0).WrapItems(),
		))
		headerBlockH += settingsWrapRowLines(topRightWidths, L.GapInline, rightContentW)
	} else {
		headerBlock = append(headerBlock, m.HStack(
			m.Text(stepPos, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
			m.HStack(topRightControls...).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed()),
		).Gap(L.GapCol).Style(m.NewStyle().WPct(100).Fixed().Align(m.AlignCenter)))
		headerBlockH++
	}

	if loadErr != "" {
		errText := "Failed to load setup plan: " + loadErr
		headerBlock = append(headerBlock, m.Text(errText, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
		headerBlockH += settingsWrappedLines(errText, rightContentW)
	}
	if loading && plan == nil {
		headerBlock = append(headerBlock, m.Spinner(m.SpinnerProps{Label: "Loading setup plan…"}))
		headerBlockH++
	}
	if plan != nil && plan.GetSaid() != "" {
		planSaid := cleanSetupCopy(plan.GetSaid())
		headerBlock = append(headerBlock, m.Text(planSaid, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
		headerBlockH += settingsWrappedLines(planSaid, rightContentW)
	}
	var shortAbout m.Node
	shortAboutLines := 0
	if cur != nil {
		about := cleanSetupCopy(cur.GetAbout())
		aboutLines := settingsWrappedLines(about, rightContentW)
		if shortH {
			if about != "" {
				shortAbout = m.Text(about, m.NewStyle().FGColor(th.FG).WrapMode(m.WrapWord))
				shortAboutLines = aboutLines
			}
		} else {
			headerBlock = append(headerBlock, m.Divider())
			headerBlockH++
			if about != "" {
				headerBlock = append(headerBlock, m.Text(about, m.NewStyle().FGColor(th.FG).WrapMode(m.WrapWord)))
				headerBlockH += aboutLines
			}
		}
	}

	detail := []m.Node{
		m.VStack(headerBlock...).Gap(0).Style(m.NewStyle().WPct(100)),
	}
	estDetailH := 2*py + headerBlockH
	if shortAbout != nil {
		detail = append(detail, shortAbout)
		estDetailH += shortAboutLines
	}

	availH := max(1, winH-8)

	var blankCard m.Node
	blankH := 0
	if blankOpen {
		var blankItems []m.Node
		blankApplyBtn := uiBtnLoading("setup-blank-apply", "Apply Blank Slate", m.ButtonSolid, m.RoleWarning, blankLoading || blankApplying || blankResp == nil, blankApplying, applyBlankSlate)
		blankHideBtn := uiBtn("setup-blank-close", "Hide", m.ButtonFlat, m.RoleDefault, false, func() {
			blankRequestedRef.Current.Store(false)
			setBlankOpen(false)
		})
		blankHeaderStacked := rightContentW < 60
		if blankHeaderStacked {
			blankItems = append(blankItems,
				m.Text("Blank Slate Preview", m.NewStyle().FGColor(th.FGHighlight).Bold().Truncate()),
				m.HStack(blankApplyBtn, blankHideBtn).Gap(0).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(L.GapInline, 0).WrapItems()),
			)
		} else {
			blankItems = append(blankItems, m.HStack(
				m.Text("Blank Slate Preview", m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
				blankApplyBtn,
				blankHideBtn,
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
		}
		if blankErr != "" {
			blankItems = append(blankItems, m.Text("Preview failed: "+blankErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
		} else if blankLoading && blankResp == nil {
			blankItems = append(blankItems, m.Spinner(m.SpinnerProps{Label: "Loading blank slate preview…"}))
		} else if blankResp != nil {
			if said := cleanSetupCopy(blankResp.GetSaid()); said != "" {
				blankItems = append(blankItems, m.Text(said, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
			}
			if len(blankResp.GetBlanks()) == 0 {
				blankItems = append(blankItems, m.Text("No optional features to disable.", m.NewStyle().FGColor(th.FGSecondary)))
			} else {
				var rows []m.Node
				for i, b := range blankResp.GetBlanks() {
					tagLbl, tagCol := "Will disable", th.Warning
					if b.GetAlready() {
						tagLbl, tagCol = "Already off", th.FGSecondary
					}
					rows = append(rows, m.HStack(
						m.Text(cmp.Or(state.CleanText(b.GetTitle()), b.GetKey()), m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).Truncate()),
						statusTag(th, tagLbl, tagCol),
					).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key(fmt.Sprintf("bl-%d", i)))
				}
				blankItems = append(blankItems, m.VStack(rows...).Gap(0).Style(m.NewStyle().WPct(100)))
			}
		}
		blankH = 5 + len(blankResp.GetBlanks())
		if blankHeaderStacked {
			blankH++
		}
		blankCard = cardBox(L, th, true, blankItems...)
	}

	if cur != nil {
		stepID := cur.GetId()

		if f := cur.GetFound(); f != nil && (f.GetSaid() != "" || len(f.GetOffers()) > 0) {
			var insStatus m.Node
			insStatusLabel := ""
			if f.GetDone() {
				insStatusLabel = "Ready"
				insStatus = statusTag(th, insStatusLabel, th.Success)
			} else if f.GetLacks() || cur.GetNeeded() {
				insStatusLabel = "Needs setup"
				insStatus = statusTag(th, insStatusLabel, th.Warning)
			}
			bodyText, detectedText := splitDetectedLine(cleanSetupCopy(f.GetSaid()), f.GetOffers())
			rest := strings.TrimPrefix(detectedText, "Detected: ")

			if hasInlinePicker && rest != "" {
				// Keep inline picker steps quiet and uncluttered with a single Detected status row.
				statusParts := make([]m.Node, 0, 2)
				prefixW := m.StringWidth("Detected:") + 1
				if insStatus != nil {
					statusParts = append(statusParts, insStatus)
					prefixW += m.StringWidth(insStatusLabel) + L.GapInline
				}
				statusParts = append(statusParts, m.HStack(
					m.Text("Detected:", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
					m.Text(rest, m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).WrapMode(m.WrapWord)),
				).Gap(1).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignStart)))
				detLines := settingsWrappedLines(rest, max(1, rightContentW-prefixW))
				estDetailH += detLines
				detail = append(detail, m.HStack(statusParts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignStart)))
			} else {
				var summaryLines []m.Node
				estInspectH := 0
				if insStatus != nil || bodyText != "" {
					var lineParts []m.Node
					linePrefixW := 0
					if insStatus != nil {
						lineParts = append(lineParts, insStatus)
						linePrefixW += m.StringWidth(insStatusLabel)
					}
					if bodyText != "" {
						if len(lineParts) > 0 {
							lineParts = append(lineParts, m.Text("·", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()))
							linePrefixW += 2*L.GapInline + 1
						}
						lineParts = append(lineParts, m.Text(bodyText, m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).WrapMode(m.WrapWord)))
						estInspectH += settingsWrappedLines(bodyText, max(1, rightContentW-linePrefixW))
					} else {
						estInspectH++
					}
					summaryLines = append(summaryLines, m.HStack(lineParts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignStart)))
				}
				if rest != "" {
					summaryLines = append(summaryLines, m.HStack(
						m.Text("Detected:", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
						m.Text(rest, m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).WrapMode(m.WrapWord)),
					).Gap(1).Style(m.NewStyle().WPct(100).Align(m.AlignStart)))
					estInspectH += settingsWrappedLines(rest, max(1, rightContentW-m.StringWidth("Detected:")-1))
				}
				if len(summaryLines) > 0 {
					estDetailH += estInspectH
					detail = append(detail, m.VStack(summaryLines...).Gap(0).Style(m.NewStyle().WPct(100)))
				}
			}
		}

		// Build step action buttons and optional verification card ahead of the inline picker
		// so pickMaxH can size dynamically from exact remaining viewport height.
		var actBtns []m.Node
		var actBtnWidths []int
		addActBtn := func(lbl string, textVariant, loadingSpin bool, btn m.Node) {
			padW := 4
			if textVariant {
				padW = 0
			}
			w := m.StringWidth(lbl) + padW
			if loadingSpin {
				w += 2
			}
			actBtns = append(actBtns, btn)
			actBtnWidths = append(actBtnWidths, w)
		}
		if stepID == "model" || strings.HasPrefix(cur.GetSlash(), "/provider") {
			addActBtn("Open Providers", false, false, uiBtn("setup-open-prov", "Open Providers", m.ButtonSolid, m.RolePrimary, false, p.openProviders))
		} else if curSetting != "" || cur.GetArea() != "" {
			sec, key := cur.GetArea(), curSetting
			v, r := m.ButtonSolid, m.RolePrimary
			lbl := "Configure in Settings"
			isText := false
			if hasInlinePicker && len(pickOpts) > 0 {
				v, r = m.ButtonText, m.RoleDefault
				lbl = "Open in Settings"
				isText = true
			}
			addActBtn(lbl, isText, false, uiBtn("setup-open-settings", lbl, v, r, false, func() {
				if p.openSettings != nil {
					p.openSettings(sec, key)
				}
			}))
		} else if cur.GetSlash() != "" {
			cmd := cur.GetSlash()
			lbl := "Run " + cmd
			addActBtn(lbl, false, false, uiBtn("setup-run-slash", lbl, m.ButtonSolid, m.RolePrimary, false, func() {
				p.app.Send(cmd)
				if p.openChat != nil {
					p.openChat()
				}
			}))
		}
		if isBlankStepID(stepID) && !blankOpen {
			addActBtn("Preview Blank Slate", false, blankLoading, uiBtnLoading("setup-blank-preview", "Preview Blank Slate", m.ButtonFlat, m.RolePrimary, blankLoading, blankLoading, loadBlankPreview))
		}
		if cur.GetProves() {
			addActBtn("Verify", true, proving, uiBtnLoading("setup-verify", "Verify", m.ButtonText, m.RoleDefault, proving, proving, func() {
				proveStep(stepID)
			}))
		}
		stepAlreadyDone := cur.GetProved() || cur.GetFound().GetDone() || cur.GetState() == setupv1.StepState_STEP_STATE_DONE || cur.GetState() == setupv1.StepState_STEP_STATE_GONE
		if !stepAlreadyDone {
			addActBtn("Mark Reviewed", true, false, uiBtn("setup-reviewed", "Mark Reviewed", m.ButtonText, m.RoleDefault, busy, func() {
				markStep(stepID, setupv1.MarkAction_MARK_ACTION_GONE, "Step marked reviewed.")
			}))
		}
		if cur.GetState() == setupv1.StepState_STEP_STATE_SKIPPED {
			addActBtn("Unskip", true, false, uiBtn("setup-unskip", "Unskip", m.ButtonText, m.RoleDefault, busy, func() {
				markStep(stepID, setupv1.MarkAction_MARK_ACTION_UNSKIP, "")
			}))
		} else if !stepAlreadyDone {
			addActBtn("Skip Step", true, false, uiBtn("setup-skip-step", "Skip Step", m.ButtonText, m.RoleDefault, busy, func() {
				markStep(stepID, setupv1.MarkAction_MARK_ACTION_SKIP, "")
			}))
		}
		actBtnLines := settingsWrapRowLines(actBtnWidths, L.GapInline, rightContentW)

		var proveCard m.Node
		proveH := 0
		if proveRes != nil {
			proveText := cleanSetupCopy(proveRes.GetSaid())
			proveCardW := max(16, rightContentW-2*L.CardX-2)
			provePadY := 0
			if !shortH {
				provePadY = 2 * L.CardY
			}
			proveH = 2 + provePadY + 1 + max(1, settingsWrappedLines(proveText, proveCardW))
			col := th.Error
			title := "Check failed"
			if proveRes.GetWorked() {
				col = th.Success
				title = "Check passed"
			}
			proveCard = cardBox(L, th, shortH, m.VStack(
				m.Text(title, m.NewStyle().FGColor(col).Bold()),
				m.Text(proveText, m.NewStyle().FGColor(th.FG).WrapMode(m.WrapWord)),
			).Gap(0).Style(m.NewStyle().WPct(100)))
		}

		// Inline live filterable VirtualList picker when this setup step binds a Config setting (such as language.use).
		if hasInlinePicker {
			pq := strings.ToLower(strings.TrimSpace(pickFilter))
			filteredOpts := make([]*configv1.Option, 0, len(pickOpts))
			for _, o := range pickOpts {
				if pq != "" {
					rawTitle := state.CleanText(o.GetTitle())
					rawDesc := oneLineSummary(o.GetDescription())
					safeTitle := safePickerTitle(rawTitle, rawDesc, o.GetValue())
					hay := strings.ToLower(safeTitle + " " + rawTitle + " " + o.GetValue() + " " + rawDesc + " " + o.GetGroup() + " " + o.GetBadge())
					if !strings.Contains(hay, pq) {
						continue
					}
				}
				filteredOpts = append(filteredOpts, o)
			}
			effPickIdx := pickIdx
			if len(filteredOpts) == 0 {
				effPickIdx = 0
			} else if effPickIdx >= len(filteredOpts) {
				effPickIdx = len(filteredOpts) - 1
			} else if effPickIdx < 0 {
				effPickIdx = 0
			}

			var selectedOpt *configv1.Option
			if len(filteredOpts) > 0 {
				selectedOpt = filteredOpts[effPickIdx]
			}

			pickTopStacked := rightContentW < 60
			pickHeaderH := 1
			if pickTopStacked {
				pickHeaderH++
			}
			if pickNote != "" {
				pickHeaderH++
			}
			pickListPadTop := 1
			totalDetailElems := len(detail) + 4 // picker divider + picker + actions divider + action buttons
			if proveCard != nil {
				totalDetailElems++
			}
			if blankCard != nil {
				totalDetailElems++
			}
			nonPickerDetailH := estDetailH + 1 + pickHeaderH + pickListPadTop + 1 + actBtnLines + proveH + blankH + max(0, totalDetailElems-1)*L.GapBlock
			if availH-nonPickerDetailH < 3 && pickListPadTop > 0 {
				pickListPadTop = 0
				nonPickerDetailH--
			}
			pickMaxH := max(3, min(setupPickerTallMaxH, availH-nonPickerDetailH))
			pickListH := min(pickMaxH, len(filteredOpts))

			pickerTitle := fmt.Sprintf("Select %s", curSetting)
			if len(pickOpts) > 0 {
				if pq != "" {
					pickerTitle = fmt.Sprintf("Options (%d of %d)", len(filteredOpts), len(pickOpts))
				} else {
					pickerTitle = fmt.Sprintf("Options (%d)", len(pickOpts))
				}
			}

			pickFilterBoxStyle := m.NewStyle().Grow(1).MinW(16)
			if pickTopStacked {
				pickFilterBoxStyle = m.NewStyle().WPct(100)
			}
			pickFilterNode := m.Box(m.Props{
				Style: pickFilterBoxStyle,
				OnFocusCapture: func(*m.FocusEvent) {
					pickFilterFocusedRef.Current = true
					setPickFilterFocused(true)
				},
				OnBlurCapture: func(*m.FocusEvent) {
					pickFilterFocusedRef.Current = false
					setPickFilterFocused(false)
				},
			}, m.Input(m.InputProps{
				ID:          "setup-pick-filter",
				Value:       &pickFilter,
				Placeholder: "Filter choices…",
				Rounded:     m.RadiusNone,
				OnChange: func(v string) {
					setPickFilter(v)
					setPickIdx(0)
				},
				OnSubmit: func(string) {
					if len(filteredOpts) > 0 {
						applyPickOption(curSetting, filteredOpts[effPickIdx])
					} else if appHandle.SetFocus != nil {
						appHandle.SetFocus("setup-pick-list-" + curSetting)
					}
				},
				OnKeyDown: func(ev *m.KeyEvent) {
					if ev.Mod != m.ModNone {
						return
					}
					switch ev.Key {
					case m.KeyDown:
						if len(filteredOpts) > 0 {
							ev.StopPropagation()
							ev.PreventDefault()
							setPickIdx(min(len(filteredOpts)-1, effPickIdx+1))
						}
					case m.KeyUp:
						if len(filteredOpts) > 0 {
							ev.StopPropagation()
							ev.PreventDefault()
							setPickIdx(max(0, effPickIdx-1))
						}
					case m.KeyPageDown:
						if len(filteredOpts) > 0 {
							ev.StopPropagation()
							ev.PreventDefault()
							setPickIdx(min(len(filteredOpts)-1, effPickIdx+max(1, pickListH)))
						}
					case m.KeyPageUp:
						if len(filteredOpts) > 0 {
							ev.StopPropagation()
							ev.PreventDefault()
							setPickIdx(max(0, effPickIdx-max(1, pickListH)))
						}
					case m.KeyEscape:
						ev.StopPropagation()
						ev.PreventDefault()
						if pickFilter != "" {
							setPickFilter("")
							setPickIdx(0)
						} else if appHandle.SetFocus != nil {
							appHandle.SetFocus("setup-pick-list-" + curSetting)
						}
					}
				},
				Style: formInputStyle(th).WPct(100),
			}))
			var pickActionNodes []m.Node
			if pickFilter != "" {
				pickActionNodes = append(pickActionNodes, uiBtn("setup-pick-clear", "Clear", m.ButtonText, m.RoleDefault, false, func() {
					setPickFilter("")
					setPickIdx(0)
				}))
			}
			pickApplyVariant, pickApplyRole := m.ButtonFlat, m.RoleDefault
			if pickFilterFocused || pickListFocused {
				pickApplyVariant, pickApplyRole = m.ButtonSolid, m.RolePrimary
			}
			pickActionNodes = append(pickActionNodes, uiBtnLoading(
				"setup-pick-apply",
				"Apply",
				pickApplyVariant,
				pickApplyRole,
				selectedOpt == nil || selectedOpt.GetUnavailable() || pickSaving,
				pickSaving,
				func() { applyPickOption(curSetting, selectedOpt) },
			))

			var pickChildren []m.Node
			if pickTopStacked {
				pickChildren = append(pickChildren,
					m.HStack(
						m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0).Clip()}, microLabel(th, pickerTitle)),
						m.HStack(pickActionNodes...).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed()),
					).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
					pickFilterNode,
				)
			} else {
				pickTopItems := append([]m.Node{
					m.Box(m.Props{Style: m.NewStyle().Fixed()}, microLabel(th, pickerTitle)),
					pickFilterNode,
				}, pickActionNodes...)
				pickChildren = append(pickChildren, m.HStack(pickTopItems...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
			}
			if pickNote != "" {
				pickChildren = append(pickChildren, m.Text(pickNote, m.NewStyle().FGColor(th.FGSecondary).Truncate()))
			}

			pickBodyH := pickListH + pickListPadTop
			switch {
			case pickLoading && len(pickOpts) == 0:
				pickChildren = append(pickChildren, m.Spinner(m.SpinnerProps{Label: "Loading options…"}))
				pickBodyH = 1
			case pickErr != "" && len(pickOpts) == 0:
				errText := "Could not load options: " + pickErr
				pickChildren = append(pickChildren, m.Text(errText, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
				pickBodyH = settingsWrappedLines(errText, rightContentW)
			case len(filteredOpts) == 0:
				pickChildren = append(pickChildren, m.Text("No choices match your filter.", m.NewStyle().FGColor(th.FGSecondary)))
				pickBodyH = 1
			default:
				pickScrolls := len(filteredOpts) > pickListH
				pickRowRightPad := 0
				if pickScrolls {
					pickRowRightPad = L.ScrollGap
				}
				titleColW := 0
				for _, o := range filteredOpts {
					rawTitle := state.CleanText(o.GetTitle())
					rawDesc := oneLineSummary(o.GetDescription())
					t := safePickerTitle(rawTitle, rawDesc, o.GetValue())
					if w := m.StringWidth(t); w > titleColW {
						titleColW = w
					}
				}
				pickerInnerW := max(16, rightContentW)
				maxTitleW := min(26, max(12, pickerInnerW*45/100))
				titleColW = min(maxTitleW, max(12, titleColW))
				settingKey := curSetting
				pickChildren = append(pickChildren, m.Box(m.Props{
					Style:          m.NewStyle().WPct(100).H(pickListH+pickListPadTop).Fixed().PadTRBL(pickListPadTop, 0, 0, 0),
					OnFocusCapture: func(*m.FocusEvent) { setPickListFocused(true) },
					OnBlurCapture:  func(*m.FocusEvent) { setPickListFocused(false) },
				}, m.VirtualList(m.VirtualListProps[*configv1.Option]{
					ID:         "setup-pick-list-" + settingKey,
					Items:      filteredOpts,
					Selected:   &effPickIdx,
					ItemHeight: 1,
					ItemKey:    func(o *configv1.Option) string { return o.GetValue() + "\x00" + o.GetTitle() },
					Style:      m.NewStyle().WPct(100).HPct(100),
					OnSelect:   func(i int, _ *configv1.Option) { setPickIdx(i) },
					OnActivate: func(i int, o *configv1.Option) {
						setPickIdx(i)
						applyPickOption(settingKey, o)
					},
					RenderItem: func(o *configv1.Option, _ int, selected, focused bool) m.Node {
						rawTitle := state.CleanText(o.GetTitle())
						rawDesc := oneLineSummary(o.GetDescription())
						title := safePickerTitle(rawTitle, rawDesc, o.GetValue())
						var metaParts []string
						if o.GetValue() != "" && !strings.EqualFold(o.GetValue(), title) {
							metaParts = append(metaParts, o.GetValue())
						}
						if b := state.CleanText(o.GetBadge()); b != "" && !strings.EqualFold(b, title) {
							metaParts = append(metaParts, b)
						}
						if rawDesc != "" && !strings.EqualFold(rawDesc, title) && !strings.EqualFold(rawDesc, o.GetValue()) && !hasUnsupportedTerminalScript(rawDesc) {
							metaParts = append(metaParts, rawDesc)
						}
						if o.GetUnavailable() {
							metaParts = append(metaParts, "unavailable")
						}
						pickerActive := focused || pickFilterFocused
						titleSt := m.NewStyle().W(titleColW).Fixed().FGColor(th.FG).Truncate()
						if o.GetUnavailable() {
							titleSt = titleSt.FGColor(th.FGDisabled)
						}
						metaSt := m.NewStyle().Grow(1).MinW(0).FGColor(th.FGSecondary).Truncate()
						if selected && !o.GetUnavailable() {
							if pickerActive {
								titleSt = titleSt.FGColor(th.FGHighlightStrong).Bold()
								metaSt = metaSt.FGColor(th.FGHighlight)
							} else {
								titleSt = titleSt.FGColor(th.FG)
							}
						}
						rowParts := []m.Node{
							m.Text(title, titleSt),
						}
						if len(metaParts) > 0 {
							rowParts = append(rowParts, m.Text(strings.Join(metaParts, " · "), metaSt))
						} else {
							rowParts = append(rowParts, m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0)}))
						}
						if o.GetCurrent() {
							curCol := th.Success
							if selected && pickerActive {
								curCol = th.FGHighlightStrong
							}
							rowParts = append(rowParts, m.Text("✓ Current", m.NewStyle().FGColor(curCol).Bold().NoWrapText().Fixed()))
						}
						content := m.HStack(rowParts...).Gap(L.GapCol).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter))
						return listRowFocusPad(L, th, selected, pickerActive, 0, pickRowRightPad, content)
					},
				})))
			}
			estDetailH += 1 + pickHeaderH + pickBodyH
			detail = append(detail, m.Divider(), m.VStack(pickChildren...).Gap(0).Style(m.NewStyle().WPct(100)))
		}

		if len(actBtns) > 0 {
			estDetailH += 1 + actBtnLines
			detail = append(detail, m.Divider(), m.HStack(actBtns...).Gap(0).Style(m.NewStyle().WPct(100).GapXY(L.GapInline, 0).WrapItems()))
		}

		if proveCard != nil {
			estDetailH += proveH
			detail = append(detail, proveCard)
		}
	}

	if blankCard != nil {
		estDetailH += blankH
		detail = append(detail, blankCard)
	}

	estDetailH += max(0, len(detail)-1) * L.GapBlock
	setupDetailScrolls := estDetailH > availH

	detailScroll := m.ScrollView(m.ScrollViewProps{
		ID:        "setup-detail-scroll",
		Focusable: setupDetailScrolls,
		Style:     m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
	}, m.VStack(detail...).Gap(L.GapBlock).Style(cardScrollPad(L, setupDetailScrolls)))

	if narrowSingle {
		switcher := m.HStack(
			segmentedChip("setup-pane-steps", "Setup Steps", m.Color{}, narrowPane != "detail", func() {
				pendingFocusIDRef.Current = "setup-steps-list"
				setNarrowPane("steps")
			}),
			segmentedChip("setup-pane-detail", "Step Details", m.Color{}, narrowPane == "detail", func() {
				setNarrowPane("detail")
			}),
		).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).MinW(0).Clip())
		if narrowPane == "detail" {
			return m.Box(m.Props{
				Style: m.NewStyle().WPct(100).HPct(100).Col().Clip(),
				OnKeyDownCapture: func(ev *m.KeyEvent) {
					if anyUIModalOpen() || ev.Key != m.KeyEscape || ev.Mod != m.ModNone {
						return
					}
					if pickFilterFocusedRef.Current && pickFilter != "" {
						return
					}
					ev.StopPropagation()
					ev.PreventDefault()
					pendingFocusIDRef.Current = "setup-steps-list"
					setNarrowPane("steps")
				},
			},
				paneHeader(L, th, switcher, rightHeaderTag),
				detailScroll,
			)
		}
		return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Col().Clip()},
			paneHeader(L, th, switcher, refreshBtn("setup-refresh", "Refresh", reload)),
			leftBody,
			m.Divider(),
			leftFooter,
		)
	}

	rightCol := m.Box(m.Props{Style: m.NewStyle().Flex(1).MinW(0).HPct(100).Col()},
		paneHeader(L, th, paneTitleText(th, rightHeaderTitle), rightHeaderTag),
		detailScroll,
	)

	return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Row()},
		leftCol,
		rightCol,
	)
})

// 2. Security, Approvals, Emergency Stop, Vault & Secrets
var sysSecurityComp = m.Component(func(c *m.Ctx, p sysSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	L := p.layout

	activeSess := m.UseStore(c, p.app.Active)
	sessionID := activeSess.ID

	// Emergency stop state (PauseService).
	pauseResp, setPauseResp := m.UseState(c, (*pausev1.GetResponse)(nil))
	pauseReason, setPauseReason := m.UseState(c, "")
	pauseBusy, setPauseBusy := m.UseState(c, false)
	pauseErr, setPauseErr := m.UseState(c, "")

	// Approvals state (ApprovalsService).
	apprResp, setApprResp := m.UseState(c, (*approvalsv1.ListResponse)(nil))
	profileApprMode, setProfileApprMode := m.UseState(c, "")
	apprLoading, setApprLoading := m.UseState(c, false)
	apprErr, setApprErr := m.UseState(c, "")
	apprBusy, setApprBusy := m.UseState(c, false)
	newRule, setNewRule := m.UseState(c, "")

	// Security audit state (SecurityService).
	secReport, setSecReport := m.UseState(c, (*securityv1.Report)(nil))
	secLoading, setSecLoading := m.UseState(c, false)
	secScanning, setSecScanning := m.UseState(c, false)
	secBusy, setSecBusy := m.UseState(c, false)
	secErr, setSecErr := m.UseState(c, "")
	showDismissed, setShowDismissed := m.UseState(c, false)

	// Vault & Secrets state (VaultService, SecretService).
	vaultResp, setVaultResp := m.UseState(c, (*vaultv1.ListResponse)(nil))
	vaultErr, setVaultErr := m.UseState(c, "")
	vaultBusy, setVaultBusy := m.UseState(c, false)
	unlockSourceName, setUnlockSourceName := m.UseState(c, "")
	unlockSourceLabel, setUnlockSourceLabel := m.UseState(c, "")
	unlockPassBuf, setUnlockPassBuf := m.UseState(c, "")
	secretsResp, setSecretsResp := m.UseState(c, (*secretsv1.SourcesResponse)(nil))
	secretsErr, setSecretsErr := m.UseState(c, "")
	secretsBusy, setSecretsBusy := m.UseState(c, false)
	narrowPane, setNarrowPane := m.UseState(c, "controls")
	pendingFocusIDRef := m.UseRef(c, "")

	narrow := win.W > 0 && win.W < secNarrowBreakpoint
	secWinH := win.H
	if secWinH <= 0 {
		secWinH = 28
	}
	narrowSingle := narrow && secWinH <= 34
	compactAppr := secWinH <= 26

	m.UseKey(c, func(ev *m.KeyEvent) {
		if unlockSourceName != "" || anyUIModalOpen() || apprResp == nil || (narrowSingle && narrowPane == "audit") {
			return
		}
		if !ev.PropagationStopped() && !ev.DefaultPrevented() && ev.Key == m.KeyRune && ev.Rune == '/' && ev.Mod == m.ModNone {
			ev.StopPropagation()
			ev.PreventDefault()
			if appHandle.SetFocus != nil {
				appHandle.SetFocus("sec-allow-input")
			}
		}
	})

	// Resolve deferred focus targets after switching narrow Security back to controls.
	m.UseEffect(c, func() m.Cleanup {
		target := pendingFocusIDRef.Current
		if target == "" || appHandle.SetFocus == nil {
			return nil
		}
		if narrowSingle && narrowPane == "audit" {
			return nil
		}
		pendingFocusIDRef.Current = ""
		appHandle.SetFocus(target)
		return nil
	}, narrowSingle, narrowPane)

	loadPause := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setPauseErr("")
		go func() {
			ctx, cancel := context.WithTimeout(p.app.Context(), 10*time.Second)
			defer cancel()
			r, err := pausev1connect.NewPauseServiceClient(cli.Conn()).Get(ctx, &pausev1.GetRequest{})
			if err != nil {
				setPauseErr(state.ErrorMessage(err))
				return
			}
			setPauseResp(r)
		}()
	}

	loadApprovals := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setApprLoading(true)
		setApprErr("")
		sid := sessionID
		go func() {
			defer setApprLoading(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			svc := approvalsv1connect.NewApprovalsServiceClient(cli.Conn())
			r, err := svc.List(ctx, &approvalsv1.ListRequest{Session: sid})
			if err != nil {
				setApprErr(state.ErrorMessage(err))
				return
			}
			setApprResp(r)
			if r == nil {
				return
			}
			// Query profile-level mode separately when the active session has its own skip or mode override
			// so the profile Mode chips never snap to the session override.
			if sid != "" && (r.GetSkipped() || r.GetSessionMode() != "" || r.GetWinning() != "") {
				if pr, perr := svc.List(ctx, &approvalsv1.ListRequest{}); perr == nil && pr != nil {
					setProfileApprMode(pr.GetEffectiveMode())
					return
				}
			}
			setProfileApprMode(r.GetEffectiveMode())
		}()
	}

	loadAuditReport := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setSecLoading(true)
		setSecErr("")
		go func() {
			defer setSecLoading(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			r, err := securityv1connect.NewSecurityServiceClient(cli.Conn()).Report(ctx, &securityv1.ReportRequest{})
			if err != nil {
				setSecErr(state.ErrorMessage(err))
				return
			}
			if r != nil {
				setSecReport(r.GetReport())
			}
		}()
	}

	loadVaultAndSecrets := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setVaultErr("")
		setSecretsErr("")
		go func() {
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			vr, verr := vaultv1connect.NewVaultServiceClient(cli.Conn()).List(ctx, &vaultv1.ListRequest{})
			if verr != nil {
				setVaultErr(state.ErrorMessage(verr))
			} else {
				setVaultResp(vr)
			}
		}()
		go func() {
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			sr, serr := secretsv1connect.NewSecretServiceClient(cli.Conn()).Sources(ctx, &secretsv1.SourcesRequest{})
			if serr != nil {
				setSecretsErr(state.ErrorMessage(serr))
			} else {
				setSecretsResp(sr)
			}
		}()
	}

	reloadLeft := func() {
		loadPause()
		loadApprovals()
	}
	reloadRight := func() {
		loadAuditReport()
		loadVaultAndSecrets()
	}

	m.UseEffect(c, func() m.Cleanup {
		reloadLeft()
		reloadRight()
		return nil
	}, p.linkRev, p.profile, sessionID)

	m.UseEffect(c, func() m.Cleanup {
		if appHandle.SetFocus != nil {
			if narrowSingle {
				appHandle.SetFocus("sec-pane-controls")
			} else {
				appHandle.SetFocus("sec-scan-btn")
			}
		}
		return nil
	}, m.OnMount)

	doPause := func(everything bool) {
		cli := p.app.Client()
		if cli == nil || pauseBusy {
			return
		}
		reason := strings.TrimSpace(pauseReason)
		setPauseBusy(true)
		go func() {
			defer setPauseBusy(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			r, err := pausev1connect.NewPauseServiceClient(cli.Conn()).Pause(ctx, &pausev1.PauseRequest{
				Everything: everything,
				Reason:     reason,
			})
			if err != nil {
				p.app.Notify("error", "Emergency Stop", state.ErrorMessage(err))
				return
			}
			setPauseReason("")
			note := "Paused."
			if r != nil && r.GetSaid() != "" {
				note = state.CleanText(r.GetSaid())
			}
			p.app.Notify("warning", "Emergency Stop", note)
			loadPause()
		}()
	}

	doUnpauseReq := func(req *pausev1.UnpauseRequest) {
		cli := p.app.Client()
		if cli == nil || pauseBusy {
			return
		}
		setPauseBusy(true)
		go func() {
			defer setPauseBusy(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			r, err := pausev1connect.NewPauseServiceClient(cli.Conn()).Unpause(ctx, req)
			if err != nil {
				p.app.Notify("error", "Emergency Stop", state.ErrorMessage(err))
				return
			}
			note := "Resumed."
			if r != nil && r.GetSaid() != "" {
				note = state.CleanText(r.GetSaid())
			}
			p.app.Notify("success", "Emergency Stop", note)
			loadPause()
		}()
	}

	moveVaultKey := func(dest string) {
		cli := p.app.Client()
		if cli == nil || vaultBusy || dest == "" {
			return
		}
		setVaultBusy(true)
		go func() {
			defer setVaultBusy(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			r, err := vaultv1connect.NewVaultServiceClient(cli.Conn()).MoveKey(ctx, &vaultv1.MoveKeyRequest{To: dest})
			if err != nil {
				p.app.Notify("error", "Vault Key", state.ErrorMessage(err))
				return
			}
			note := "Moved vault key to " + humanLabel(dest) + "."
			if r != nil && r.GetNote() != "" {
				note = state.CleanText(r.GetNote())
			}
			p.app.Notify("success", "Vault Key", note)
			loadVaultAndSecrets()
		}()
	}

	removeVaultItem := func(handle, label string) {
		cli := p.app.Client()
		if cli == nil || vaultBusy || handle == "" {
			return
		}
		setVaultBusy(true)
		go func() {
			defer setVaultBusy(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			r, err := vaultv1connect.NewVaultServiceClient(cli.Conn()).Remove(ctx, &vaultv1.RemoveRequest{Handle: handle})
			if err != nil {
				p.app.Notify("error", "Vault", state.ErrorMessage(err))
				return
			}
			note := "Removed " + cmp.Or(label, handle) + "."
			if r != nil && r.GetNote() != "" {
				note = state.CleanText(r.GetNote())
			}
			p.app.Notify("info", "Vault", note)
			loadVaultAndSecrets()
		}()
	}

	setProfileMode := func(mode string) {
		cli := p.app.Client()
		if cli == nil || apprBusy {
			return
		}
		setApprBusy(true)
		go func() {
			defer setApprBusy(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			r, err := approvalsv1connect.NewApprovalsServiceClient(cli.Conn()).Mode(ctx, &approvalsv1.ModeRequest{Mode: mode})
			if err != nil {
				p.app.Notify("error", "Approvals", state.ErrorMessage(err))
				return
			}
			note := "Updated approval mode."
			if r != nil && r.GetNote() != "" {
				note = state.CleanText(r.GetNote())
			}
			p.app.Notify("success", "Approvals", note)
			loadApprovals()
		}()
	}

	toggleSessionSkip := func(on bool) {
		cli := p.app.Client()
		if cli == nil || apprBusy || sessionID == "" {
			return
		}
		sid := sessionID
		setApprBusy(true)
		go func() {
			defer setApprBusy(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			r, err := approvalsv1connect.NewApprovalsServiceClient(cli.Conn()).Skip(ctx, &approvalsv1.SkipRequest{
				Session: sid,
				On:      on,
			})
			if err != nil {
				p.app.Notify("error", "Session Skip", state.ErrorMessage(err))
				return
			}
			note := "Updated session skip."
			if r != nil && r.GetNote() != "" {
				note = state.CleanText(r.GetNote())
			}
			p.app.Notify("info", "Approvals", note)
			loadApprovals()
		}()
	}

	addAllowRule := func(raw string) {
		pat := strings.TrimSpace(raw)
		cli := p.app.Client()
		if cli == nil || apprBusy || pat == "" {
			return
		}
		setApprBusy(true)
		go func() {
			defer setApprBusy(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			if _, err := approvalsv1connect.NewApprovalsServiceClient(cli.Conn()).Allow(ctx, &approvalsv1.AllowRequest{
				Patterns: []string{pat},
			}); err != nil {
				p.app.Notify("error", "Allowlist", state.ErrorMessage(err))
				return
			}
			setNewRule("")
			p.app.Notify("success", "Allowlist", "Added "+pat+".")
			loadApprovals()
		}()
	}

	removeAllowRule := func(pat string) {
		cli := p.app.Client()
		if cli == nil || apprBusy || pat == "" {
			return
		}
		setApprBusy(true)
		go func() {
			defer setApprBusy(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			if _, err := approvalsv1connect.NewApprovalsServiceClient(cli.Conn()).Disallow(ctx, &approvalsv1.DisallowRequest{
				Patterns: []string{pat},
			}); err != nil {
				p.app.Notify("error", "Allowlist", state.ErrorMessage(err))
				return
			}
			p.app.Notify("info", "Allowlist", "Removed "+pat+".")
			loadApprovals()
		}()
	}

	runSecurityScan := func() {
		cli := p.app.Client()
		if cli == nil || secScanning {
			return
		}
		setSecScanning(true)
		setSecErr("")
		go func() {
			defer setSecScanning(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 45*time.Second)
			defer cancel()
			r, err := securityv1connect.NewSecurityServiceClient(cli.Conn()).Audit(ctx, &securityv1.AuditRequest{})
			if err != nil {
				setSecErr(state.ErrorMessage(err))
				p.app.Notify("error", "Security Audit", state.ErrorMessage(err))
				return
			}
			if r != nil {
				setSecReport(r.GetReport())
			}
			p.app.Notify("success", "Security Audit", "Scan complete.")
		}()
	}

	repairFindings := func(ids []string) {
		cli := p.app.Client()
		if cli == nil || secBusy {
			return
		}
		setSecBusy(true)
		go func() {
			defer setSecBusy(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 30*time.Second)
			defer cancel()
			r, err := securityv1connect.NewSecurityServiceClient(cli.Conn()).Repair(ctx, &securityv1.RepairRequest{Ids: ids})
			if err != nil {
				p.app.Notify("error", "Security Repair", state.ErrorMessage(err))
				return
			}
			if r != nil && r.GetReport() != nil {
				setSecReport(r.GetReport())
			}
			var failedMsgs []string
			okCount := 0
			if r != nil {
				for _, rep := range r.GetRepaired() {
					if fail := state.CleanText(rep.GetFailure()); fail != "" {
						lbl := cmp.Or(state.CleanText(rep.GetTitle()), rep.GetId())
						if lbl != "" {
							failedMsgs = append(failedMsgs, lbl+": "+fail)
						} else {
							failedMsgs = append(failedMsgs, fail)
						}
					} else {
						okCount++
					}
				}
			}
			switch {
			case len(failedMsgs) > 0:
				p.app.Notify("warning", "Security Repair", strings.Join(failedMsgs, "; "))
			case okCount > 0:
				p.app.Notify("success", "Security Repair", fmt.Sprintf("Repaired %s.", pluralCount(okCount, "finding", "findings")))
			default:
				p.app.Notify("info", "Security Repair", "No repairs applied.")
			}
		}()
	}

	dismissFinding := func(id string, restore bool) {
		cli := p.app.Client()
		if cli == nil || secBusy || id == "" {
			return
		}
		setSecBusy(true)
		go func() {
			defer setSecBusy(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			r, err := securityv1connect.NewSecurityServiceClient(cli.Conn()).Dismiss(ctx, &securityv1.DismissRequest{
				Ids:     []string{id},
				Restore: restore,
			})
			if err != nil {
				p.app.Notify("error", "Security Audit", state.ErrorMessage(err))
				return
			}
			if r != nil && r.GetReport() != nil {
				setSecReport(r.GetReport())
			}
		}()
	}

	secAvailH := max(1, secWinH-8)
	if narrow && !narrowSingle {
		secAvailH = max(1, (secWinH-11)/2)
	}
	secWinW := win.W
	if secWinW <= 0 {
		secWinW = 180
	}
	secLeftPaneW := secWinW
	secRightPaneW := secWinW
	if !narrow {
		secLeftPaneW = max(20, secWinW/2-1)
		secRightPaneW = secWinW - secWinW/2
	}
	secLeftContentW := max(20, secLeftPaneW-2*L.PaneX)
	secRightContentW := max(20, secRightPaneW-2*L.PaneX)
	wrapFindingHdr := (win.W > 0 && win.W < 130) || secRightContentW < 56

	// Build Left Column: hairline-separated Emergency Stop, Approvals, and Allowlist sections.
	isPaused := pauseResp != nil && pauseResp.GetHolding() != nil
	pauseTagLbl, pauseTagCol := "Checking", th.FGSecondary
	switch {
	case pauseErr != "":
		pauseTagLbl, pauseTagCol = "Unavailable", th.Error
	case pauseResp == nil:
		pauseTagLbl, pauseTagCol = "Checking", th.FGSecondary
	case isPaused:
		pauseTagLbl, pauseTagCol = "PAUSED", th.Error
	default:
		pauseTagLbl, pauseTagCol = "Running", th.Success
	}
	pauseRows := []m.Node{
		m.HStack(
			m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0).Clip()}, microLabel(th, "Emergency Stop")),
			statusTag(th, pauseTagLbl, pauseTagCol),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
	}
	pauseH := 1
	if pauseErr != "" {
		errLine := "Failed to read pause status: " + pauseErr
		pauseRows = append(pauseRows, m.Text(errLine, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
		pauseH += settingsWrappedLines(errLine, secLeftContentW)
	}
	if isPaused {
		if h := pauseResp.GetHolding(); h != nil {
			msg := cmp.Or(state.CleanText(h.GetNotice()), state.CleanText(h.GetReason()), "Emergency stop active ("+cmp.Or(h.GetScope(), "profile")+").")
			pauseRows = append(pauseRows, m.Text(msg, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
			pauseH += settingsWrappedLines(msg, secLeftContentW)
		}
		for i, hold := range pauseResp.GetHolds() {
			line := fmt.Sprintf("· %s", state.CleanText(hold.GetTitle()))
			if hold.GetWaiting() >= 0 {
				line = fmt.Sprintf("· %s (%d waiting)", state.CleanText(hold.GetTitle()), hold.GetWaiting())
			}
			pauseRows = append(pauseRows, m.Text(line, m.NewStyle().FGColor(th.FGSecondary).Truncate()).Key(fmt.Sprintf("ph-%d", i)))
			pauseH++
		}
		pauseRows = append(pauseRows, m.HStack(
			uiBtnLoading("sec-unpause", "Unpause", m.ButtonSolid, m.RolePrimary, pauseBusy, pauseBusy, func() {
				doUnpauseReq(&pausev1.UnpauseRequest{})
			}),
		).Gap(L.GapInline))
		pauseH++
	} else {
		if pauseResp != nil && len(pauseResp.GetStops()) > 0 {
			stops := pauseResp.GetStops()
			otherScopes := make([]string, 0, len(stops))
			for _, st := range stops {
				otherScopes = append(otherScopes, cmp.Or(state.CleanText(st.GetScope()), state.CleanText(st.GetProfile()), "other"))
			}
			otherText := "Other profiles paused: " + strings.Join(otherScopes, ", ")
			unpauseLbl := "Unpause All"
			unpauseReq := &pausev1.UnpauseRequest{Everything: true}
			if len(stops) == 1 && stops[0].GetProfile() != "" {
				unpauseLbl = "Unpause " + cmp.Or(state.CleanText(stops[0].GetProfile()), otherScopes[0])
				unpauseReq = &pausev1.UnpauseRequest{Profile: stops[0].GetProfile(), OnlyProfile: true}
			}
			pauseRows = append(pauseRows, m.HStack(
				m.Text(otherText, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).WrapMode(m.WrapWord)),
				uiBtnLoading("sec-unpause-others", unpauseLbl, m.ButtonFlat, m.RoleWarning, pauseBusy, pauseBusy, func() {
					doUnpauseReq(unpauseReq)
				}),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
			pauseH += max(1, settingsWrappedLines(otherText, max(12, secLeftContentW-m.StringWidth(unpauseLbl)-4-L.GapInline)))
		}
		pauseRows = append(pauseRows, m.HStack(
			m.Input(m.InputProps{
				ID:          "sec-pause-reason",
				Value:       &pauseReason,
				Placeholder: "Reason (optional)…",
				Rounded:     m.RadiusNone,
				OnChange:    setPauseReason,
				OnSubmit:    func(string) { doPause(false) },
				Style:       formInputStyle(th).Grow(1).MinW(12),
			}),
			uiBtnLoading("sec-pause-prof", "Pause", m.ButtonFlat, m.RoleWarning, pauseBusy, pauseBusy, func() { doPause(false) }),
			uiBtnLoading("sec-pause-all", "Pause All", m.ButtonSolid, m.RoleDanger, pauseBusy, pauseBusy, func() { doPause(true) }),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
		pauseH++
	}

	type modeBtnSpec struct {
		val   string
		title string
	}
	// Profile Mode chips always offer the profile approval modes, independent of session_choices.
	modeChoices := []modeBtnSpec{
		{val: "manual", title: "Always"},
		{val: "smart", title: "Smart"},
		{val: "off", title: "Never"},
	}

	effMode := ""
	if apprResp != nil {
		effMode = apprResp.GetEffectiveMode()
	}
	profMode := cmp.Or(profileApprMode, effMode)
	modeTagLbl := ""
	for _, mc := range modeChoices {
		if strings.EqualFold(effMode, mc.val) {
			modeTagLbl = mc.title
			break
		}
	}
	if modeTagLbl == "" {
		modeTagLbl = cmp.Or(humanLabel(effMode), "Unknown")
	}
	sessionOverride := apprResp != nil && (apprResp.GetSkipped() || apprResp.GetSessionMode() != "")
	if sessionOverride {
		if apprResp.GetSkipped() && strings.EqualFold(effMode, "off") {
			modeTagLbl = "Session: Skipping"
		} else {
			modeTagLbl = "Session: " + modeTagLbl
		}
	}
	modeTagCol := th.Primary
	switch strings.ToLower(effMode) {
	case "manual", "always":
		modeTagCol = th.Success
	case "off", "never":
		modeTagCol = th.Warning
	}

	apprRows := []m.Node{
		m.HStack(
			m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0).Clip()}, microLabel(th, "Approvals")),
			statusTag(th, modeTagLbl, modeTagCol),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
	}
	apprH := 1
	var allowRows []m.Node
	allowH := 0
	if apprErr != "" {
		errLine := "Failed to load approvals: " + apprErr
		apprRows = append(apprRows, m.Text(errLine, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
		apprH += settingsWrappedLines(errLine, secLeftContentW)
	} else if apprLoading && apprResp == nil {
		apprRows = append(apprRows, m.Spinner(m.SpinnerProps{Label: "Loading approvals…"}))
		apprH++
	} else if apprResp != nil {
		if !apprResp.GetLaunched() {
			modeBtns := make([]m.Node, 0, len(modeChoices)+1)
			modeBtnWidths := make([]int, 0, len(modeChoices)+1)
			modeBtns = append(modeBtns, m.Text("Mode:", m.NewStyle().W(8).Fixed().FGColor(th.FGSecondary).NoWrapText()))
			modeBtnWidths = append(modeBtnWidths, 8)
			for _, mc := range modeChoices {
				val := mc.val
				isActive := strings.EqualFold(profMode, val)
				modeBtnWidths = append(modeBtnWidths, m.StringWidth(mc.title)+2)
				modeBtns = append(modeBtns, segmentedChip("sec-mode-"+val, mc.title, m.Color{}, isActive, func() {
					if apprBusy {
						return
					}
					setProfileMode(val)
				}))
			}
			apprRows = append(apprRows, m.HStack(modeBtns...).Gap(0).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(L.GapInline, 0).WrapItems()))
			apprH += settingsWrapRowLines(modeBtnWidths, L.GapInline, secLeftContentW)
		}

		winningNote := state.CleanText(apprResp.GetWinning())
		var noteParts []string
		if winningNote != "" {
			noteParts = append(noteParts, winningNote)
		}
		if apprResp.GetPinnedMode() != "" && !strings.Contains(strings.ToLower(winningNote), "pin") {
			noteParts = append(noteParts, "Managed pin: "+apprResp.GetPinnedMode())
		}
		if apprResp.GetLaunched() && winningNote == "" {
			noteParts = append(noteParts, "YOLO launch override active")
		}
		if sm := state.CleanText(apprResp.GetSessionMode()); sm != "" && !apprResp.GetSkipped() && winningNote == "" {
			noteParts = append(noteParts, "Session override: "+humanLabel(sm))
		}
		if len(noteParts) > 0 {
			noteLine := strings.Join(noteParts, " · ")
			apprRows = append(apprRows, m.Text(noteLine, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
			apprH += settingsWrappedLines(noteLine, secLeftContentW)
		}

		// Session skip toggle row.
		skipped := apprResp.GetSkipped()
		skipLbl, skipCol := "Prompting", th.Success
		if skipped {
			skipLbl, skipCol = "Skipping", th.Warning
		}
		skipAllowedByPolicy := true
		if sChoices := apprResp.GetSessionChoices(); len(sChoices) > 0 {
			skipAllowedByPolicy = false
			for _, ch := range sChoices {
				if strings.EqualFold(ch.GetValue(), "off") {
					skipAllowedByPolicy = true
					break
				}
			}
		}
		skipDisabled := apprBusy || sessionID == "" || apprResp.GetLaunched() || (!skipped && !skipAllowedByPolicy)
		skipBtnLabel := "Skip Session Prompts"
		skipBtnRole := m.RoleDefault
		if skipped {
			skipBtnLabel = "Resume Session Prompts"
			skipBtnRole = m.RoleWarning
		}
		skipRowWidths := []int{8, m.StringWidth(skipLbl), 1, m.StringWidth(skipBtnLabel) + 4}
		skipRowItems := []m.Node{
			m.Text("Session:", m.NewStyle().W(8).Fixed().FGColor(th.FGSecondary).NoWrapText()),
			statusTag(th, skipLbl, skipCol),
			m.Text("·", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
			uiBtn("sec-skip-toggle", skipBtnLabel, m.ButtonFlat, skipBtnRole, skipDisabled, func() {
				toggleSessionSkip(!skipped)
			}),
		}
		if sessionID == "" {
			skipRowWidths = append(skipRowWidths, m.StringWidth("(open a chat session)"))
			skipRowItems = append(skipRowItems, m.Text("(open a chat session)", m.NewStyle().FGColor(th.FGSecondary).Truncate()))
		}
		skipRowSt := m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(L.GapInline, 0).WrapItems()
		if !compactAppr {
			skipRowSt = skipRowSt.PadTRBL(1, 0, 0, 0)
			apprH++
		}
		apprRows = append(apprRows, m.HStack(skipRowItems...).Gap(0).Style(skipRowSt))
		apprH += settingsWrapRowLines(skipRowWidths, L.GapInline, secLeftContentW)

		// Allowlist editorial section.
		trimmedRule := strings.TrimSpace(newRule)
		addV, addR := m.ButtonFlat, m.RoleDefault
		if trimmedRule != "" && !apprBusy {
			addV, addR = m.ButtonSolid, m.RolePrimary
		}
		allowRows = append(allowRows,
			microLabel(th, "Allowlist"),
			m.HStack(
				m.Input(m.InputProps{
					ID:          "sec-allow-input",
					Value:       &newRule,
					Placeholder: "Add allowlist command or pattern…",
					Rounded:     m.RadiusNone,
					OnChange:    setNewRule,
					OnSubmit:    addAllowRule,
					Style:       formInputStyle(th).Grow(1).MinW(12),
				}),
				uiBtn("sec-allow-add", "Add", addV, addR, apprBusy || trimmedRule == "", func() {
					addAllowRule(newRule)
				}),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
		)
		allowH += 2

		entries := apprResp.GetEntries()
		if len(entries) == 0 && len(apprResp.GetAllowed()) > 0 {
			for _, pat := range apprResp.GetAllowed() {
				entries = append(entries, &approvalsv1.Entry{Value: pat})
			}
		}
		if len(entries) == 0 {
			allowRows = append(allowRows, m.Text("No rules", m.NewStyle().FGColor(th.FGSecondary)))
			allowH++
		} else {
			for i, e := range entries {
				val := e.GetValue()
				meta := cmp.Or(state.CleanText(e.GetTitle()), state.CleanText(e.GetAbout()), e.GetKind())
				hasMeta := meta != "" && !strings.EqualFold(meta, val)
				var labelParts []m.Node
				if hasMeta {
					labelParts = []m.Node{
						m.Text(val, m.NewStyle().FGColor(th.FG).MaxWPct(65).Truncate()),
						m.Text("· "+meta, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
					}
				} else {
					labelParts = []m.Node{
						m.Text(val, m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).Truncate()),
					}
				}
				allowRows = append(allowRows, m.HStack(
					m.HStack(labelParts...).Gap(L.GapInline).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip()),
					uiBtn(fmt.Sprintf("sec-rm-%d", i), "Remove", m.ButtonText, m.RoleDanger, apprBusy, func() {
						removeAllowRule(val)
					}),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key(fmt.Sprintf("al-%d-%s", i, val)))
				allowH++
				if unsetMsg := state.CleanText(e.GetUnset()); unsetMsg != "" {
					allowRows = append(allowRows, m.Text(unsetMsg, m.NewStyle().FGColor(th.Warning).PadTRBL(0, 0, 0, 2).WrapMode(m.WrapWord)).Key(fmt.Sprintf("al-unset-%d-%s", i, val)))
					allowH += settingsWrappedLines(unsetMsg, max(1, secLeftContentW-2))
				}
			}
		}
	}

	secPadY := max(1, L.PaneY)
	leftNodes := []m.Node{
		m.VStack(pauseRows...).Gap(0).Style(m.NewStyle().WPct(100)),
		m.Divider(),
		m.VStack(apprRows...).Gap(0).Style(m.NewStyle().WPct(100)),
	}
	estLeftH := 2*secPadY + pauseH + 1 + apprH
	if len(allowRows) > 0 {
		leftNodes = append(leftNodes, m.Divider(), m.VStack(allowRows...).Gap(0).Style(m.NewStyle().WPct(100)))
		estLeftH += 1 + allowH
	}
	estLeftH += max(0, len(leftNodes)-1) * L.GapBlock
	secLeftScrolls := estLeftH > secAvailH

	// Build Right Column: hairline-separated Audit, Vault, and Secret Stores sections.
	openCount, dismissedCount, repairableCount := 0, 0, 0
	var visibleFindings []*securityv1.Finding
	if secReport != nil {
		for _, f := range secReport.GetFindings() {
			if f.GetDismissed() {
				dismissedCount++
				if showDismissed {
					visibleFindings = append(visibleFindings, f)
				}
			} else {
				openCount++
				if f.GetRepairs() != "" {
					repairableCount++
				}
				visibleFindings = append(visibleFindings, f)
			}
		}
	}

	auditTitle := "Audit & Vault"
	if secReport != nil {
		auditTitle = fmt.Sprintf("Audit & Vault (%d open)", openCount)
	}

	var auditActionBtns []m.Node
	var auditBtnWidths []int
	if secReport != nil && dismissedCount > 0 {
		lbl := "Show dismissed"
		if showDismissed {
			lbl = "Hide dismissed"
		}
		auditBtnWidths = append(auditBtnWidths, m.StringWidth(lbl))
		auditActionBtns = append(auditActionBtns, flushTextBtn("sec-toggle-dismissed", lbl, th.Primary, func() {
			setShowDismissed(!showDismissed)
		}))
	}
	if repairableCount > 0 {
		auditBtnWidths = append(auditBtnWidths, m.StringWidth("Repair All")+4)
		auditActionBtns = append(auditActionBtns, uiBtn("sec-repair-all", "Repair All", m.ButtonFlat, m.RoleWarning, secBusy || secScanning, func() {
			repairFindings(nil)
		}))
	}
	scanBtnW := m.StringWidth("Scan") + 4
	if secScanning {
		scanBtnW += 2
	}
	auditBtnWidths = append(auditBtnWidths, scanBtnW)
	auditActionBtns = append(auditActionBtns, uiBtnLoading("sec-scan-btn", "Scan", m.ButtonSolid, m.RolePrimary, secScanning, secScanning, runSecurityScan))

	var auditRows []m.Node
	auditRows = append(auditRows, microLabel(th, "Audit"))
	if secErr != "" {
		auditRows = append(auditRows, m.Text("Audit error: "+secErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
	}
	auditLeadText := ""
	auditLeadWraps := false
	var auditLead m.Node
	switch {
	case secScanning:
		auditLeadText = "Scanning…"
		auditLead = m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0)}, m.Spinner(m.SpinnerProps{Label: auditLeadText}))
	case secLoading && secReport == nil:
		auditLeadText = "Loading report…"
		auditLead = m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0)}, m.Spinner(m.SpinnerProps{Label: auditLeadText}))
	case secReport == nil:
		auditLeadText = "Not scanned"
		auditLead = m.Text(auditLeadText, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate())
	default:
		sumParts := []string{
			pluralCount(len(secReport.GetChecks()), "check", "checks"),
			fmt.Sprintf("%d open", openCount),
		}
		if dismissedCount > 0 {
			sumParts = append(sumParts, fmt.Sprintf("%d dismissed", dismissedCount))
		}
		auditLeadText = strings.Join(sumParts, " · ")
		auditLead = m.Text(auditLeadText, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate())
	}
	auditWrapBtns := win.W > 0 && win.W < 140
	auditBtnsSt := m.NewStyle().Fixed().Align(m.AlignCenter).GapXY(L.GapInline, 0)
	auditRowSt := m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(L.GapCol, 0)
	if auditWrapBtns {
		auditBtnsSt = m.NewStyle().Align(m.AlignCenter).GapXY(L.GapInline, 0).WrapItems()
		auditRowSt = m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(L.GapCol, 0).WrapItems()
	}
	auditRows = append(auditRows, m.HStack(
		auditLead,
		m.HStack(auditActionBtns...).Gap(0).Style(auditBtnsSt),
	).Gap(0).Style(auditRowSt))

	if !secScanning && secReport != nil && len(visibleFindings) == 0 {
		auditRows = append(auditRows, m.Text("No open findings", m.NewStyle().FGColor(th.Success)))
	}

	rightNodes := []m.Node{
		m.VStack(auditRows...).Gap(0).Style(m.NewStyle().WPct(100)),
	}
	findingsH := 0
	if !secScanning && secReport != nil && len(visibleFindings) > 0 {
		for i, finding := range visibleFindings {
			f := finding
			fid := f.GetId()
			sev := strings.ToUpper(cmp.Or(f.GetSeverity(), "INFO"))
			sevCol := severityColor(th, sev)
			if f.GetDismissed() {
				sev = "DISMISSED"
				sevCol = th.FGSecondary
			}
			var fBtns []m.Node
			if !f.GetDismissed() && f.GetRepairs() != "" {
				fBtns = append(fBtns, uiBtn(fmt.Sprintf("sec-rep-%d", i), "Repair", m.ButtonFlat, m.RoleWarning, secBusy, func() {
					repairFindings([]string{fid})
				}))
			}
			if f.GetDismissed() {
				fBtns = append(fBtns, uiBtn(fmt.Sprintf("sec-rest-%d", i), "Restore", m.ButtonText, m.RolePrimary, secBusy, func() {
					dismissFinding(fid, true)
				}))
			} else {
				fBtns = append(fBtns, uiBtn(fmt.Sprintf("sec-dis-%d", i), "Dismiss", m.ButtonText, m.RoleDefault, secBusy, func() {
					dismissFinding(fid, false)
				}))
			}
			findingTitle := cmp.Or(state.CleanText(f.GetTitle()), fid)
			var fRows []m.Node
			fh := 1
			if wrapFindingHdr {
				titleLines := settingsWrappedLines(findingTitle, max(12, secRightContentW-12))
				fh = titleLines + 1
				fRows = append(fRows,
					m.HStack(
						statusTag(th, sev, sevCol),
						m.Text(findingTitle, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).WrapMode(m.WrapWord)),
					).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignStart)),
				)
				if len(fBtns) > 0 {
					fRows = append(fRows, m.HStack(fBtns...).Gap(0).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(L.GapInline, 0).WrapItems()))
				}
			} else {
				fRows = append(fRows, m.HStack(
					statusTag(th, sev, sevCol),
					m.Text(findingTitle, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
					m.HStack(fBtns...).Gap(L.GapInline).Style(m.NewStyle().Fixed().Align(m.AlignCenter)),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
			}
			if about := state.CleanText(f.GetAbout()); about != "" {
				fRows = append(fRows, m.Text(about, m.NewStyle().FGColor(th.FG).WrapMode(m.WrapWord)))
				fh += settingsWrappedLines(about, secRightContentW)
			}
			if fix := state.CleanText(f.GetFix()); fix != "" {
				fRows = append(fRows, m.Text("Fix: "+fix, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
				fh += settingsWrappedLines("Fix: "+fix, secRightContentW)
			}
			findingsH += fh
			rightNodes = append(rightNodes, keyedNode("secf-"+fid, m.VStack(fRows...).Gap(0).Style(m.NewStyle().WPct(100))))
		}
	}

	// Vault section.
	var vaultSummary string
	if vaultResp != nil {
		vParts := []string{pluralCount(len(vaultResp.GetItems()), "item", "items")}
		if st := state.CleanText(vaultResp.GetKey().GetStorage()); st != "" {
			vParts = append(vParts, "Key: "+st)
		}
		if len(vaultResp.GetLocked()) > 0 {
			vParts = append(vParts, fmt.Sprintf("%d locked", len(vaultResp.GetLocked())))
		}
		vaultSummary = strings.Join(vParts, " · ")
	}
	vaultHdrParts := []m.Node{
		m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0).Clip()}, microLabel(th, "Vault")),
	}
	if vaultSummary != "" {
		vaultHdrParts = append(vaultHdrParts, m.Text(vaultSummary, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()))
	}
	if p.openSettings != nil {
		vaultHdrParts = append(vaultHdrParts, uiBtn("vault-cfg-browser", "Configure", m.ButtonText, m.RolePrimary, false, func() {
			p.openSettings("browser", "browser.use_real_profile")
		}))
	}
	vaultRows := []m.Node{
		m.HStack(vaultHdrParts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
	}
	vaultExtraLines := 0
	if vaultErr != "" {
		vaultRows = append(vaultRows, m.Text(vaultErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
		vaultExtraLines += max(0, settingsWrappedLines(vaultErr, secRightContentW)-1)
	} else if vaultResp != nil {
		if keyInfo := vaultResp.GetKey(); keyInfo != nil && len(keyInfo.GetMoves()) > 0 {
			moveBtns := make([]m.Node, 0, len(keyInfo.GetMoves())+1)
			moveWidths := make([]int, 0, len(keyInfo.GetMoves())+1)
			keyLbl := "Key storage: " + cmp.Or(humanLabel(keyInfo.GetStorage()), "Local")
			moveBtns = append(moveBtns, m.Text(keyLbl, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()))
			moveWidths = append(moveWidths, m.StringWidth(keyLbl))
			for _, dest := range keyInfo.GetMoves() {
				target := dest
				btnLbl := "Move to " + humanLabel(target)
				moveWidths = append(moveWidths, m.StringWidth(btnLbl)+4)
				moveBtns = append(moveBtns, uiBtnLoading("vault-move-"+target, btnLbl, m.ButtonFlat, m.RoleDefault, vaultBusy, vaultBusy, func() {
					moveVaultKey(target)
				}))
			}
			vaultRows = append(vaultRows, m.HStack(moveBtns...).Gap(0).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(L.GapInline, 0).WrapItems()).Key("vkey-moves"))
			vaultExtraLines += max(0, settingsWrapRowLines(moveWidths, L.GapInline, secRightContentW)-1)
		}
		for i, src := range vaultResp.GetSources() {
			sName := src.GetName()
			sDisp := cmp.Or(state.CleanText(src.GetDisplayName()), sName)
			isOn := strings.EqualFold(src.GetState(), "on")
			isMissing := strings.EqualFold(src.GetState(), "missing")
			isReady := isOn && src.GetReady()
			isUnlocked := isOn && !src.GetLocked() && !src.GetReady()
			sTag, sCol := cmp.Or(humanLabel(src.GetState()), "Off"), th.FGSecondary
			switch {
			case isMissing:
				sTag, sCol = "Missing", th.FGSecondary
			case src.GetLocked():
				sTag, sCol = "Locked", th.Warning
			case isReady:
				sTag, sCol = "Ready", th.Success
			case isUnlocked:
				sTag, sCol = "Unlocked", th.Success
			}
			rowItems := []m.Node{
				m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0).Clip()},
					uiSwitch("vault-src-"+sName, isOn, vaultBusy || isMissing, sDisp, func(next bool) {
						cli := p.app.Client()
						if cli == nil || vaultBusy {
							return
						}
						setVaultBusy(true)
						go func() {
							defer setVaultBusy(false)
							ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
							defer cancel()
							r, err := vaultv1connect.NewVaultServiceClient(cli.Conn()).SetSource(ctx, &vaultv1.SetSourceRequest{
								Name: sName,
								On:   next,
							})
							if err != nil {
								p.app.Notify("error", sDisp, state.ErrorMessage(err))
								return
							}
							if r != nil && r.GetNote() != "" {
								p.app.Notify("success", sDisp, state.CleanText(r.GetNote()))
							}
							loadVaultAndSecrets()
						}()
					}),
				),
				statusTag(th, sTag, sCol),
			}
			if src.GetLocked() {
				rowItems = append(rowItems, uiBtn(fmt.Sprintf("vault-unlock-%d", i), "Unlock", m.ButtonFlat, m.RolePrimary, vaultBusy, func() {
					setUnlockSourceName(sName)
					setUnlockSourceLabel(sDisp)
					setUnlockPassBuf("")
				}))
			} else if isUnlocked {
				rowItems = append(rowItems, uiBtn(fmt.Sprintf("vault-lock-%d", i), "Lock", m.ButtonText, m.RoleDefault, vaultBusy, func() {
					cli := p.app.Client()
					if cli == nil || vaultBusy {
						return
					}
					setVaultBusy(true)
					go func() {
						defer setVaultBusy(false)
						ctx, cancel := context.WithTimeout(p.app.Context(), 10*time.Second)
						defer cancel()
						if _, err := vaultv1connect.NewVaultServiceClient(cli.Conn()).Lock(ctx, &vaultv1.LockRequest{Name: sName}); err != nil {
							p.app.Notify("error", "Vault", state.ErrorMessage(err))
							return
						}
						loadVaultAndSecrets()
					}()
				}))
			}
			vaultRows = append(vaultRows, m.HStack(rowItems...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("vsrc-"+sName))
			if miss := state.CleanText(src.GetMissing()); miss != "" {
				vaultRows = append(vaultRows, m.Text(miss, m.NewStyle().FGColor(th.FGSecondary).PadTRBL(0, 0, 0, switchLabelIndent).WrapMode(m.WrapWord)).Key("vsrc-miss-"+sName))
				vaultExtraLines += max(0, settingsWrappedLines(miss, max(1, secRightContentW-switchLabelIndent))-1)
			}
		}
		if vItems := vaultResp.GetItems(); len(vItems) > 0 {
			for i, item := range vItems {
				it := item
				handle := it.GetHandle()
				label := cmp.Or(state.CleanText(it.GetLabel()), state.CleanText(it.GetIdentifier()), handle)
				var metaParts []string
				if k := state.CleanText(it.GetKind()); k != "" {
					metaParts = append(metaParts, humanLabel(k))
				}
				if orig := state.CleanText(it.GetOrigin()); orig != "" {
					metaParts = append(metaParts, orig)
				}
				if !it.GetLocal() && it.GetSource() != "" {
					metaParts = append(metaParts, state.CleanText(it.GetSource()))
				}
				itemCols := []m.Node{
					m.Text("·", m.NewStyle().FGColor(th.FGSecondary).Fixed()),
					m.Text(label, m.NewStyle().FGColor(th.FG).MaxWPct(50).Truncate()),
				}
				if len(metaParts) > 0 {
					itemCols = append(itemCols, m.Text(strings.Join(metaParts, " · "), m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()))
				} else {
					itemCols = append(itemCols, m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0)}))
				}
				if it.GetLocal() && handle != "" {
					itemCols = append(itemCols, uiBtn(fmt.Sprintf("vault-rm-%d", i), "Remove", m.ButtonText, m.RoleDanger, vaultBusy, func() {
						removeVaultItem(handle, label)
					}))
				}
				vaultRows = append(vaultRows, m.HStack(itemCols...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key(fmt.Sprintf("vitem-%d-%s", i, handle)))
			}
		}
	}

	// Secret Stores section.
	secretRows := []m.Node{
		m.HStack(
			m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0).Clip()}, microLabel(th, "Secret Stores")),
			uiBtnLoading("sec-reload-secrets", "Reload", m.ButtonText, m.RoleDefault, secretsBusy, secretsBusy, func() {
				cli := p.app.Client()
				if cli == nil || secretsBusy {
					return
				}
				setSecretsBusy(true)
				go func() {
					defer setSecretsBusy(false)
					ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
					defer cancel()
					sr, err := secretsv1connect.NewSecretServiceClient(cli.Conn()).Reload(ctx, &secretsv1.ReloadRequest{})
					if err != nil {
						p.app.Notify("error", "Secrets", state.ErrorMessage(err))
						return
					}
					setSecretsResp(sr)
					p.app.Notify("success", "Secrets", "Reloaded secret stores.")
				}()
			}),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
	}
	secretExtraLines := 0
	if secretsErr != "" {
		secretRows = append(secretRows, m.Text(secretsErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
		secretExtraLines += max(0, settingsWrappedLines(secretsErr, secRightContentW)-1)
	} else if secretsResp != nil {
		srcs := secretsResp.GetSources()
		if len(srcs) == 0 {
			secretRows = append(secretRows, m.Text("None configured", m.NewStyle().FGColor(th.FGSecondary)))
		} else {
			for _, src := range srcs {
				s := src
				name := s.GetName()
				disp := cmp.Or(state.CleanText(s.GetLabel()), name)
				on := s.GetEnabled()
				errText := state.CleanText(s.GetError())
				remedyText := state.CleanText(s.GetRemedy())
				needsText := cmp.Or(state.CleanText(s.GetNeeds()), state.CleanText(s.GetLacks()))
				incomplete := needsText != ""
				secSection := strings.TrimSpace(s.GetSection())
				inlineNeeds := errText == "" && remedyText == "" && incomplete &&
					m.StringWidth(needsText) <= min(32, secRightContentW/2)
				var storeTag m.Node
				if errText != "" {
					storeTag = statusTag(th, "Error", th.Error)
				} else if inlineNeeds {
					storeTag = statusTag(th, needsText, th.Warning)
				} else if incomplete {
					storeTag = statusTag(th, "Incomplete", th.Warning)
				} else if on {
					if fills := s.GetFills(); fills > 0 {
						storeTag = statusTag(th, pluralCount(int(fills), "fill", "fills"), th.Success)
					} else {
						storeTag = statusTag(th, "Active", th.Success)
					}
				}
				storeItems := []m.Node{
					m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0).Clip()},
						uiSwitch("sec-store-"+name, on, secretsBusy || incomplete, disp, func(next bool) {
							cli := p.app.Client()
							if cli == nil {
								return
							}
							setSecretsBusy(true)
							go func() {
								defer setSecretsBusy(false)
								ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
								defer cancel()
								if _, err := secretsv1connect.NewSecretServiceClient(cli.Conn()).Switch(ctx, &secretsv1.SwitchRequest{
									Name: name,
									On:   next,
								}); err != nil {
									p.app.Notify("error", disp, state.ErrorMessage(err))
									return
								}
								loadVaultAndSecrets()
							}()
						}),
					),
				}
				if storeTag != nil {
					storeItems = append(storeItems, storeTag)
				}
				if incomplete && secSection != "" && p.openSettings != nil {
					targetSec := secSection
					storeItems = append(storeItems, uiBtn("sec-store-cfg-"+name, "Configure", m.ButtonFlat, m.RoleDefault, false, func() {
						p.openSettings(targetSec, "")
					}))
				}
				secretRows = append(secretRows, m.HStack(storeItems...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("ssrc-"+name))
				subW := max(1, secRightContentW-switchLabelIndent)
				if errText != "" {
					secretRows = append(secretRows, m.Text(errText, m.NewStyle().FGColor(th.Error).PadTRBL(0, 0, 0, switchLabelIndent).WrapMode(m.WrapWord)).Key("ssrc-err-"+name))
					secretExtraLines += max(0, settingsWrappedLines(errText, subW)-1)
				}
				if remedyText != "" {
					secretRows = append(secretRows, m.Text(remedyText, m.NewStyle().FGColor(th.FGSecondary).PadTRBL(0, 0, 0, switchLabelIndent).WrapMode(m.WrapWord)).Key("ssrc-rem-"+name))
					secretExtraLines += max(0, settingsWrappedLines(remedyText, subW)-1)
				} else if needsText != "" && !inlineNeeds {
					secretRows = append(secretRows, m.Text(needsText, m.NewStyle().FGColor(th.Warning).PadTRBL(0, 0, 0, switchLabelIndent).WrapMode(m.WrapWord)).Key("ssrc-need-"+name))
					secretExtraLines += max(0, settingsWrappedLines(needsText, subW)-1)
				}
			}
		}
		if len(secretsResp.GetConflicts()) > 0 {
			confText := "Conflicts: " + strings.Join(secretsResp.GetConflicts(), ", ")
			secretRows = append(secretRows, m.Text(confText, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
			secretExtraLines += max(0, settingsWrappedLines(confText, secRightContentW)-1)
		}
	}

	rightNodes = append(rightNodes,
		m.Divider(),
		m.VStack(vaultRows...).Gap(0).Style(m.NewStyle().WPct(100)),
		m.Divider(),
		m.VStack(secretRows...).Gap(0).Style(m.NewStyle().WPct(100)),
	)

	auditBtnsTotalW := max(0, len(auditBtnWidths)-1) * L.GapInline
	for _, bw := range auditBtnWidths {
		auditBtnsTotalW += bw
	}
	auditHeadH := 2
	if auditWrapBtns && m.StringWidth(auditLeadText)+L.GapCol+auditBtnsTotalW > secRightContentW {
		leadLines := 1
		if auditLeadWraps {
			leadLines = max(1, settingsWrappedLines(auditLeadText, secRightContentW))
		}
		auditHeadH = 1 + leadLines + settingsWrapRowLines(auditBtnWidths, L.GapInline, secRightContentW)
	} else if auditLeadWraps {
		auditHeadH = 1 + max(1, settingsWrappedLines(auditLeadText, max(12, secRightContentW-auditBtnsTotalW-L.GapCol)))
	}
	if secErr != "" {
		auditHeadH += settingsWrappedLines("Audit error: "+secErr, secRightContentW)
	}
	if !secScanning && secReport != nil && len(visibleFindings) == 0 {
		auditHeadH++
	}
	estRightH := 2*secPadY + max(0, len(rightNodes)-1)*L.GapBlock + auditHeadH + findingsH + 1 + (len(vaultRows) + vaultExtraLines) + 1 + (len(secretRows) + secretExtraLines)
	secRightScrolls := estRightH > secAvailH

	var unlockModal m.Node
	if unlockSourceName != "" {
		uName := unlockSourceName
		uLabel := cmp.Or(unlockSourceLabel, uName)
		submitUnlock := func() {
			pass := unlockPassBuf
			cli := p.app.Client()
			if cli == nil || vaultBusy || pass == "" {
				return
			}
			setVaultBusy(true)
			go func() {
				defer setVaultBusy(false)
				ctx, cancel := context.WithTimeout(p.app.Context(), 20*time.Second)
				defer cancel()
				r, err := vaultv1connect.NewVaultServiceClient(cli.Conn()).Unlock(ctx, &vaultv1.UnlockRequest{
					Name:           uName,
					MasterPassword: pass,
				})
				if err != nil {
					p.app.Notify("error", uLabel, state.ErrorMessage(err))
					return
				}
				setUnlockSourceName("")
				setUnlockSourceLabel("")
				setUnlockPassBuf("")
				note := "Unlocked " + uLabel + "."
				if r != nil && r.GetNote() != "" {
					note = state.CleanText(r.GetNote())
				}
				p.app.Notify("success", uLabel, note)
				loadVaultAndSecrets()
			}()
		}
		closeUnlock := func() {
			setUnlockSourceName("")
			setUnlockSourceLabel("")
			setUnlockPassBuf("")
		}
		unlockFooter := m.HStack(
			uiBtn("vault-unlock-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, vaultBusy, closeUnlock),
			uiBtnLoading("vault-unlock-submit", "Unlock", m.ButtonSolid, m.RolePrimary, vaultBusy || unlockPassBuf == "", vaultBusy, submitUnlock),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifyEnd).BGColor(th.BG))
		unlockModal = uiModal(
			true,
			"Unlock "+uLabel,
			"Master password is kept in memory only until locked or timed out.",
			L.DialogFormW,
			win.W,
			win.H,
			unlockFooter,
			closeUnlock,
			m.Input(m.InputProps{
				ID:          "vault-unlock-pass",
				Value:       &unlockPassBuf,
				Password:    true,
				AutoFocus:   true,
				Placeholder: "Master password…",
				Rounded:     m.RadiusNone,
				OnChange:    setUnlockPassBuf,
				OnSubmit:    func(string) { submitUnlock() },
				Style:       formInputStyle(th).WPct(100),
			}),
		)
	}

	leftScroll := m.ScrollView(m.ScrollViewProps{
		ID:        "sec-left-scroll",
		Focusable: secLeftScrolls,
		Style:     m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
	}, m.VStack(leftNodes...).Gap(L.GapBlock).Style(cardScrollPad(L, secLeftScrolls)))

	rightScroll := m.ScrollView(m.ScrollViewProps{
		ID:        "sec-right-scroll",
		Focusable: secRightScrolls,
		Style:     m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
	}, m.VStack(rightNodes...).Gap(L.GapBlock).Style(cardScrollPad(L, secRightScrolls)))

	buildLeftPane := func(st m.Style) m.Node {
		return m.Box(m.Props{Style: st},
			paneHeader(L, th, paneTitleText(th, "Emergency Stop & Approvals"), refreshBtn("sec-left-refresh", "Refresh", reloadLeft)),
			leftScroll,
		)
	}
	buildRightPane := func(st m.Style) m.Node {
		return m.Box(m.Props{Style: st},
			paneHeader(L, th, paneTitleText(th, auditTitle), refreshBtn("sec-right-refresh", "Refresh", reloadRight)),
			rightScroll,
		)
	}

	var body m.Node
	if narrowSingle {
		switcher := m.HStack(
			segmentedChip("sec-pane-controls", "Stop & Approvals", m.Color{}, narrowPane != "audit", func() {
				setNarrowPane("controls")
			}),
			segmentedChip("sec-pane-audit", auditTitle, m.Color{}, narrowPane == "audit", func() {
				setNarrowPane("audit")
			}),
		).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).MinW(0).Clip())
		activeRefresh := refreshBtn("sec-left-refresh", "Refresh", reloadLeft)
		activeScroll := leftScroll
		if narrowPane == "audit" {
			activeRefresh = refreshBtn("sec-right-refresh", "Refresh", reloadRight)
			activeScroll = rightScroll
		}
		body = m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Col().Clip()},
			paneHeader(L, th, switcher, activeRefresh),
			activeScroll,
		)
	} else if narrow {
		body = m.VStack(
			buildLeftPane(m.NewStyle().WPct(100).Flex(1).MinH(0).Col()),
			m.Divider(),
			buildRightPane(m.NewStyle().WPct(100).Flex(1).MinH(0).Col()),
		).Gap(0).Style(m.NewStyle().WPct(100).HPct(100).Clip())
	} else {
		body = m.HStack(
			buildLeftPane(m.NewStyle().Flex(1).MinW(0).HPct(100).Col().WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border)),
			buildRightPane(m.NewStyle().Flex(1).MinW(0).HPct(100).Col()),
		).Style(m.NewStyle().WPct(100).HPct(100).Clip())
	}

	return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100)}, body, unlockModal)
})

// 3. Tools & Managed Programs (ToolService + PackageService)
var sysToolsComp = m.Component(func(c *m.Ctx, p sysSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	L := p.layout

	tools, setTools := m.UseState(c, []*toolsv1.Tool(nil))
	toolGroups, setToolGroups := m.UseState(c, []*toolsv1.Group(nil))
	filter, setFilter := m.UseState(c, "")
	selectedIdx, setSelectedIdx := m.UseState(c, 0)
	loading, setLoading := m.UseState(c, false)
	loadErr, setLoadErr := m.UseState(c, "")
	narrowPane, setNarrowPane := m.UseState(c, "tools")

	programs, setPrograms := m.UseState(c, []*packagesv1.Program(nil))
	pkgFilter, setPkgFilter := m.UseState(c, "")
	pkgSelectedIdx, setPkgSelectedIdx := m.UseState(c, 0)
	pkgLoading, setPkgLoading := m.UseState(c, false)
	pkgErr, setPkgErr := m.UseState(c, "")
	pkgBusy, setPkgBusy := m.UseState(c, false)
	pkgAction, setPkgAction := m.UseState(c, "")
	pkgStatus, setPkgStatus := m.UseState(c, "")
	pkgStatusCol, setPkgStatusCol := m.UseState(c, "")
	pendingPkgConfirm, setPendingPkgConfirm := m.UseState(c, (*pendingPkgAction)(nil))
	pkgCancelRef := m.UseRef(c, &streamCancelBox{})
	toolsFilterFocusedRef := m.UseRef(c, false)
	pkgFilterFocusedRef := m.UseRef(c, false)
	toolsListFocusedRef := m.UseRef(c, false)
	pkgListFocusedRef := m.UseRef(c, false)
	pkgPaneFocusedRef := m.UseRef(c, false)

	winW := win.W
	if winW <= 0 {
		winW = 180
	}
	winH := win.H
	if winH <= 0 {
		winH = 28
	}
	narrow := win.W > 0 && win.W < toolsSplitBreakpoint
	narrowSingle := narrow && winH <= 34

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			pkgCancelRef.Current.stop()
		}
	}, m.OnMount)

	m.UseKey(c, func(ev *m.KeyEvent) {
		if pendingPkgConfirm != nil || anyUIModalOpen() {
			return
		}
		if !toolsFilterFocusedRef.Current && !pkgFilterFocusedRef.Current && !ev.PropagationStopped() && !ev.DefaultPrevented() && ev.Key == m.KeyRune && ev.Rune == '/' && ev.Mod == m.ModNone {
			ev.StopPropagation()
			ev.PreventDefault()
			if appHandle.SetFocus != nil {
				if (narrowSingle && narrowPane == "programs") || (!narrowSingle && (pkgListFocusedRef.Current || pkgPaneFocusedRef.Current)) {
					appHandle.SetFocus("pkg-filter")
				} else {
					appHandle.SetFocus("tools-filter")
				}
			}
		}
	})

	reloadTools := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setLoading(true)
		setLoadErr("")
		go func() {
			defer setLoading(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			r, err := toolsv1connect.NewToolServiceClient(cli.Conn()).List(ctx, &toolsv1.ListRequest{})
			if err != nil {
				setLoadErr(state.ErrorMessage(err))
				return
			}
			if r != nil {
				setTools(r.GetTools())
				setToolGroups(r.GetGroups())
			}
		}()
	}

	reloadPkgs := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setPkgLoading(true)
		setPkgErr("")
		go func() {
			defer setPkgLoading(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			r, err := packagesv1connect.NewPackageServiceClient(cli.Conn()).List(ctx, &packagesv1.ListRequest{})
			if err != nil {
				setPkgErr(state.ErrorMessage(err))
				return
			}
			if r != nil {
				setPrograms(r.GetPrograms())
			}
		}()
	}

	m.UseEffect(c, func() m.Cleanup {
		reloadTools()
		reloadPkgs()
		return nil
	}, p.linkRev, p.profile)

	toggleTool := func(name string, on bool) {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		go func() {
			ctx, cancel := context.WithTimeout(p.app.Context(), 10*time.Second)
			defer cancel()
			resp, err := toolsv1connect.NewToolServiceClient(cli.Conn()).Turn(ctx, &toolsv1.TurnRequest{
				Words: []string{name},
				On:    on,
			})
			if err != nil {
				p.app.Notify("error", name, state.ErrorMessage(err))
				return
			}
			if resp != nil {
				if said := state.CleanText(resp.GetSaid()); said != "" {
					p.app.Notify("info", name, said)
				}
			}
			reloadTools()
		}()
	}

	runPkgStream := func(actionKey, title string, open func(context.Context, packagesv1connect.PackageServiceClient) (func() (*packagesv1.Event, error), func() error, error)) {
		cli := p.app.Client()
		if cli == nil || pkgBusy {
			return
		}
		ctx, cancel := context.WithTimeout(p.app.Context(), 5*time.Minute)
		pkgCancelRef.Current.replace(cancel)
		setPkgBusy(true)
		setPkgAction(actionKey)
		setPkgStatus(title + "…")
		setPkgStatusCol("info")
		go func() {
			defer func() {
				cancel()
				setPkgBusy(false)
				setPkgAction("")
			}()
			recv, closeStream, err := open(ctx, packagesv1connect.NewPackageServiceClient(cli.Conn()))
			if err != nil {
				msg := state.ErrorMessage(err)
				setPkgStatus(msg)
				setPkgStatusCol("error")
				p.app.Notify("error", title, msg)
				return
			}
			defer func() { _ = closeStream() }()
			var lastSummary string
			var failed bool
			for {
				ev, rerr := recv()
				if rerr != nil {
					if rerr != io.EOF && !errors.Is(rerr, context.Canceled) {
						msg := state.ErrorMessage(rerr)
						setPkgStatus(msg)
						setPkgStatusCol("error")
						p.app.Notify("error", title, msg)
						failed = true
					}
					break
				}
				switch {
				case ev.GetProgress() != nil && ev.GetProgress().GetText() != "":
					setPkgStatus(state.CleanText(ev.GetProgress().GetText()))
				case ev.GetLine() != nil && ev.GetLine().GetText() != "":
					setPkgStatus(state.CleanText(ev.GetLine().GetText()))
				case ev.GetStep() != nil:
					st := ev.GetStep()
					setPkgStatus(fmt.Sprintf("%s: %s", st.GetName(), cmp.Or(state.CleanText(st.GetDetail()), "done")))
				case ev.GetRefusal() != "":
					lastSummary = state.CleanText(ev.GetRefusal())
					setPkgStatus(lastSummary)
					setPkgStatusCol("error")
					failed = true
				case ev.GetWarning() != "":
					setPkgStatus(state.CleanText(ev.GetWarning()))
				case ev.GetDone() != nil:
					d := ev.GetDone()
					if d.GetOk() {
						lastSummary = cmp.Or(state.CleanText(d.GetResult()), title+" complete.")
						setPkgStatus(lastSummary)
						setPkgStatusCol("success")
					} else {
						lastSummary = cmp.Or(state.CleanText(d.GetError()), title+" failed.")
						setPkgStatus(lastSummary)
						setPkgStatusCol("error")
						failed = true
					}
				}
			}
			if !failed {
				p.app.Notify("success", title, cmp.Or(lastSummary, title+" complete."))
			} else if lastSummary != "" {
				p.app.Notify("error", title, lastSummary)
			}
			reloadPkgs()
		}()
	}

	installPkgs := func(names []string) {
		lbl := "Install Missing"
		if len(names) == 1 {
			lbl = "Install " + names[0]
		}
		runPkgStream("install", lbl, func(ctx context.Context, svc packagesv1connect.PackageServiceClient) (func() (*packagesv1.Event, error), func() error, error) {
			st, err := svc.Install(ctx, &packagesv1.InstallRequest{Names: names})
			if err != nil {
				return nil, nil, err
			}
			return st.Receive, st.Close, nil
		})
	}

	updatePkgs := func(names []string) {
		lbl := "Update Programs"
		if len(names) == 1 {
			lbl = "Update " + names[0]
		}
		runPkgStream("update", lbl, func(ctx context.Context, svc packagesv1connect.PackageServiceClient) (func() (*packagesv1.Event, error), func() error, error) {
			st, err := svc.Update(ctx, &packagesv1.UpdateRequest{Names: names})
			if err != nil {
				return nil, nil, err
			}
			return st.Receive, st.Close, nil
		})
	}

	checkPkgs := func(names []string) {
		lbl := "Check Programs"
		if len(names) == 1 {
			lbl = "Check " + names[0]
		}
		runPkgStream("check", lbl, func(ctx context.Context, svc packagesv1connect.PackageServiceClient) (func() (*packagesv1.Event, error), func() error, error) {
			st, err := svc.Check(ctx, &packagesv1.CheckRequest{Names: names})
			if err != nil {
				return nil, nil, err
			}
			return st.Receive, st.Close, nil
		})
	}

	removePkgs := func(names []string) {
		lbl := "Remove Programs"
		if len(names) == 1 {
			lbl = "Remove " + names[0]
		}
		runPkgStream("remove", lbl, func(ctx context.Context, svc packagesv1connect.PackageServiceClient) (func() (*packagesv1.Event, error), func() error, error) {
			st, err := svc.Remove(ctx, &packagesv1.RemoveRequest{Names: names})
			if err != nil {
				return nil, nil, err
			}
			return st.Receive, st.Close, nil
		})
	}

	resetPkgPin := func(name string) {
		runPkgStream("reset", "Reset "+name, func(ctx context.Context, svc packagesv1connect.PackageServiceClient) (func() (*packagesv1.Event, error), func() error, error) {
			st, err := svc.Pin(ctx, &packagesv1.PinRequest{Name: name})
			if err != nil {
				return nil, nil, err
			}
			return st.Receive, st.Close, nil
		})
	}

	verifyPkgs := func() {
		cli := p.app.Client()
		if cli == nil || pkgBusy {
			return
		}
		setPkgBusy(true)
		setPkgAction("verify")
		setPkgStatus("Verifying installed programs…")
		setPkgStatusCol("info")
		go func() {
			defer func() {
				setPkgBusy(false)
				setPkgAction("")
			}()
			ctx, cancel := context.WithTimeout(p.app.Context(), 30*time.Second)
			defer cancel()
			r, err := packagesv1connect.NewPackageServiceClient(cli.Conn()).Verify(ctx, &packagesv1.VerifyRequest{})
			if err != nil {
				msg := state.ErrorMessage(err)
				setPkgStatus(msg)
				setPkgStatusCol("error")
				p.app.Notify("error", "Verify Programs", msg)
				return
			}
			if r != nil && r.GetOk() {
				msg := fmt.Sprintf("Verified %d programs cleanly.", len(r.GetPrograms()))
				setPkgStatus(msg)
				setPkgStatusCol("success")
				p.app.Notify("success", "Verify Programs", msg)
			} else if r != nil {
				issues := 0
				for _, vp := range r.GetPrograms() {
					if vp.GetVerdict() != packagesv1.Verdict_VERDICT_OK &&
						vp.GetVerdict() != packagesv1.Verdict_VERDICT_ABSENT &&
						vp.GetVerdict() != packagesv1.Verdict_VERDICT_PROVIDED {
						issues++
					}
				}
				msg := fmt.Sprintf("Verification found %s.", pluralCount(max(issues, len(r.GetCorrupt())), "issue", "issues"))
				setPkgStatus(msg)
				setPkgStatusCol("warning")
				p.app.Notify("warning", "Verify Programs", msg)
			}
		}()
	}

	groupByTitle := make(map[string]*toolsv1.Group, len(toolGroups))
	for _, g := range toolGroups {
		if t := strings.ToLower(strings.TrimSpace(g.GetTitle())); t != "" {
			groupByTitle[t] = g
		}
	}
	toolGroupFor := func(t *toolsv1.Tool) *toolsv1.Group {
		if t == nil {
			return nil
		}
		return groupByTitle[strings.ToLower(strings.TrimSpace(t.GetGroup()))]
	}
	isExternalTool := func(t *toolsv1.Tool) bool {
		g := toolGroupFor(t)
		return g != nil && g.GetManagement() == toolsv1.GroupManagement_GROUP_MANAGEMENT_EXTERNAL
	}
	toolSummary := func(t *toolsv1.Tool) string {
		if t == nil {
			return ""
		}
		return oneLineSummary(cmp.Or(t.GetAbout(), t.GetDescription()))
	}

	onFilter := func(v string) {
		setFilter(v)
		setSelectedIdx(0)
	}

	q := strings.ToLower(strings.TrimSpace(filter))
	var filtered []*toolsv1.Tool
	for _, t := range tools {
		if q != "" && !strings.Contains(strings.ToLower(t.GetName()+" "+t.GetGroup()+" "+t.GetAbout()+" "+t.GetDescription()), q) {
			continue
		}
		filtered = append(filtered, t)
	}
	slices.SortFunc(filtered, func(a, b *toolsv1.Tool) int {
		if d := strings.Compare(strings.ToLower(a.GetGroup()), strings.ToLower(b.GetGroup())); d != 0 {
			return d
		}
		if d := strings.Compare(strings.ToLower(a.GetName()), strings.ToLower(b.GetName())); d != 0 {
			return d
		}
		return strings.Compare(a.GetName(), b.GetName())
	})

	selIdx := selectedIdx
	if len(filtered) == 0 {
		selIdx = 0
	} else if selIdx >= len(filtered) {
		selIdx = len(filtered) - 1
	} else if selIdx < 0 {
		selIdx = 0
	}

	nameW := toolsColNameW
	if narrow || (win.W > 0 && win.W < 150) {
		nameW = toolsColNameCompactW
	}
	tightVertical := narrow && !narrowSingle
	toolsFilterPadTop, toolsFilterPadBot := max(1, L.PaneY), 1
	detailTopPad, detailBotPad := 1, 1
	pkgFilterPadTop := 1
	pkgToolbarPadTop := 1
	pkgBodyPadY := 1
	if tightVertical {
		toolsFilterPadTop, toolsFilterPadBot = 0, 0
		detailTopPad, detailBotPad = 0, 0
		pkgFilterPadTop = 0
		pkgToolbarPadTop = 0
		pkgBodyPadY = 0
	}

	toolsTitle := "Tools"
	if len(tools) > 0 {
		if q != "" {
			toolsTitle = fmt.Sprintf("Tools (%d of %d)", len(filtered), len(tools))
		} else {
			toolsTitle = fmt.Sprintf("Tools (%d)", len(tools))
		}
	}

	filterRow := []m.Node{
		m.Box(m.Props{
			Style:          m.NewStyle().Grow(1).MinW(0),
			OnFocusCapture: func(*m.FocusEvent) { toolsFilterFocusedRef.Current = true },
			OnBlurCapture:  func(*m.FocusEvent) { toolsFilterFocusedRef.Current = false },
		}, m.Input(m.InputProps{
			ID:          "tools-filter",
			Value:       &filter,
			Placeholder: "Filter tools…",
			Rounded:     m.RadiusNone,
			OnChange:    onFilter,
			OnSubmit: func(string) {
				if len(filtered) > 0 && appHandle.SetFocus != nil {
					appHandle.SetFocus("tools-list")
				}
			},
			OnKeyDown: func(ev *m.KeyEvent) {
				if ev.Mod != m.ModNone {
					return
				}
				switch ev.Key {
				case m.KeyDown:
					ev.StopPropagation()
					ev.PreventDefault()
					if len(filtered) > 0 && appHandle.SetFocus != nil {
						appHandle.SetFocus("tools-list")
					}
				case m.KeyEscape:
					ev.StopPropagation()
					ev.PreventDefault()
					if filter != "" {
						onFilter("")
					} else if len(filtered) > 0 && appHandle.SetFocus != nil {
						appHandle.SetFocus("tools-list")
					}
				}
			},
			Style: formInputStyle(th).WPct(100),
		})),
	}
	if filter != "" {
		filterRow = append(filterRow, uiBtn("tools-filter-clear", "Clear", m.ButtonText, m.RoleDefault, false, func() {
			onFilter("")
		}))
	}

	toggleColW := toggleChipColW + L.GapInline
	toolsEstVisH := max(1, winH-17-detailTopPad)
	if narrowSingle {
		toolsEstVisH = max(1, winH-15-detailTopPad)
	} else if narrow {
		toolsEstVisH = max(1, (winH-6)/2-7)
	}
	toolsScrolls := len(filtered) > toolsEstVisH
	rowRightPad := max(0, L.PaneX-1)
	colRightPad := L.PaneX
	if toolsScrolls {
		rowRightPad = L.ScrollGap
		colRightPad = L.ScrollGap + 2
	}
	colHeader := m.HStack(
		m.Text("Tool", m.NewStyle().W(nameW).Fixed().FGColor(th.FGSecondary).Bold().NoWrapText()),
		m.Text("Description", m.NewStyle().Grow(1).MinW(0).FGColor(th.FGSecondary).Bold().NoWrapText()),
		m.Text("Group", m.NewStyle().W(toolsColGroupW).Fixed().FGColor(th.FGSecondary).Bold().NoWrapText()),
	).Gap(L.GapCol).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter).PadTRBL(0, colRightPad, 0, L.PaneX+toggleColW))

	var toolsBody m.Node
	switch {
	case loading && len(tools) == 0:
		toolsBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, max(1, L.PaneY))},
			m.Spinner(m.SpinnerProps{Label: "Loading tools…"}),
		)
	case loadErr != "" && len(filtered) == 0:
		toolsBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, max(1, L.PaneY))},
			m.Text("Failed to load tools: "+loadErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)),
		)
	case !loading && loadErr == "" && len(filtered) == 0:
		emptyMsg := "No tools reported."
		if q != "" {
			emptyMsg = "No tools match the current filter."
		}
		toolsBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, max(1, L.PaneY))},
			m.Text(emptyMsg, m.NewStyle().FGColor(th.FGSecondary)),
		)
	default:
		listNode := m.VirtualList(m.VirtualListProps[*toolsv1.Tool]{
			ID:         "tools-list",
			AutoFocus:  !narrowSingle || narrowPane != "programs",
			Items:      filtered,
			Selected:   &selIdx,
			ItemHeight: 1,
			ItemKey:    func(t *toolsv1.Tool) string { return t.GetName() },
			Style:      m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
			OnSelect:   func(i int, _ *toolsv1.Tool) { setSelectedIdx(i) },
			RenderItem: func(t *toolsv1.Tool, idx int, selected, focused bool) m.Node {
				name := t.GetName()
				enabled := !t.GetDisabled()
				external := isExternalTool(t)
				blocked := enabled && !t.GetAvailable()
				nameSt := m.NewStyle().Grow(1).MinW(0).Truncate()
				descSt := m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()
				grpSt := m.NewStyle().W(toolsColGroupW).Fixed().FGColor(th.FGSecondary).Truncate()
				if selected && focused {
					nameSt = nameSt.FGColor(th.FGHighlightStrong).Bold()
					descSt = descSt.FGColor(th.FGHighlight)
					grpSt = grpSt.FGColor(th.FGHighlight)
				} else if selected {
					nameSt = nameSt.FGColor(th.FGHighlight).Bold()
					descSt = descSt.FGColor(th.FG)
					grpSt = grpSt.FGColor(th.FG)
				}
				var nameNode m.Node = m.Text(name, nameSt)
				if blocked {
					nameNode = m.HStack(
						m.Text("●", m.NewStyle().FGColor(th.Warning).NoWrapText().Fixed()),
						m.Text(name, nameSt),
					).Gap(1).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip())
				}
				lead := m.HStack(
					toggleChipRow("tool-tog-"+name, enabled, selected, focused, external, func(v bool) {
						setSelectedIdx(idx)
						if external {
							return
						}
						toggleTool(name, v)
					}),
					nameNode,
				).Gap(L.GapInline).Style(m.NewStyle().W(toggleColW + nameW).Fixed().Align(m.AlignCenter).Clip())
				rowContent := m.HStack(
					lead,
					m.Text(toolSummary(t), descSt),
					m.Text(oneLineSummary(t.GetGroup()), grpSt),
				).Gap(L.GapCol).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter))
				return listRowFocus(L, th, selected, focused, rowRightPad, rowContent)
			},
		})
		listWrap := m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
			OnFocusCapture: func(*m.FocusEvent) {
				toolsListFocusedRef.Current = true
			},
			OnBlurCapture: func(*m.FocusEvent) {
				toolsListFocusedRef.Current = false
			},
			OnKeyDownCapture: func(ev *m.KeyEvent) {
				if !toolsListFocusedRef.Current || ev.Mod != m.ModNone || (ev.Key != m.KeySpace && ev.Key != m.KeyEnter) || len(filtered) == 0 {
					return
				}
				ev.StopPropagation()
				ev.PreventDefault()
				t := filtered[selIdx]
				if isExternalTool(t) {
					if g := toolGroupFor(t); g != nil {
						if note := state.CleanText(g.GetManagedNote()); note != "" {
							p.app.Notify("info", t.GetName(), note)
						}
					}
					return
				}
				toggleTool(t.GetName(), t.GetDisabled())
			},
		}, listNode)
		if loadErr != "" {
			toolsBody = m.VStack(
				m.Box(m.Props{Style: m.NewStyle().WPct(100).Fixed().PadXY(L.PaneX, max(1, L.PaneY))},
					m.Text("Failed to load tools: "+loadErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)),
				),
				listWrap,
			).Gap(0).Style(m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)))
		} else {
			toolsBody = listWrap
		}
	}

	var detailStrip m.Node
	if len(filtered) > 0 {
		curTool := filtered[selIdx]
		curGroup := toolGroupFor(curTool)
		external := curGroup != nil && curGroup.GetManagement() == toolsv1.GroupManagement_GROUP_MANAGEMENT_EXTERNAL
		rawDesc := toolSummary(curTool)
		desc, descSettingKey := extractSettingsSlashHint(rawDesc)
		if desc == "" {
			desc = "No description available."
		}
		paneW := winW
		if !narrow {
			paneW = (winW*3)/5 - 1
		}
		availW := max(20, paneW-2*L.PaneX)
		lacksRaw := oneLineSummary(curTool.GetLacks())
		lacks, lacksSettingKey := extractSettingsSlashHint(lacksRaw)
		managedNote := ""
		managedSettingKey := ""
		if external && curGroup != nil {
			managedNote, managedSettingKey = extractSettingsSlashHint(oneLineSummary(curGroup.GetManagedNote()))
		}
		hintSettingKey := cmp.Or(lacksSettingKey, descSettingKey, managedSettingKey)

		var detailActionBtn m.Node
		detailActionW := 0
		if external && curGroup != nil && curGroup.GetLink() != nil {
			link := curGroup.GetLink()
			btnLbl := cmp.Or(state.CleanText(link.GetLabel()), "Open Settings")
			if sec := strings.TrimSpace(link.GetConfigSection()); sec != "" && p.openSettings != nil {
				targetSec := sec
				detailActionW = m.StringWidth(btnLbl) + 4
				detailActionBtn = uiBtn("tool-group-link", btnLbl, m.ButtonFlat, m.RolePrimary, false, func() {
					p.openSettings(targetSec, "")
				})
			} else if sc := strings.TrimSpace(link.GetSlashCommand()); sc != "" {
				cmd := sc
				detailActionW = m.StringWidth(btnLbl) + 4
				detailActionBtn = uiBtn("tool-group-link", btnLbl, m.ButtonFlat, m.RolePrimary, false, func() {
					if rest, ok := strings.CutPrefix(cmd, "/settings "); ok && p.openSettings != nil {
						p.openSettings("", strings.TrimSpace(rest))
						return
					}
					p.app.Send(cmd)
					if p.openChat != nil {
						p.openChat()
					}
				})
			}
		} else if hintSettingKey != "" && p.openSettings != nil {
			keyTarget := hintSettingKey
			detailActionW = m.StringWidth("Open Setting") + 4
			detailActionBtn = uiBtn("tool-open-setting", "Open Setting", m.ButtonFlat, m.RolePrimary, false, func() {
				p.openSettings("", keyTarget)
			})
		}

		statusLbl, statusCol := "Enabled", th.Success
		switch {
		case external:
			statusLbl = cmp.Or(state.CleanText(curGroup.GetManagedState()), "Managed externally")
			statusCol = th.Primary
			if !curTool.GetAvailable() {
				statusCol = th.Warning
			}
		case curTool.GetDisabled():
			statusLbl, statusCol = "Disabled", th.FGSecondary
		case !curTool.GetAvailable() && lacks != "":
			statusLbl, statusCol = "Blocked: "+lacks, th.Warning
		case !curTool.GetAvailable():
			statusLbl, statusCol = "Unavailable", th.Warning
		}
		clampTwoLinesW := func(text string, maxW int) []string {
			w := max(12, maxW)
			lines := m.WrapText(text, w, m.WrapWord)
			if len(lines) > 2 {
				line2 := strings.TrimRight(lines[1], ",;:- .…")
				for m.StringWidth(line2) > w-1 {
					if idx := strings.LastIndexByte(line2, ' '); idx > 0 {
						line2 = strings.TrimRight(line2[:idx], ",;:- .…")
					} else {
						runes := []rune(line2)
						if len(runes) == 0 {
							break
						}
						line2 = strings.TrimRight(string(runes[:len(runes)-1]), ",;:- .…")
					}
				}
				lines = []string{lines[0], line2 + "…"}
			}
			return lines
		}
		hdrW := availW
		if detailActionBtn != nil {
			hdrW = max(16, availW-detailActionW-L.GapInline)
		}
		var descRows []m.Node
		if external || (!curTool.GetDisabled() && !curTool.GetAvailable() && lacks != "") {
			namePart := curTool.GetName()
			sepPart := " · "
			hdrText := statusLbl
			if external && managedNote != "" {
				hdrText = statusLbl + " · " + managedNote
			}
			prefix := namePart + sepPart
			hdrLines := clampTwoLinesW(prefix+hdrText, hdrW)
			var firstLine m.Node
			if len(hdrLines) > 0 {
				if rest, ok := strings.CutPrefix(hdrLines[0], prefix); ok {
					firstLine = m.RichText(m.Props{Style: m.NewStyle().Grow(1).MinW(0).H(1).Truncate()},
						m.S(namePart, m.NewStyle().FGColor(th.FGHighlight).Bold()),
						m.S(sepPart, m.NewStyle().FGColor(th.FGSecondary)),
						m.S(rest, m.NewStyle().FGColor(statusCol).Bold()),
					)
				} else {
					firstLine = m.Text(hdrLines[0], m.NewStyle().Grow(1).MinW(0).H(1).FGColor(th.FGHighlight).Bold().Truncate())
				}
			}
			if firstLine != nil {
				if detailActionBtn != nil {
					descRows = append(descRows, m.HStack(firstLine, detailActionBtn).Gap(L.GapInline).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter)))
				} else {
					descRows = append(descRows, firstLine)
				}
			}
			if len(hdrLines) > 1 {
				descRows = append(descRows, m.Text(hdrLines[1], m.NewStyle().WPct(100).H(1).Fixed().FGColor(statusCol).Bold().Truncate()))
			}
			for _, dl := range clampTwoLinesW(desc, availW) {
				descRows = append(descRows, m.Text(dl, m.NewStyle().WPct(100).H(1).Fixed().FGColor(th.FGSecondary).Truncate()))
			}
		} else {
			namePart := curTool.GetName()
			sepPart := " · "
			midPart := ": "
			prefix := namePart + sepPart + statusLbl + midPart
			lines := clampTwoLinesW(prefix+desc, hdrW)
			var firstLine m.Node
			if len(lines) > 0 {
				if rest, ok := strings.CutPrefix(lines[0], prefix); ok {
					firstLine = m.RichText(m.Props{Style: m.NewStyle().Grow(1).MinW(0).H(1).Truncate()},
						m.S(namePart, m.NewStyle().FGColor(th.FGHighlight).Bold()),
						m.S(sepPart, m.NewStyle().FGColor(th.FGSecondary)),
						m.S(statusLbl, m.NewStyle().FGColor(statusCol).Bold()),
						m.S(midPart, m.NewStyle().FGColor(th.FGSecondary)),
						m.S(rest, m.NewStyle().FGColor(th.FGSecondary)),
					)
				} else {
					firstLine = m.RichText(m.Props{Style: m.NewStyle().Grow(1).MinW(0).H(1).Truncate()},
						m.S(namePart, m.NewStyle().FGColor(th.FGHighlight).Bold()),
						m.S(sepPart, m.NewStyle().FGColor(th.FGSecondary)),
						m.S(statusLbl, m.NewStyle().FGColor(statusCol).Bold()),
					)
				}
			}
			if firstLine != nil {
				if detailActionBtn != nil {
					descRows = append(descRows, m.HStack(firstLine, detailActionBtn).Gap(L.GapInline).Style(m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter)))
				} else {
					descRows = append(descRows, firstLine)
				}
			}
			if len(lines) > 1 {
				descRows = append(descRows, m.Text(lines[1], m.NewStyle().WPct(100).H(1).Fixed().FGColor(th.FGSecondary).Truncate()))
			}
		}
		detailStrip = m.VStack(
			m.Divider(),
			m.VStack(descRows...).Gap(0).Style(m.NewStyle().WPct(100).Fixed().PadTRBL(detailTopPad, L.PaneX, detailBotPad, L.PaneX)),
		).Gap(0).Style(m.NewStyle().WPct(100).Fixed())
	}

	toolsBodyCols := []m.Node{
		m.HStack(filterRow...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Fixed().Align(m.AlignCenter).PadTRBL(toolsFilterPadTop, L.PaneX, toolsFilterPadBot, max(0, L.PaneX-1))),
		colHeader,
		m.Divider(),
		toolsBody,
	}
	if detailStrip != nil {
		toolsBodyCols = append(toolsBodyCols, detailStrip)
	}
	leftCols := make([]m.Node, 0, 1+len(toolsBodyCols))
	leftCols = append(leftCols, paneHeader(L, th, paneTitleText(th, toolsTitle), refreshBtn("tools-refresh", "Refresh", reloadTools)))
	leftCols = append(leftCols, toolsBodyCols...)

	// Build Right Column: Managed Programs (PackageService).
	installedCnt, missingCnt := 0, 0
	for _, pr := range programs {
		switch pr.GetState() {
		case packagesv1.State_STATE_CURRENT, packagesv1.State_STATE_OUTDATED:
			installedCnt++
		case packagesv1.State_STATE_ABSENT, packagesv1.State_STATE_BROKEN:
			missingCnt++
		}
	}
	pq := strings.ToLower(strings.TrimSpace(pkgFilter))
	filteredPrograms := make([]*packagesv1.Program, 0, len(programs))
	for _, pr := range programs {
		if pq != "" {
			hay := strings.ToLower(pr.GetName() + " " + pr.GetTitle() + " " + pr.GetFeature() + " " + pr.GetAbout() + " " + pr.GetNote() + " " + pr.GetUnsupported() + " " + pr.GetVersion())
			if !strings.Contains(hay, pq) {
				continue
			}
		}
		filteredPrograms = append(filteredPrograms, pr)
	}
	pkgTitle := "Managed Programs"
	if len(programs) > 0 {
		if pq != "" {
			pkgTitle = fmt.Sprintf("Managed Programs (%d of %d)", len(filteredPrograms), len(programs))
		} else {
			pkgTitle = fmt.Sprintf("Managed Programs (%d/%d)", installedCnt, len(programs))
		}
	}

	onPkgFilter := func(v string) {
		setPkgFilter(v)
		setPkgSelectedIdx(0)
	}

	pkgSelIdx := pkgSelectedIdx
	if len(filteredPrograms) == 0 {
		pkgSelIdx = 0
	} else if pkgSelIdx >= len(filteredPrograms) {
		pkgSelIdx = len(filteredPrograms) - 1
	} else if pkgSelIdx < 0 {
		pkgSelIdx = 0
	}

	pkgFilterRow := []m.Node{
		m.Box(m.Props{
			Style:          m.NewStyle().Grow(1).MinW(0),
			OnFocusCapture: func(*m.FocusEvent) { pkgFilterFocusedRef.Current = true },
			OnBlurCapture:  func(*m.FocusEvent) { pkgFilterFocusedRef.Current = false },
		}, m.Input(m.InputProps{
			ID:          "pkg-filter",
			Value:       &pkgFilter,
			Placeholder: "Filter programs…",
			Rounded:     m.RadiusNone,
			OnChange:    onPkgFilter,
			OnSubmit: func(string) {
				if len(filteredPrograms) > 0 && appHandle.SetFocus != nil {
					appHandle.SetFocus("pkg-list")
				}
			},
			OnKeyDown: func(ev *m.KeyEvent) {
				if ev.Mod != m.ModNone {
					return
				}
				switch ev.Key {
				case m.KeyDown:
					ev.StopPropagation()
					ev.PreventDefault()
					if len(filteredPrograms) > 0 && appHandle.SetFocus != nil {
						appHandle.SetFocus("pkg-list")
					}
				case m.KeyEscape:
					ev.StopPropagation()
					ev.PreventDefault()
					if pkgFilter != "" {
						onPkgFilter("")
					} else if len(filteredPrograms) > 0 && appHandle.SetFocus != nil {
						appHandle.SetFocus("pkg-list")
					}
				}
			},
			Style: formInputStyle(th).WPct(100),
		})),
	}
	if pkgFilter != "" {
		pkgFilterRow = append(pkgFilterRow, uiBtn("pkg-filter-clear", "Clear", m.ButtonText, m.RoleDefault, false, func() {
			onPkgFilter("")
		}))
	}

	rightPaneW := winW
	if !narrow {
		rightPaneW = (winW * 2) / 5
	}
	rightInnerW := max(0, rightPaneW-2*L.PaneX)
	instAllLabel := "Install Missing"
	if !narrow && win.W > 0 && win.W < 150 {
		instAllLabel = "Install"
	}
	pkgToolbarWrap := narrow || (win.W > 0 && rightInnerW < 50)
	pkgToolbarStyle := m.NewStyle().WPct(100).H(1+pkgToolbarPadTop).Fixed().Align(m.AlignCenter).GapXY(L.GapInline, 0).PadTRBL(pkgToolbarPadTop, L.PaneX, 0, L.PaneX).Clip()
	if pkgToolbarWrap {
		pkgToolbarStyle = m.NewStyle().WPct(100).Fixed().Align(m.AlignCenter).GapXY(L.GapInline, 0).WrapItems().PadTRBL(pkgToolbarPadTop, L.PaneX, 0, L.PaneX)
	}
	pkgToolbar := m.HStack(
		uiBtnLoading("pkg-inst-all", instAllLabel, m.ButtonSolid, m.RolePrimary, pkgBusy || missingCnt == 0, pkgBusy && pkgAction == "install", func() {
			installPkgs(nil)
		}),
		uiBtnLoading("pkg-upd-all", "Update", m.ButtonText, m.RoleDefault, pkgBusy, pkgBusy && pkgAction == "update", func() {
			updatePkgs(nil)
		}),
		uiBtnLoading("pkg-chk-all", "Check", m.ButtonText, m.RoleDefault, pkgBusy, pkgBusy && pkgAction == "check", func() {
			checkPkgs(nil)
		}),
		uiBtnLoading("pkg-ver-all", "Verify", m.ButtonText, m.RoleDefault, pkgBusy, pkgBusy && pkgAction == "verify", verifyPkgs),
	).Gap(0).Style(pkgToolbarStyle)

	type progActionSpec struct {
		verb    string
		label   string
		role    m.ColorRole
		confirm string
	}
	programActionsFor := func(prog *packagesv1.Program) []progActionSpec {
		if prog == nil {
			return nil
		}
		isAbsent := prog.GetState() == packagesv1.State_STATE_ABSENT
		var out []progActionSpec
		seen := make(map[string]bool)
		for _, a := range prog.GetActions() {
			verb := strings.ToLower(strings.TrimSpace(a.GetVerb()))
			if seen[verb] {
				continue
			}
			switch verb {
			case "install":
				seen[verb] = true
				out = append(out, progActionSpec{verb: verb, label: "Install", role: m.RolePrimary, confirm: state.CleanText(a.GetConfirm())})
			case "update":
				if isAbsent {
					continue
				}
				seen[verb] = true
				out = append(out, progActionSpec{verb: verb, label: "Update", role: m.RoleWarning, confirm: state.CleanText(a.GetConfirm())})
			case "check":
				seen[verb] = true
				out = append(out, progActionSpec{verb: verb, label: "Check", role: m.RoleDefault, confirm: state.CleanText(a.GetConfirm())})
			case "remove":
				seen[verb] = true
				if isAbsent {
					if !prog.GetDefault() {
						continue
					}
					out = append(out, progActionSpec{verb: verb, label: "Skip", role: m.RoleDefault, confirm: state.CleanText(a.GetConfirm())})
					continue
				}
				out = append(out, progActionSpec{verb: verb, label: "Remove", role: m.RoleDanger, confirm: state.CleanText(a.GetConfirm())})
			case "reset":
				seen[verb] = true
				out = append(out, progActionSpec{verb: verb, label: "Reset", role: m.RoleDefault, confirm: state.CleanText(a.GetConfirm())})
			}
		}
		if len(out) > 0 || prog.GetState() == packagesv1.State_STATE_UNSUPPORTED {
			return out
		}
		// Fall back to state-derived actions only when the server returned no actions list.
		if len(prog.GetActions()) == 0 {
			switch prog.GetState() {
			case packagesv1.State_STATE_ABSENT:
				out = append(out, progActionSpec{verb: "install", label: "Install", role: m.RolePrimary})
			case packagesv1.State_STATE_BROKEN:
				out = append(out,
					progActionSpec{verb: "install", label: "Install", role: m.RolePrimary},
					progActionSpec{verb: "check", label: "Check", role: m.RoleDefault},
				)
			case packagesv1.State_STATE_OUTDATED:
				out = append(out,
					progActionSpec{verb: "update", label: "Update", role: m.RoleWarning},
					progActionSpec{verb: "check", label: "Check", role: m.RoleDefault},
				)
			case packagesv1.State_STATE_CURRENT:
				out = append(out, progActionSpec{verb: "check", label: "Check", role: m.RoleDefault})
			}
		}
		return out
	}

	executeProgramVerb := func(verb, pname string) {
		if pkgBusy || pname == "" {
			return
		}
		switch verb {
		case "install":
			installPkgs([]string{pname})
		case "update":
			updatePkgs([]string{pname})
		case "check":
			checkPkgs([]string{pname})
		case "remove":
			removePkgs([]string{pname})
		case "reset":
			resetPkgPin(pname)
		}
	}

	triggerProgramAction := func(prog *packagesv1.Program, act progActionSpec) {
		if prog == nil || pkgBusy {
			return
		}
		if act.confirm != "" {
			setPendingPkgConfirm(&pendingPkgAction{
				verb:    act.verb,
				label:   act.label,
				role:    act.role,
				name:    prog.GetName(),
				title:   cmp.Or(state.CleanText(prog.GetTitle()), prog.GetName()),
				confirm: act.confirm,
			})
			return
		}
		executeProgramVerb(act.verb, prog.GetName())
	}

	runProgramPrimary := func(prog *packagesv1.Program) {
		acts := programActionsFor(prog)
		if len(acts) == 0 {
			return
		}
		triggerProgramAction(prog, acts[0])
	}

	runProgramVerbKey := func(prog *packagesv1.Program, wantVerb string) bool {
		for _, act := range programActionsFor(prog) {
			if act.verb == wantVerb {
				triggerProgramAction(prog, act)
				return true
			}
		}
		return false
	}

	var pkgBanners []m.Node
	if pkgErr != "" {
		pkgBanners = append(pkgBanners, m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Fixed().PadTRBL(1, L.PaneX, 0, L.PaneX),
		}, m.Text("Failed to load programs: "+pkgErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord))))
	}
	if pkgStatus != "" {
		stCol := th.FGSecondary
		switch pkgStatusCol {
		case "success":
			stCol = th.Success
		case "warning":
			stCol = th.Warning
		case "error":
			stCol = th.Error
		case "info":
			stCol = th.Primary
		}
		pkgBanners = append(pkgBanners, m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Fixed().PadTRBL(1, L.PaneX, 0, L.PaneX),
		}, m.Text(pkgStatus, m.NewStyle().FGColor(stCol).WrapMode(m.WrapWord))))
	}

	pkgVisRows := max(3, winH-15)
	if narrowSingle {
		pkgVisRows = max(3, winH-14)
	} else if narrow {
		pkgVisRows = max(3, (winH-6)/2-7)
	}
	pkgVisRows = max(3, pkgVisRows-2*len(pkgBanners))
	pkgScrolls := len(filteredPrograms) > max(1, pkgVisRows/3)
	pkgRowRightPad := max(0, L.PaneX-1)
	if pkgScrolls {
		pkgRowRightPad = L.ScrollGap
	}
	pkgRowLeftPad := max(0, L.PaneX-1)
	pkgSelBG := unfocusedSelBG(th)

	var pkgBody m.Node
	switch {
	case pkgLoading && len(programs) == 0:
		pkgBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, max(1, L.PaneY))},
			m.Spinner(m.SpinnerProps{Label: "Loading managed programs…"}),
		)
	case !pkgLoading && pkgErr == "" && len(filteredPrograms) == 0:
		emptyMsg := "No managed programs registered."
		if pq != "" {
			emptyMsg = "No programs match the current filter."
		}
		pkgBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, max(1, L.PaneY))},
			m.Text(emptyMsg, m.NewStyle().FGColor(th.FGSecondary)),
		)
	default:
		pkgBody = m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)).PadTRBL(pkgBodyPadY, 0, pkgBodyPadY, 0),
			OnFocusCapture: func(*m.FocusEvent) {
				pkgListFocusedRef.Current = true
			},
			OnBlurCapture: func(*m.FocusEvent) {
				pkgListFocusedRef.Current = false
			},
			OnKeyDownCapture: func(ev *m.KeyEvent) {
				if !pkgListFocusedRef.Current || ev.Mod != m.ModNone || len(filteredPrograms) == 0 {
					return
				}
				curProg := filteredPrograms[pkgSelIdx]
				switch {
				case ev.Key == m.KeyEnter:
					ev.StopPropagation()
					ev.PreventDefault()
					runProgramPrimary(curProg)
				case ev.Key == m.KeyRune && (ev.Rune == 'c' || ev.Rune == 'C'):
					if runProgramVerbKey(curProg, "check") {
						ev.StopPropagation()
						ev.PreventDefault()
					}
				case ev.Key == m.KeyRune && (ev.Rune == 'u' || ev.Rune == 'U'):
					if runProgramVerbKey(curProg, "update") {
						ev.StopPropagation()
						ev.PreventDefault()
					}
				case ev.Key == m.KeyRune && (ev.Rune == 'r' || ev.Rune == 'R'):
					if runProgramVerbKey(curProg, "reset") {
						ev.StopPropagation()
						ev.PreventDefault()
					}
				case (ev.Key == m.KeyRune && (ev.Rune == 'x' || ev.Rune == 'X')) || ev.Key == m.KeyDelete:
					if runProgramVerbKey(curProg, "remove") {
						ev.StopPropagation()
						ev.PreventDefault()
					}
				}
			},
		}, m.VirtualList(m.VirtualListProps[*packagesv1.Program]{
			ID:         "pkg-list",
			AutoFocus:  narrowSingle && narrowPane == "programs",
			Items:      filteredPrograms,
			Selected:   &pkgSelIdx,
			ItemHeight: 3,
			ItemKey:    func(pr *packagesv1.Program) string { return pr.GetName() },
			Style:      m.NewStyle().WPct(100).HPct(100),
			OnSelect:   func(i int, _ *packagesv1.Program) { setPkgSelectedIdx(i) },
			RenderItem: func(prog *packagesv1.Program, idx int, selected, focused bool) m.Node {
				pname := prog.GetName()
				title := cmp.Or(state.CleanText(prog.GetTitle()), pname)
				stLbl, stCol := "Unknown", th.FGSecondary
				switch prog.GetState() {
				case packagesv1.State_STATE_CURRENT:
					stLbl, stCol = "Installed", th.Success
				case packagesv1.State_STATE_OUTDATED:
					stLbl, stCol = "Outdated", th.Warning
				case packagesv1.State_STATE_ABSENT:
					stLbl, stCol = "Missing", th.FGSecondary
				case packagesv1.State_STATE_BROKEN:
					stLbl, stCol = "Broken", th.Error
				case packagesv1.State_STATE_UNSUPPORTED:
					stLbl, stCol = "Unsupported", th.FGSecondary
				}

				actionSpecs := programActionsFor(prog)
				compactChips := len(actionSpecs) >= 3 || rightInnerW < 52
				pActs := make([]m.Node, 0, len(actionSpecs))
				hasInstallBtn := false
				hasCheckBtn := false
				for _, spec := range actionSpecs {
					act := spec
					if act.verb == "install" || act.verb == "update" {
						hasInstallBtn = true
					}
					if act.verb == "check" {
						hasCheckBtn = true
					}
					pActs = append(pActs, pkgActionChip(act.label, act.role, selected, focused, pkgBusy, compactChips, func() {
						setPkgSelectedIdx(idx)
						triggerProgramAction(prog, act)
					}))
				}

				var metaParts []string
				if prog.GetState() == packagesv1.State_STATE_UNSUPPORTED {
					if unsup := oneLineSummary(prog.GetUnsupported()); unsup != "" {
						metaParts = append(metaParts, unsup)
					}
				}
				if ver := cmp.Or(prog.GetVersion(), prog.GetPinned()); ver != "" {
					metaParts = append(metaParts, ver)
				}
				if feat := state.CleanText(prog.GetFeature()); feat != "" {
					metaParts = append(metaParts, feat)
				}
				note := cleanProgramNote(prog.GetNote(), hasInstallBtn, hasCheckBtn)
				if note == "" {
					note = oneLineSummary(prog.GetAbout())
				}
				if note != "" {
					metaParts = append(metaParts, note)
				}

				var rowBG m.Color
				var rail m.Node
				bodySt := m.NewStyle().WPct(100).H(2).Fixed().Row().PadTRBL(0, 1, 0, 0)
				if selected && focused {
					rowBG = th.FGHighlightBG
					railCol := m.Mix(th.Primary, th.FGHighlightStrong, 0.45)
					railSt := m.NewStyle().W(1).H(1).Fixed().FGColor(railCol).BGColor(rowBG)
					rail = m.VStack(m.Text("▎", railSt), m.Text("▎", railSt)).Gap(0).
						Style(m.NewStyle().W(1).H(2).Fixed().BGColor(rowBG))
					bodySt = bodySt.BGColor(rowBG)
				} else if selected {
					rowBG = pkgSelBG
					railCol := m.Mix(th.Border, th.FGSecondary, 0.40)
					railSt := m.NewStyle().W(1).H(1).Fixed().FGColor(railCol).BGColor(rowBG)
					rail = m.VStack(m.Text("▎", railSt), m.Text("▎", railSt)).Gap(0).
						Style(m.NewStyle().W(1).H(2).Fixed().BGColor(rowBG))
					bodySt = bodySt.BGColor(rowBG)
				} else {
					rail = m.Box(m.Props{Style: m.NewStyle().W(1).H(2).Fixed()})
				}

				titleSt := m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).Truncate()
				tagFG := stCol
				if selected && focused {
					titleSt = titleSt.FGColor(th.FGHighlightStrong).BGColor(rowBG).Bold()
					if tagFG == th.FGSecondary {
						tagFG = th.FGHighlight
					}
				} else if selected {
					titleSt = titleSt.FGColor(th.FG).BGColor(rowBG)
				}
				tagSt := m.NewStyle().FGColor(tagFG).Bold().NoWrapText().Fixed()
				if rowBG.IsSet() {
					tagSt = tagSt.BGColor(rowBG)
				}
				row1St := m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter)
				if rowBG.IsSet() {
					row1St = row1St.BGColor(rowBG)
				}
				row1Parts := []m.Node{
					m.Text(title, titleSt),
					m.Text(stLbl, tagSt),
				}
				if len(pActs) > 0 {
					actsSt := m.NewStyle().H(1).Fixed().Align(m.AlignCenter).Justify(m.JustifyEnd)
					if rowBG.IsSet() {
						actsSt = actsSt.BGColor(rowBG)
					}
					row1Parts = append(row1Parts, m.HStack(pActs...).Gap(L.GapInline).Style(actsSt))
				}
				row1 := m.HStack(row1Parts...).Gap(L.GapInline).Style(row1St)

				var row2 m.Node
				if len(metaParts) > 0 {
					metaSt := m.NewStyle().WPct(100).H(1).Fixed().FGColor(th.FGSecondary).Truncate()
					if selected && focused {
						metaSt = metaSt.FGColor(th.FGHighlight).BGColor(rowBG)
					} else if selected {
						metaSt = metaSt.BGColor(rowBG)
					}
					row2 = m.Text(strings.Join(metaParts, " · "), metaSt)
				} else {
					emptySt := m.NewStyle().WPct(100).H(1).Fixed()
					if rowBG.IsSet() {
						emptySt = emptySt.BGColor(rowBG)
					}
					row2 = m.Box(m.Props{Style: emptySt})
				}

				contentSt := m.NewStyle().Grow(1).MinW(0).H(2).Clip()
				if rowBG.IsSet() {
					contentSt = contentSt.BGColor(rowBG)
				}
				itemBlock := m.Box(m.Props{
					Style: m.NewStyle().WPct(100).H(2).Fixed().PadTRBL(0, pkgRowRightPad, 0, pkgRowLeftPad),
				}, m.Box(m.Props{Style: bodySt},
					rail,
					m.VStack(row1, row2).Gap(0).Style(contentSt),
				))
				sepRow := m.Box(m.Props{Style: m.NewStyle().WPct(100).H(1).Fixed()})
				return m.VStack(itemBlock, sepRow).Gap(0).Style(m.NewStyle().WPct(100).H(3).Fixed())
			},
		}))
	}

	pkgBodyCols := []m.Node{
		m.HStack(pkgFilterRow...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Fixed().Align(m.AlignCenter).PadTRBL(pkgFilterPadTop, L.PaneX, 0, max(0, L.PaneX-1))),
		pkgToolbar,
		m.Divider(),
	}
	pkgBodyCols = append(pkgBodyCols, pkgBanners...)
	pkgBodyCols = append(pkgBodyCols, pkgBody)

	buildLeft := func(st m.Style) m.Node {
		return m.Box(m.Props{Style: st}, leftCols...)
	}
	buildRight := func(st m.Style) m.Node {
		rightCols := make([]m.Node, 0, 1+len(pkgBodyCols))
		rightCols = append(rightCols, paneHeader(L, th, paneTitleText(th, pkgTitle), refreshBtn("pkg-refresh", "Refresh", reloadPkgs)))
		rightCols = append(rightCols, pkgBodyCols...)
		return m.Box(m.Props{
			Style:          st,
			OnFocusCapture: func(*m.FocusEvent) { pkgPaneFocusedRef.Current = true },
			OnBlurCapture:  func(*m.FocusEvent) { pkgPaneFocusedRef.Current = false },
		}, rightCols...)
	}

	var pkgConfirmModal m.Node
	if pendingPkgConfirm != nil {
		act := pendingPkgConfirm
		actionLabel := cmp.Or(act.label, humanLabel(act.verb))
		confirmFooter := m.HStack(
			uiBtn("pkg-confirm-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, func() {
				setPendingPkgConfirm(nil)
			}),
			uiBtn("pkg-confirm-ok", actionLabel, m.ButtonSolid, act.role, false, func() {
				setPendingPkgConfirm(nil)
				executeProgramVerb(act.verb, act.name)
			}),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifyEnd).BGColor(th.BG))
		pkgConfirmModal = uiModal(
			true,
			actionLabel+" "+act.title+"?",
			"",
			L.DialogFormW,
			win.W,
			win.H,
			confirmFooter,
			func() { setPendingPkgConfirm(nil) },
			m.Text(act.confirm, m.NewStyle().FGColor(th.FG).BGColor(th.BG).WrapMode(m.WrapWord)),
		)
	}

	var toolsView m.Node
	if narrowSingle {
		switcher := m.HStack(
			segmentedChip("tools-pane-tools", toolsTitle, m.Color{}, narrowPane != "programs", func() {
				setNarrowPane("tools")
			}),
			segmentedChip("tools-pane-pkgs", pkgTitle, m.Color{}, narrowPane == "programs", func() {
				setNarrowPane("programs")
			}),
		).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).MinW(0).Clip())
		var activeRefresh m.Node = refreshBtn("tools-refresh", "Refresh", reloadTools)
		activeCols := toolsBodyCols
		if narrowPane == "programs" {
			activeRefresh = refreshBtn("pkg-refresh", "Refresh", reloadPkgs)
			activeCols = pkgBodyCols
		}
		paneCols := make([]m.Node, 0, 1+len(activeCols))
		paneCols = append(paneCols, paneHeader(L, th, switcher, activeRefresh))
		paneCols = append(paneCols, activeCols...)
		toolsView = m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Col().Clip()}, paneCols...)
	} else if narrow {
		toolsView = m.VStack(
			buildLeft(m.NewStyle().WPct(100).Flex(1).MinH(0).Col()),
			m.Divider(),
			buildRight(m.NewStyle().WPct(100).Flex(1).MinH(0).Col()),
		).Gap(0).Style(m.NewStyle().WPct(100).HPct(100).Clip())
	} else {
		toolsView = m.HStack(
			buildLeft(m.NewStyle().Flex(3).MinW(0).HPct(100).Col().WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border)),
			buildRight(m.NewStyle().Flex(2).MinW(0).HPct(100).Col()),
		).Style(m.NewStyle().WPct(100).HPct(100).Clip())
	}

	return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100)}, toolsView, pkgConfirmModal)
})

// 4. Doctor & Status (DoctorService, StatusService, DaemonService, UpdateService, BackupService)
var sysDoctorComp = m.Component(func(c *m.Ctx, p sysSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	L := p.layout

	results, setResults := m.UseState(c, []*doctorv1.Result(nil))
	docChecks, setDocChecks := m.UseState(c, (*doctorv1.ChecksResponse)(nil))
	running, setRunning := m.UseState(c, false)
	docBusy, setDocBusy := m.UseState(c, false)
	docErr, setDocErr := m.UseState(c, "")
	narrowPane, setNarrowPane := m.UseState(c, "doctor")
	docCancelRef := m.UseRef(c, &streamCancelBox{})

	statusRep, setStatusRep := m.UseState(c, (*statusv1.ReportResponse)(nil))
	statLoading, setStatLoading := m.UseState(c, false)
	statErr, setStatErr := m.UseState(c, "")

	// Background service (DaemonService).
	daemonRep, setDaemonRep := m.UseState(c, (*installv1.ReportResponse)(nil))
	daemonErr, setDaemonErr := m.UseState(c, "")
	daemonBusy, setDaemonBusy := m.UseState(c, false)
	confirmDaemonRemove, setConfirmDaemonRemove := m.UseState(c, false)
	type pendingDaemonInterrupt struct {
		action string
		title  string
		reason string
	}
	daemonInterrupt, setDaemonInterrupt := m.UseState(c, (*pendingDaemonInterrupt)(nil))

	// Updates (UpdateService).
	updStatus, setUpdStatus := m.UseState(c, (*updatev1.StatusResponse)(nil))
	updErr, setUpdErr := m.UseState(c, "")
	updChecking, setUpdChecking := m.UseState(c, false)
	updApplying, setUpdApplying := m.UseState(c, false)
	updApplyStatus, setUpdApplyStatus := m.UseState(c, "")
	updConfirmQuestion, setUpdConfirmQuestion := m.UseState(c, "")
	updCancelRef := m.UseRef(c, &streamCancelBox{})

	// Backups & Snapshots (BackupService).
	archResp, setArchResp := m.UseState(c, (*backupv1.ArchivesResponse)(nil))
	snapResp, setSnapResp := m.UseState(c, (*backupv1.SnapshotsResponse)(nil))
	backupErr, setBackupErr := m.UseState(c, "")
	snapBusy, setSnapBusy := m.UseState(c, false)
	bkpStreamBusy, setBkpStreamBusy := m.UseState(c, false)
	bkpStatus, setBkpStatus := m.UseState(c, "")
	backupsExpanded, setBackupsExpanded := m.UseState(c, false)
	pendingRestore, setPendingRestore := m.UseState(c, (*pendingBackupRestore)(nil))
	bkpCancelRef := m.UseRef(c, &streamCancelBox{})

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			docCancelRef.Current.stop()
			updCancelRef.Current.stop()
			bkpCancelRef.Current.stop()
		}
	}, m.OnMount)

	loadStatus := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setStatLoading(true)
		setStatErr("")
		go func() {
			defer setStatLoading(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			r, err := statusv1connect.NewStatusServiceClient(cli.Conn()).Report(ctx, &statusv1.ReportRequest{})
			if err != nil {
				setStatErr(state.ErrorMessage(err))
				return
			}
			if r != nil {
				setStatusRep(r)
			}
		}()
	}

	loadDaemon := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setDaemonErr("")
		go func() {
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			r, err := installv1connect.NewDaemonServiceClient(cli.Conn()).Report(ctx, &installv1.ReportRequest{})
			if err != nil {
				setDaemonErr(state.ErrorMessage(err))
				return
			}
			setDaemonRep(r)
		}()
	}

	loadUpdate := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setUpdErr("")
		go func() {
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			r, err := updatev1connect.NewUpdateServiceClient(cli.Conn()).Status(ctx, &updatev1.StatusRequest{})
			if err != nil {
				setUpdErr(state.ErrorMessage(err))
				return
			}
			setUpdStatus(r)
		}()
	}

	loadBackup := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setBackupErr("")
		go func() {
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			svc := backupv1connect.NewBackupServiceClient(cli.Conn())
			ar, aerr := svc.Archives(ctx, &backupv1.ArchivesRequest{})
			sr, serr := svc.Snapshots(ctx, &backupv1.SnapshotsRequest{})
			if aerr != nil {
				setBackupErr(state.ErrorMessage(aerr))
			} else {
				setArchResp(ar)
			}
			if serr != nil && aerr == nil {
				setBackupErr(state.ErrorMessage(serr))
			} else if serr == nil {
				setSnapResp(sr)
			}
		}()
	}

	loadDoctorChecks := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		go func() {
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			r, err := doctorv1connect.NewDoctorServiceClient(cli.Conn()).Checks(ctx, &doctorv1.ChecksRequest{})
			if err == nil && r != nil {
				setDocChecks(r)
			}
		}()
	}

	reloadAllStatus := func() {
		loadDoctorChecks()
		loadStatus()
		loadDaemon()
		loadUpdate()
		loadBackup()
	}

	runDaemonAction := func(title string, fn func(context.Context, installv1connect.DaemonServiceClient) error) {
		cli := p.app.Client()
		if cli == nil || daemonBusy {
			return
		}
		setDaemonBusy(true)
		go func() {
			defer setDaemonBusy(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 25*time.Second)
			defer cancel()
			if err := fn(ctx, installv1connect.NewDaemonServiceClient(cli.Conn())); err != nil {
				p.app.Notify("error", title, state.ErrorMessage(err))
				return
			}
			p.app.Notify("success", "Background Service", title+" completed.")
			loadDaemon()
		}()
	}

	runDaemonStopOrRestart := func(action string, interrupt bool) {
		cli := p.app.Client()
		if cli == nil || daemonBusy {
			return
		}
		title := "Restart service"
		if action == "stop" {
			title = "Stop service"
		}
		setDaemonBusy(true)
		go func() {
			defer setDaemonBusy(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 25*time.Second)
			defer cancel()
			svc := installv1connect.NewDaemonServiceClient(cli.Conn())
			var err error
			if action == "stop" {
				_, err = svc.Stop(ctx, &installv1.StopRequest{Interrupt: interrupt})
			} else {
				_, err = svc.Restart(ctx, &installv1.RestartRequest{Interrupt: interrupt})
			}
			if err != nil {
				if !interrupt && connect.CodeOf(err) == connect.CodeFailedPrecondition {
					setDaemonInterrupt(&pendingDaemonInterrupt{
						action: action,
						title:  title,
						reason: state.ErrorMessage(err),
					})
					return
				}
				p.app.Notify("error", title, state.ErrorMessage(err))
				return
			}
			p.app.Notify("success", "Background Service", title+" completed.")
			loadDaemon()
		}()
	}

	checkUpdates := func() {
		cli := p.app.Client()
		if cli == nil || updChecking || updApplying {
			return
		}
		setUpdChecking(true)
		go func() {
			defer setUpdChecking(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 25*time.Second)
			defer cancel()
			r, err := updatev1connect.NewUpdateServiceClient(cli.Conn()).Check(ctx, &updatev1.CheckRequest{})
			if err != nil {
				p.app.Notify("error", "Updates", state.ErrorMessage(err))
				return
			}
			msg := "Checked for updates."
			if r != nil && r.GetOffer() != nil {
				off := r.GetOffer()
				if off.GetNewer() && off.GetVersion() != "" {
					msg = "Update available: " + off.GetVersion()
				} else if off.GetSaid() != "" {
					msg = state.CleanText(off.GetSaid())
				} else {
					msg = "Already up to date."
				}
			}
			p.app.Notify("info", "Updates", msg)
			loadUpdate()
		}()
	}

	applyUpdate := func(yes bool) {
		cli := p.app.Client()
		if cli == nil || updApplying {
			return
		}
		ctx, cancel := context.WithTimeout(p.app.Context(), 5*time.Minute)
		updCancelRef.Current.replace(cancel)
		setUpdApplying(true)
		setUpdApplyStatus("Applying update…")
		go func() {
			defer func() {
				cancel()
				setUpdApplying(false)
			}()
			stream, err := updatev1connect.NewUpdateServiceClient(cli.Conn()).Apply(ctx, &updatev1.ApplyRequest{
				Options: &updatev1.Options{Yes: yes},
			})
			if err != nil {
				msg := state.ErrorMessage(err)
				setUpdApplyStatus(msg)
				p.app.Notify("error", "Updates", msg)
				return
			}
			defer func() { _ = stream.Close() }()
			var receipt *updatev1.Receipt
			var question string
			for {
				ev, rerr := stream.Receive()
				if rerr != nil {
					if rerr != io.EOF && !errors.Is(rerr, context.Canceled) {
						msg := state.ErrorMessage(rerr)
						setUpdApplyStatus(msg)
						p.app.Notify("error", "Updates", msg)
					}
					break
				}
				switch {
				case ev.GetStatus() != "":
					setUpdApplyStatus(state.CleanText(ev.GetStatus()))
				case ev.GetLine() != "":
					setUpdApplyStatus(state.CleanText(ev.GetLine()))
				case ev.GetQuestion() != "":
					question = state.CleanText(ev.GetQuestion())
				case ev.GetReceipt() != nil:
					receipt = ev.GetReceipt()
				}
			}
			if question != "" {
				setUpdApplyStatus("")
				setUpdConfirmQuestion(question)
				return
			}
			if receipt != nil {
				out := strings.ToLower(strings.TrimSpace(receipt.GetOutcome()))
				reason := state.CleanText(receipt.GetReason())
				switch out {
				case "success", "current":
					msg := cmp.Or(reason, "Update applied.")
					setUpdApplyStatus(msg)
					p.app.Notify("success", "Updates", msg)
				case "partial", "held":
					msg := cmp.Or(reason, "Update "+out+".")
					setUpdApplyStatus(msg)
					p.app.Notify("warning", "Updates", msg)
				default:
					msg := cmp.Or(reason, "Update "+cmp.Or(out, "failed")+".")
					setUpdApplyStatus(msg)
					p.app.Notify("error", "Updates", msg)
				}
			}
			loadUpdate()
		}()
	}

	takeSnapshot := func() {
		cli := p.app.Client()
		if cli == nil || snapBusy || bkpStreamBusy {
			return
		}
		setSnapBusy(true)
		go func() {
			defer setSnapBusy(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 30*time.Second)
			defer cancel()
			r, err := backupv1connect.NewBackupServiceClient(cli.Conn()).Snapshot(ctx, &backupv1.SnapshotRequest{})
			if err != nil {
				p.app.Notify("error", "Snapshot", state.ErrorMessage(err))
				return
			}
			msg := "Created snapshot."
			if r != nil && r.GetSnapshot() != nil && r.GetSnapshot().GetId() != "" {
				msg = "Created snapshot " + r.GetSnapshot().GetId() + "."
			}
			p.app.Notify("success", "Backups", msg)
			loadBackup()
		}()
	}

	createBackupArchive := func() {
		cli := p.app.Client()
		if cli == nil || snapBusy || bkpStreamBusy {
			return
		}
		ctx, cancel := context.WithTimeout(p.app.Context(), 3*time.Minute)
		bkpCancelRef.Current.replace(cancel)
		setBkpStreamBusy(true)
		setBkpStatus("Creating backup archive…")
		go func() {
			defer func() {
				cancel()
				setBkpStreamBusy(false)
			}()
			stream, err := backupv1connect.NewBackupServiceClient(cli.Conn()).Create(ctx, &backupv1.CreateRequest{})
			if err != nil {
				msg := state.ErrorMessage(err)
				setBkpStatus(msg)
				p.app.Notify("error", "Backup Archive", msg)
				return
			}
			defer func() { _ = stream.Close() }()
			var done *backupv1.Done
			for {
				ev, rerr := stream.Receive()
				if rerr != nil {
					if rerr != io.EOF && !errors.Is(rerr, context.Canceled) {
						msg := state.ErrorMessage(rerr)
						setBkpStatus(msg)
						p.app.Notify("error", "Backup Archive", msg)
					}
					break
				}
				if line := state.CleanText(ev.GetLine()); line != "" {
					setBkpStatus(line)
				} else if pr := ev.GetProgress(); pr != nil && pr.GetTotal() > 0 {
					setBkpStatus(fmt.Sprintf("Archiving files (%d/%d)…", pr.GetDone(), pr.GetTotal()))
				} else if d := ev.GetDone(); d != nil {
					done = d
				}
			}
			if done != nil {
				if len(done.GetProblems()) > 0 {
					msg := strings.Join(done.GetProblems(), "; ")
					setBkpStatus(msg)
					p.app.Notify("warning", "Backup Archive", msg)
				} else {
					name := ""
					if done.GetArchive() != nil {
						name = state.CleanText(done.GetArchive().GetName())
					}
					msg := "Created backup archive."
					if name != "" {
						msg = "Created archive " + name + "."
					}
					setBkpStatus(msg)
					p.app.Notify("success", "Backups", msg)
				}
			}
			loadBackup()
		}()
	}

	runBackupRestore := func(req pendingBackupRestore) {
		cli := p.app.Client()
		if cli == nil || snapBusy || bkpStreamBusy {
			return
		}
		ctx, cancel := context.WithTimeout(p.app.Context(), 3*time.Minute)
		bkpCancelRef.Current.replace(cancel)
		setBkpStreamBusy(true)
		setBkpStatus("Restoring " + req.label + "…")
		go func() {
			defer func() {
				cancel()
				setBkpStreamBusy(false)
			}()
			rreq := &backupv1.RestoreRequest{
				Trust:  req.trust,
				Others: req.others,
			}
			if req.kind == "snapshot" {
				rreq.Snapshot = req.target
			} else {
				rreq.Path = req.target
			}
			stream, err := backupv1connect.NewBackupServiceClient(cli.Conn()).Restore(ctx, rreq)
			if err != nil {
				msg := state.ErrorMessage(err)
				setBkpStatus(msg)
				p.app.Notify("error", "Restore", msg)
				return
			}
			defer func() { _ = stream.Close() }()
			var done *backupv1.Done
			for {
				ev, rerr := stream.Receive()
				if rerr != nil {
					if rerr != io.EOF && !errors.Is(rerr, context.Canceled) {
						msg := state.ErrorMessage(rerr)
						setBkpStatus(msg)
						p.app.Notify("error", "Restore", msg)
					}
					break
				}
				if line := state.CleanText(ev.GetLine()); line != "" {
					setBkpStatus(line)
				} else if pr := ev.GetProgress(); pr != nil && pr.GetTotal() > 0 {
					setBkpStatus(fmt.Sprintf("Restoring files (%d/%d)…", pr.GetDone(), pr.GetTotal()))
				} else if d := ev.GetDone(); d != nil {
					done = d
				}
			}
			if done != nil {
				if done.GetUntrusted() {
					next := req
					next.untrusted = true
					next.key = state.CleanText(done.GetKey())
					setBkpStatus("")
					setPendingRestore(&next)
					return
				}
				if done.GetWindows() > 0 {
					next := req
					next.windows = done.GetWindows()
					setBkpStatus("")
					setPendingRestore(&next)
					return
				}
				var detailParts []string
				if len(done.GetProblems()) > 0 {
					detailParts = append(detailParts, strings.Join(done.GetProblems(), "; "))
				} else {
					detailParts = append(detailParts, fmt.Sprintf("Restored %s.", pluralCount(int(done.GetWritten()), "file", "files")))
				}
				if undo := state.CleanText(done.GetUndo()); undo != "" {
					detailParts = append(detailParts, "Safety snapshot: "+undo+".")
				}
				if staging := state.CleanText(done.GetStaging()); staging != "" {
					detailParts = append(detailParts, "Staging: "+staging+".")
				}
				if parked := done.GetParked(); len(parked) > 0 {
					var parkedDesc []string
					for _, pk := range parked {
						if s := cmp.Or(state.CleanText(pk.GetSaid()), state.CleanText(pk.GetPath()), state.CleanText(pk.GetReason())); s != "" {
							parkedDesc = append(parkedDesc, s)
						}
					}
					if len(parkedDesc) > 0 {
						detailParts = append(detailParts, fmt.Sprintf("Kept aside (%d): %s.", len(parked), strings.Join(parkedDesc, "; ")))
					} else {
						detailParts = append(detailParts, fmt.Sprintf("Kept %s aside.", pluralCount(len(parked), "item", "items")))
					}
				}
				if relinked := state.CleanText(done.GetRelinked()); relinked != "" {
					detailParts = append(detailParts, relinked)
				}
				msg := strings.Join(detailParts, " ")
				setBkpStatus(msg)
				if len(done.GetProblems()) > 0 || len(done.GetParked()) > 0 {
					p.app.Notify("warning", "Restore", msg)
				} else {
					p.app.Notify("success", "Backups", msg)
				}
			}
			reloadAllStatus()
		}()
	}

	dismissDoctorFinding := func(ref string, restore bool) {
		cli := p.app.Client()
		if cli == nil || docBusy || running || ref == "" {
			return
		}
		setDocBusy(true)
		go func() {
			defer setDocBusy(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			if _, err := doctorv1connect.NewDoctorServiceClient(cli.Conn()).Dismiss(ctx, &doctorv1.DismissRequest{
				Ref:     ref,
				Restore: restore,
			}); err != nil {
				p.app.Notify("error", "Doctor", state.ErrorMessage(err))
				return
			}
			next := make([]*doctorv1.Result, 0, len(results))
			for _, res := range results {
				cloned, _ := proto.Clone(res).(*doctorv1.Result)
				if cloned == nil {
					continue
				}
				for _, f := range cloned.GetFindings() {
					if f.GetRef() == ref {
						f.Dismissed = !restore
					}
				}
				next = append(next, cloned)
			}
			setResults(next)
		}()
	}

	repairDoctorFinding := func(ref string) {
		cli := p.app.Client()
		if cli == nil || docBusy || running || ref == "" {
			return
		}
		setDocBusy(true)
		go func() {
			defer setDocBusy(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 45*time.Second)
			defer cancel()
			stream, err := doctorv1connect.NewDoctorServiceClient(cli.Conn()).Run(ctx, &doctorv1.RunRequest{
				Repair:  true,
				Finding: ref,
			})
			if err != nil {
				p.app.Notify("error", "Doctor Repair", state.ErrorMessage(err))
				return
			}
			var updated []*doctorv1.Result
			for {
				msg, rerr := stream.Receive()
				if rerr != nil {
					if rerr != io.EOF && !errors.Is(rerr, context.Canceled) {
						p.app.Notify("error", "Doctor Repair", state.ErrorMessage(rerr))
					}
					break
				}
				if res := msg.GetResult(); res != nil {
					updated = append(updated, res)
				}
			}
			_ = stream.Close()
			if len(updated) == 0 {
				return
			}
			next := slices.Clone(results)
			for _, u := range updated {
				name := u.GetCheck().GetName()
				replaced := false
				for idx, existing := range next {
					if name != "" && existing.GetCheck().GetName() == name {
						next[idx] = u
						replaced = true
						break
					}
				}
				if !replaced {
					next = append(next, u)
				}
			}
			setResults(next)
		}()
	}

	runDoctor := func(repair bool) {
		cli := p.app.Client()
		if cli == nil || running {
			return
		}
		ctx, cancel := context.WithTimeout(p.app.Context(), 60*time.Second)
		docCancelRef.Current.replace(cancel)
		setRunning(true)
		setDocErr("")
		setResults(nil)
		go func() {
			defer func() {
				cancel()
				setRunning(false)
			}()
			stream, err := doctorv1connect.NewDoctorServiceClient(cli.Conn()).Run(ctx, &doctorv1.RunRequest{Repair: repair})
			if err != nil {
				if errors.Is(err, context.Canceled) || ctx.Err() == context.Canceled {
					return
				}
				msg := state.ErrorMessage(err)
				setDocErr(msg)
				p.app.Notify("error", "Doctor", msg)
				return
			}
			var acc []*doctorv1.Result
			for {
				msg, rerr := stream.Receive()
				if rerr != nil {
					if rerr != io.EOF && !errors.Is(rerr, context.Canceled) && ctx.Err() != context.Canceled {
						errMsg := state.ErrorMessage(rerr)
						setDocErr(errMsg)
						p.app.Notify("error", "Doctor", errMsg)
					}
					break
				}
				if res := msg.GetResult(); res != nil {
					acc = append(acc, res)
					setResults(append([]*doctorv1.Result(nil), acc...))
				}
			}
			_ = stream.Close()
		}()
	}

	m.UseEffect(c, func() m.Cleanup { reloadAllStatus(); return nil }, p.linkRev, p.profile)

	warnCount, failCount, dismissedCount := 0, 0, 0
	hasFixable := false
	var docNodes []m.Node
	docEmpty := !running && docErr == "" && len(results) == 0
	if running {
		docNodes = append(docNodes, m.Spinner(m.SpinnerProps{Label: "Running health checks…"}))
	}
	if docErr != "" {
		docNodes = append(docNodes, m.Text("Doctor error: "+docErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
	}
	for i, res := range results {
		title := cmp.Or(res.GetCheck().GetTitle(), res.GetCheck().GetName())
		var lines []m.Node
		for j, f := range res.GetFindings() {
			dismissed := f.GetDismissed()
			col, mark := th.Success, "✓"
			if dismissed {
				dismissedCount++
				col, mark = th.FGSecondary, "-"
			} else {
				if f.GetRepairable() {
					hasFixable = true
				}
				switch f.GetStatus() {
				case doctorv1.Status_STATUS_WARN:
					col, mark = th.Warning, "!"
					warnCount++
				case doctorv1.Status_STATUS_FAIL:
					col, mark = th.Error, "✕"
					failCount++
				case doctorv1.Status_STATUS_NOTE:
					col, mark = th.FGSecondary, "·"
				}
			}
			fText := mark + " " + state.CleanText(f.GetText())
			if dismissed {
				fText += " (dismissed)"
			}
			fRef := f.GetRef()
			var fBtns []m.Node
			if !dismissed && f.GetRepairable() && fRef != "" {
				fBtns = append(fBtns, uiBtn(fmt.Sprintf("doc-rep-%d-%d", i, j), "Repair", m.ButtonFlat, m.RoleWarning, docBusy || running, func() {
					repairDoctorFinding(fRef)
				}))
			}
			if fRef != "" && (dismissed || f.GetStatus() == doctorv1.Status_STATUS_WARN || f.GetStatus() == doctorv1.Status_STATUS_FAIL) {
				actLbl := "Dismiss"
				if dismissed {
					actLbl = "Restore"
				}
				fBtns = append(fBtns, flushTextBtn(fmt.Sprintf("doc-dis-%d-%d", i, j), actLbl, th.FGSecondary, func() {
					dismissDoctorFinding(fRef, dismissed)
				}))
			}
			if len(fBtns) > 0 {
				lines = append(lines, m.HStack(
					m.Text(fText, m.NewStyle().FGColor(col).Grow(1).MinW(0).WrapMode(m.WrapWord)),
					m.HStack(fBtns...).Gap(L.GapInline).Style(m.NewStyle().Fixed().Align(m.AlignCenter)),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignStart)).Key(fmt.Sprintf("f-%d-%d", i, j)))
			} else {
				lines = append(lines, m.Text(fText, m.NewStyle().FGColor(col).WrapMode(m.WrapWord)).Key(fmt.Sprintf("f-%d-%d", i, j)))
			}
			if det := state.CleanText(f.GetDetail()); det != "" {
				lines = append(lines, m.Text(det, m.NewStyle().FGColor(th.FGSecondary).PadTRBL(0, 0, 0, 2).WrapMode(m.WrapWord)).Key(fmt.Sprintf("fd-%d-%d", i, j)))
			}
			if fix := state.CleanText(f.GetFix()); fix != "" && !dismissed {
				lines = append(lines, m.Text("Fix: "+fix, m.NewStyle().FGColor(th.Primary).PadTRBL(0, 0, 0, 2).WrapMode(m.WrapWord)).Key(fmt.Sprintf("fx-%d-%d", i, j)))
			}
		}
		for j, rep := range res.GetRepairs() {
			if errText := state.CleanText(rep.GetError()); errText != "" {
				lbl := cmp.Or(state.CleanText(rep.GetSaid()), rep.GetRef())
				msg := "✕ Repair failed: " + errText
				if lbl != "" {
					msg = "✕ Repair failed (" + lbl + "): " + errText
				}
				lines = append(lines, m.Text(msg, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)).Key(fmt.Sprintf("rp-%d-%d", i, j)))
			} else {
				msg := "✓ Repaired: " + cmp.Or(state.CleanText(rep.GetSaid()), rep.GetRef(), "completed")
				lines = append(lines, m.Text(msg, m.NewStyle().FGColor(th.Success).WrapMode(m.WrapWord)).Key(fmt.Sprintf("rp-%d-%d", i, j)))
			}
		}
		if len(lines) > 0 {
			docNodes = append(docNodes, keyedNode(fmt.Sprintf("dr-%d", i), cardBox(L, th, true,
				m.Text(state.CleanText(title), m.NewStyle().FGColor(th.FGHighlight).Bold().WrapMode(m.WrapWord)),
				m.VStack(lines...).Gap(0).Style(m.NewStyle().WPct(100)),
			)))
		}
	}

	docActions := func() m.Node {
		btns := []m.Node{
			uiBtnLoading("doc-run-btn", "Run Doctor", m.ButtonSolid, m.RolePrimary, running, running, func() {
				runDoctor(false)
			}),
		}
		if hasFixable {
			btns = append(btns, uiBtn("doc-fix-btn", "Run Fix", m.ButtonFlat, m.RoleWarning, running, func() {
				runDoctor(true)
			}))
		}
		return m.HStack(btns...).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed())
	}

	var scheduledAreaRows []string
	if docEmpty {
		docNodes = append(docNodes, m.VStack(
			m.Text("Checks providers, config, tools, and runtime.", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)),
			docActions(),
		).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)))
		if docChecks != nil && len(docChecks.GetChecks()) > 0 {
			areaTitles := make(map[string]string, len(docChecks.GetAreas()))
			var areaOrder []string
			for _, a := range docChecks.GetAreas() {
				aid := a.GetId()
				areaTitles[aid] = cmp.Or(state.CleanText(a.GetTitle()), humanLabel(aid))
				areaOrder = append(areaOrder, aid)
			}
			byArea := make(map[string][]string)
			for _, chk := range docChecks.GetChecks() {
				aname := cmp.Or(chk.GetArea(), "general")
				if _, ok := areaTitles[aname]; !ok {
					areaTitles[aname] = humanLabel(aname)
					areaOrder = append(areaOrder, aname)
				}
				byArea[aname] = append(byArea[aname], cmp.Or(state.CleanText(chk.GetTitle()), chk.GetName()))
			}
			var previewRows []m.Node
			previewHdr := fmt.Sprintf("Scheduled Checks (%d)", len(docChecks.GetChecks()))
			previewRows = append(previewRows, microLabel(th, previewHdr))
			for idx, aname := range areaOrder {
				names := byArea[aname]
				if len(names) == 0 {
					continue
				}
				line := fmt.Sprintf("%s: %s", areaTitles[aname], strings.Join(names, ", "))
				scheduledAreaRows = append(scheduledAreaRows, line)
				previewRows = append(previewRows, m.RichText(m.Props{
					Key:   fmt.Sprintf("chk-area-%d", idx),
					Style: m.NewStyle().WPct(100).WrapMode(m.WrapWord),
				},
					m.S(areaTitles[aname]+": ", m.NewStyle().FGColor(th.FGHighlight).Bold()),
					m.S(strings.Join(names, ", "), m.NewStyle().FGColor(th.FGSecondary)),
				))
			}
			if len(previewRows) > 1 {
				docNodes = append(docNodes, m.Divider(), m.VStack(previewRows...).Gap(0).Style(m.NewStyle().WPct(100)))
			}
		}
	}

	var docSummary m.Node
	if len(results) > 0 {
		parts := []string{pluralCount(len(results), "check", "checks")}
		if failCount > 0 {
			parts = append(parts, fmt.Sprintf("%d failed", failCount))
		}
		if warnCount > 0 {
			parts = append(parts, fmt.Sprintf("%d warn", warnCount))
		}
		if dismissedCount > 0 {
			parts = append(parts, fmt.Sprintf("%d dismissed", dismissedCount))
		}
		sumCol := th.FGSecondary
		if failCount > 0 {
			sumCol = th.Error
		} else if warnCount > 0 {
			sumCol = th.Warning
		}
		docSummary = m.Text(strings.Join(parts, " · "), m.NewStyle().FGColor(sumCol).MinW(0).Truncate())
	}

	// Build compact actionable cards for Background Service, Updates, and Backups.
	docWinW := win.W
	if docWinW <= 0 {
		docWinW = 180
	}
	docWinH := win.H
	if docWinH <= 0 {
		docWinH = 28
	}
	narrow := win.W > 0 && win.W < doctorNarrowBreakpoint
	narrowSingle := narrow && docWinH <= 34
	threeCol := !narrow && (win.W == 0 || win.W >= doctorWideCardBreak)

	daemonTagLbl, daemonTagCol := "Checking", th.FGSecondary
	daemonInstalled := false
	var daemonUnitName string
	var daemonWorking string
	var daemonBtns []m.Node
	var daemonDetail string
	if daemonErr != "" {
		daemonTagLbl, daemonTagCol = "Unavailable", th.Error
		daemonDetail = daemonErr
	} else if daemonRep != nil {
		daemonWorking = state.CleanText(daemonRep.GetWorking())
		u := daemonRep.GetUnit()
		daemonInstalled = u != nil && u.GetName() != ""
		managedBy := state.CleanText(daemonRep.GetManagedBy())
		switch {
		case daemonInstalled:
			daemonUnitName = u.GetName()
			st := cmp.Or(u.GetState(), daemonRep.GetRuntime().GetState(), "installed")
			daemonTagLbl = humanLabel(st)
			daemonRunning := strings.EqualFold(st, "active") || strings.EqualFold(st, "running")
			if daemonRunning {
				daemonTagCol = th.Success
			} else {
				daemonTagCol = th.Warning
			}
			var parts []string
			if managedBy != "" {
				parts = append(parts, "Managed by "+managedBy)
			} else if b := state.CleanText(daemonRep.GetBackend()); b != "" {
				parts = append(parts, "Manager: "+b)
			}
			parts = append(parts, u.GetName())
			if addr := state.CleanText(daemonRep.GetRuntime().GetAddress()); addr != "" {
				parts = append(parts, addr)
			}
			daemonDetail = strings.Join(parts, " · ")
			if daemonRunning {
				daemonBtns = append(daemonBtns,
					uiBtn("svc-restart", "Restart", m.ButtonText, m.RoleDefault, daemonBusy, func() {
						runDaemonStopOrRestart("restart", false)
					}),
					uiBtn("svc-stop", "Stop", m.ButtonText, m.RoleDanger, daemonBusy, func() {
						runDaemonStopOrRestart("stop", false)
					}),
				)
			} else {
				daemonBtns = append(daemonBtns,
					uiBtn("svc-start", "Start", m.ButtonFlat, m.RolePrimary, daemonBusy, func() {
						runDaemonAction("Start service", func(ctx context.Context, svc installv1connect.DaemonServiceClient) error {
							_, err := svc.Start(ctx, &installv1.StartRequest{})
							return err
						})
					}),
				)
			}
			if u.GetOwned() && managedBy == "" {
				daemonBtns = append(daemonBtns, uiBtn("svc-uninstall", "Uninstall", m.ButtonText, m.RoleDanger, daemonBusy, func() {
					setConfirmDaemonRemove(true)
				}))
			}
		case daemonRep.GetAvailable() && managedBy == "":
			daemonTagLbl, daemonTagCol = "Not installed", th.FGSecondary
			if b := state.CleanText(daemonRep.GetBackend()); b != "" {
				daemonDetail = "Manager: " + b
			} else {
				daemonDetail = "Service manager available"
			}
			installLbl := "Install Service"
			if threeCol {
				installLbl = "Install"
			}
			daemonBtns = append(daemonBtns, uiBtn("svc-install", installLbl, m.ButtonFlat, m.RolePrimary, daemonBusy, func() {
				runDaemonAction("Install service", func(ctx context.Context, svc installv1connect.DaemonServiceClient) error {
					_, err := svc.Install(ctx, &installv1.InstallRequest{Start: true})
					return err
				})
			}))
		default:
			if managedBy != "" {
				daemonTagLbl, daemonTagCol = "Managed", th.FGSecondary
				daemonDetail = "Managed by " + managedBy
			} else {
				daemonTagLbl, daemonTagCol = "Unavailable", th.FGSecondary
				daemonDetail = cmp.Or(state.CleanText(daemonRep.GetUnavailable()), state.CleanText(daemonRep.GetRefusal()), "No background service manager detected.")
			}
		}
	}

	updTagLbl, updTagCol := "Checking", th.FGSecondary
	updMeta := ""
	updMetaCompact := ""
	updCanApply := false
	var updNotices []struct {
		text string
		col  m.Color
	}
	if updErr != "" {
		updTagLbl, updTagCol = "Error", th.Error
		updMeta = updErr
		updMetaCompact = updErr
	} else if updStatus != nil {
		ver := cmp.Or(updStatus.GetBuild().GetShown(), updStatus.GetBuild().GetVersion(), "unknown")
		ch := cmp.Or(updStatus.GetChannel(), "default")
		updMeta = fmt.Sprintf("%s · %s", ver, ch)
		updMetaCompact = fmt.Sprintf("%s · %s", compactUpdateVersion(updStatus.GetBuild()), ch)
		off := updStatus.GetOffer()
		checked := off != nil && ((off.GetChecked() != nil && off.GetChecked().IsValid()) || off.GetNewer() || off.GetFailure() != "")
		switch {
		case !checked:
			updTagLbl, updTagCol = "Not checked", th.FGSecondary
		case off.GetFailure() != "":
			updTagLbl, updTagCol = "Check failed", th.Error
			updNotices = append(updNotices, struct {
				text string
				col  m.Color
			}{text: "Update check failed: " + state.CleanText(off.GetFailure()), col: th.Error})
		case off.GetNewer() && off.GetVersion() != "":
			updTagLbl, updTagCol = "Update "+off.GetVersion(), th.Warning
			updCanApply = updStatus.GetRefusal() == ""
		case off.GetNewer():
			updTagLbl, updTagCol = "Update available", th.Warning
			updCanApply = updStatus.GetRefusal() == ""
		default:
			updTagLbl, updTagCol = "Up to date", th.Success
		}
		if ref := state.CleanText(updStatus.GetRefusal()); ref != "" {
			updNotices = append(updNotices, struct {
				text string
				col  m.Color
			}{text: ref, col: th.Warning})
		}
		if owed := updStatus.GetOwed(); len(owed) > 0 {
			fails := updStatus.GetFailures()
			var parts []string
			for _, item := range owed {
				if ferr := state.CleanText(fails[item]); ferr != "" {
					parts = append(parts, item+" ("+ferr+")")
				} else {
					parts = append(parts, item)
				}
			}
			updNotices = append(updNotices, struct {
				text string
				col  m.Color
			}{text: "Pending update tasks: " + strings.Join(parts, ", "), col: th.Warning})
		}
		if stale := updStatus.GetStale(); len(stale) > 0 {
			updNotices = append(updNotices, struct {
				text string
				col  m.Color
			}{text: "Restart needed: " + strings.Join(stale, ", "), col: th.Warning})
		}
	}
	updBtns := []m.Node{
		uiBtnLoading("upd-check-btn", "Check", m.ButtonFlat, m.RolePrimary, updChecking || updApplying, updChecking, checkUpdates),
	}
	if updCanApply {
		updBtns = append(updBtns, uiBtnLoading("upd-apply-btn", "Apply", m.ButtonSolid, m.RoleWarning, updApplying || updChecking, updApplying, func() {
			applyUpdate(false)
		}))
	}

	archCnt := 0
	if archResp != nil {
		archCnt = len(archResp.GetArchives())
	}
	snapCnt := 0
	if snapResp != nil {
		snapCnt = len(snapResp.GetSnapshots())
	}
	backupCounts := fmt.Sprintf("%s · %s", pluralCount(archCnt, "archive", "archives"), pluralCount(snapCnt, "snapshot", "snapshots"))
	backupSched := ""
	if archResp != nil {
		backupSched = formatBackupSchedule(archResp.GetSchedule())
	}
	backupMeta := backupCounts
	if backupErr != "" {
		backupMeta = backupErr
	} else if backupSched != "" {
		backupMeta += " · " + backupSched
	}
	bkpTag := "Manual"
	if archResp != nil {
		bkpTag = formatBackupScheduleCompact(archResp.GetSchedule())
	}
	bkpTagCol := th.FGSecondary
	if backupErr != "" {
		bkpTag = "Error"
		bkpTagCol = th.Error
	}
	snapBtnLabel := "Take Snapshot"
	archBtnLabel := "Create Archive"
	if threeCol || (win.W > 0 && win.W < 125) {
		snapBtnLabel = "Snapshot"
		archBtnLabel = "Archive"
	}
	bkpBusyAny := snapBusy || bkpStreamBusy
	bkpActionBtns := []m.Node{
		uiBtnLoading("bkp-snap-btn", snapBtnLabel, m.ButtonFlat, m.RolePrimary, bkpBusyAny, snapBusy, takeSnapshot),
		uiBtnLoading("bkp-create-btn", archBtnLabel, m.ButtonFlat, m.RoleDefault, bkpBusyAny, bkpStreamBusy, createBackupArchive),
	}
	bkpBtns := slices.Clone(bkpActionBtns)
	if archCnt > 0 || snapCnt > 0 {
		listLbl := "Manage"
		if threeCol {
			listLbl = "List"
		}
		if backupsExpanded {
			listLbl = "Hide"
		}
		bkpBtns = append(bkpBtns, uiBtn("bkp-toggle-list", listLbl, m.ButtonText, m.RoleDefault, false, func() {
			setBackupsExpanded(!backupsExpanded)
		}))
	}

	statPaneW := docWinW
	if !narrow {
		statPaneW = docWinW - (docWinW*2)/5
	}
	statContentW := max(20, statPaneW-2*L.PaneX)
	statCardInnerW := max(16, statContentW-2*L.CardX-2)

	var statNodes []m.Node
	estTopCardsH := 0
	if threeCol {
		topCard3 := func(children ...m.Node) m.Node {
			return m.Box(m.Props{
				Style: m.NewStyle().WPct(100).HPct(100).Col().GapAll(0).
					WithBorder(m.BorderRounded).WithBorderColor(th.Border).
					PadXY(L.CardX, 0),
			}, children...)
		}
		daemonDetailCol := th.FGSecondary
		if daemonErr != "" {
			daemonDetailCol = th.Error
		}
		daemonTitle := "Service"
		daemonLine2 := cmp.Or(daemonDetail, "Checking service manager…")
		if daemonInstalled {
			daemonLine2 = cmp.Or(daemonDetail, "Installed")
		}
		daemonCard3 := topCard3(
			m.HStack(
				m.Text(daemonTitle, m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
				statusTag(th, daemonTagLbl, daemonTagCol),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
			m.Text(daemonLine2, m.NewStyle().FGColor(daemonDetailCol).Truncate()),
			m.HStack(daemonBtns...).Gap(0).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(L.GapInline, 0).WrapItems()),
		)
		updLine2Col := th.FGSecondary
		if updErr != "" {
			updLine2Col = th.Error
		}
		updCard3Rows := []m.Node{
			m.HStack(
				m.Text("Updates", m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
				statusTag(th, updTagLbl, updTagCol),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
			m.Text(cmp.Or(updMetaCompact, "Loading build info…"), m.NewStyle().FGColor(updLine2Col).Truncate()),
			m.HStack(updBtns...).Gap(0).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(L.GapInline, 0).WrapItems()),
		}
		if updApplyStatus != "" {
			updCard3Rows = append(updCard3Rows, m.Text(updApplyStatus, m.NewStyle().FGColor(th.Primary).Truncate()))
		}
		updCard3 := topCard3(updCard3Rows...)
		bkpLine2 := backupCounts
		bkpLine2Col := th.FGSecondary
		if backupErr != "" {
			bkpLine2 = backupErr
			bkpLine2Col = th.Error
		}
		bkpCard3Rows := []m.Node{
			m.HStack(
				m.Text("Backups", m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
				statusTag(th, bkpTag, bkpTagCol),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
			m.Text(bkpLine2, m.NewStyle().FGColor(bkpLine2Col).Truncate()),
			m.HStack(bkpBtns...).Gap(0).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(L.GapInline, 0).WrapItems()),
		}
		backupCard3 := topCard3(bkpCard3Rows...)
		statNodes = append(statNodes, m.HStack(
			m.Box(m.Props{Style: m.NewStyle().Flex(1).Basis(m.Cells(0)).MinW(0)}, daemonCard3),
			m.Box(m.Props{Style: m.NewStyle().Flex(1).Basis(m.Cells(0)).MinW(0)}, updCard3),
			m.Box(m.Props{Style: m.NewStyle().Flex(1).Basis(m.Cells(0)).MinW(0)}, backupCard3),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignStretch)))
		estTopCardsH = 5
		if len(daemonBtns) >= 3 || len(bkpBtns) >= 3 {
			estTopCardsH++
		}
		if updApplyStatus != "" {
			estTopCardsH++
		}
		if daemonWorking != "" {
			workLine := "Service busy: " + daemonWorking
			statNodes = append(statNodes, m.Text(workLine, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
			estTopCardsH += settingsWrappedLines(workLine, statContentW)
		}
		for _, un := range updNotices {
			statNodes = append(statNodes, m.Text(un.text, m.NewStyle().FGColor(un.col).WrapMode(m.WrapWord)))
			estTopCardsH += settingsWrappedLines(un.text, statContentW)
		}
	} else {
		daemonStackBtns := win.W > 0 && (win.W < 125 || statCardInnerW < 62)
		var daemonCardItems []m.Node
		if daemonStackBtns {
			daemonCardItems = append(daemonCardItems, m.HStack(
				m.Text("Background Service", m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
				statusTag(th, daemonTagLbl, daemonTagCol),
			).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
		} else {
			hdrParts := []m.Node{
				m.Text("Background Service", m.NewStyle().FGColor(th.FGHighlight).Bold().NoWrapText().Fixed()),
				statusTag(th, daemonTagLbl, daemonTagCol),
				m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0)}),
			}
			if len(daemonBtns) > 0 {
				hdrParts = append(hdrParts, m.HStack(daemonBtns...).Gap(L.GapInline).Style(m.NewStyle().Fixed().Align(m.AlignCenter)))
			}
			daemonCardItems = append(daemonCardItems, m.HStack(hdrParts...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
		}
		if daemonDetail != "" {
			detSt := m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)
			if daemonErr != "" {
				detSt = m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)
			}
			daemonCardItems = append(daemonCardItems, m.Text(daemonDetail, detSt))
		}
		if daemonWorking != "" {
			daemonCardItems = append(daemonCardItems, m.Text("Active work: "+daemonWorking, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
		}
		if daemonStackBtns && len(daemonBtns) > 0 {
			daemonCardItems = append(daemonCardItems, m.HStack(daemonBtns...).Gap(0).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(L.GapInline, 0).WrapItems()))
		}
		daemonCard := cardBox(L, th, true, daemonCardItems...)

		updMetaSt := m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)
		if updErr != "" {
			updMetaSt = m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)
		}
		updStackBtns := win.W > 0 && statCardInnerW < 58
		var updCardRows []m.Node
		if updStackBtns {
			updCardRows = append(updCardRows,
				m.HStack(
					m.Text("Updates", m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
					statusTag(th, updTagLbl, updTagCol),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				m.Text(cmp.Or(updMeta, "Loading build info…"), updMetaSt),
				m.HStack(updBtns...).Gap(0).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(L.GapInline, 0).WrapItems()),
			)
		} else {
			updCardRows = append(updCardRows,
				m.HStack(
					m.Text("Updates", m.NewStyle().FGColor(th.FGHighlight).Bold().NoWrapText().Fixed()),
					statusTag(th, updTagLbl, updTagCol),
					m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0)}),
					m.HStack(updBtns...).Gap(L.GapInline).Style(m.NewStyle().Fixed().Align(m.AlignCenter)),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				m.Text(cmp.Or(updMeta, "Loading build info…"), updMetaSt),
			)
		}
		for _, un := range updNotices {
			updCardRows = append(updCardRows, m.Text(un.text, m.NewStyle().FGColor(un.col).WrapMode(m.WrapWord)))
		}
		if updApplyStatus != "" {
			updCardRows = append(updCardRows, m.Text(updApplyStatus, m.NewStyle().FGColor(th.Primary).WrapMode(m.WrapWord)))
		}
		updCard := cardBox(L, th, true, updCardRows...)

		backupMetaSt := m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)
		if backupErr != "" {
			backupMetaSt = m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)
		}
		bkpStackBtns := win.W > 0 && statCardInnerW < 58
		var backupCardRows []m.Node
		if bkpStackBtns {
			backupCardRows = append(backupCardRows,
				m.HStack(
					m.Text("Backups", m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
					statusTag(th, bkpTag, bkpTagCol),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				m.Text(backupMeta, backupMetaSt),
				m.HStack(bkpBtns...).Gap(0).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(L.GapInline, 0).WrapItems()),
			)
		} else {
			backupCardRows = append(backupCardRows,
				m.HStack(
					m.Text("Backups", m.NewStyle().FGColor(th.FGHighlight).Bold().NoWrapText().Fixed()),
					statusTag(th, bkpTag, bkpTagCol),
					m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0)}),
					m.HStack(bkpBtns...).Gap(L.GapInline).Style(m.NewStyle().Fixed().Align(m.AlignCenter)),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				m.Text(backupMeta, backupMetaSt),
			)
		}
		backupCard := cardBox(L, th, true, backupCardRows...)
		statNodes = append(statNodes, daemonCard, updCard, backupCard)
		estTopCardsH = (2 + len(daemonCardItems)) + (2 + len(updCardRows)) + (2 + len(backupCardRows))
		if daemonDetail != "" {
			estTopCardsH += max(0, settingsWrappedLines(daemonDetail, statCardInnerW)-1)
		}
		if daemonWorking != "" {
			estTopCardsH += max(0, settingsWrappedLines("Active work: "+daemonWorking, statCardInnerW)-1)
		}
		for _, un := range updNotices {
			estTopCardsH += max(0, settingsWrappedLines(un.text, statCardInnerW)-1)
		}
	}

	if bkpStatus != "" && !backupsExpanded {
		statNodes = append(statNodes, m.Text(bkpStatus, m.NewStyle().FGColor(th.Primary).WrapMode(m.WrapWord)))
		estTopCardsH += settingsWrappedLines(bkpStatus, statContentW)
	}

	estBackupsListH := 0
	if backupsExpanded {
		var bRows []m.Node
		bRows = append(bRows, m.HStack(
			m.Text("Snapshots & Archives", m.NewStyle().FGColor(th.FGHighlight).Bold().Grow(1).MinW(0).Truncate()),
			uiBtn("bkp-list-close", "Hide", m.ButtonFlat, m.RoleDefault, false, func() { setBackupsExpanded(false) }),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
		if bkpStatus != "" {
			bRows = append(bRows, m.Text(bkpStatus, m.NewStyle().FGColor(th.Primary).WrapMode(m.WrapWord)))
			estBackupsListH += max(0, settingsWrappedLines(bkpStatus, statCardInnerW)-1)
		}
		snaps := snapResp.GetSnapshots()
		if len(snaps) > 0 {
			bRows = append(bRows, m.Text(fmt.Sprintf("Snapshots (%d)", len(snaps)), m.NewStyle().FGColor(th.FGSecondary).Bold().NoWrapText().PadTRBL(1, 0, 0, 0)))
			estBackupsListH++
			limit := min(len(snaps), 10)
			for i := 0; i < limit; i++ {
				sn := snaps[i]
				snID := sn.GetId()
				meta := []string{snID}
				if lbl := state.CleanText(sn.GetLabel()); lbl != "" {
					meta = append(meta, lbl)
				}
				if ts := sn.GetMade(); ts != nil && ts.IsValid() {
					meta = append(meta, ts.AsTime().Local().Format("2006-01-02 15:04"))
				}
				if rsn := state.CleanText(sn.GetReason()); rsn != "" {
					meta = append(meta, rsn)
				}
				rowLabel := strings.Join(meta, " · ")
				bRows = append(bRows, m.HStack(
					m.Text(rowLabel, m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).Truncate()),
					uiBtn(fmt.Sprintf("bkp-rest-sn-%d", i), "Restore", m.ButtonFlat, m.RoleWarning, bkpBusyAny, func() {
						setPendingRestore(&pendingBackupRestore{
							kind:   "snapshot",
							target: snID,
							label:  "snapshot " + snID,
						})
					}),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("sn-"+snID))
			}
			if len(snaps) > limit {
				bRows = append(bRows, m.Text(fmt.Sprintf("Showing %d of %d", limit, len(snaps)), m.NewStyle().FGColor(th.FGSecondary).Italic()))
			}
		}
		archs := archResp.GetArchives()
		if len(archs) > 0 {
			bRows = append(bRows, m.Text(fmt.Sprintf("Archives (%d)", len(archs)), m.NewStyle().FGColor(th.FGSecondary).Bold().NoWrapText().PadTRBL(1, 0, 0, 0)))
			estBackupsListH++
			limit := min(len(archs), 10)
			for i := 0; i < limit; i++ {
				ar := archs[i]
				arPath := ar.GetPath()
				arName := cmp.Or(state.CleanText(ar.GetName()), arPath)
				meta := []string{arName}
				if sz := sysFormatBytes(ar.GetSize()); sz != "" {
					meta = append(meta, sz)
				}
				if ts := ar.GetMade(); ts != nil && ts.IsValid() {
					meta = append(meta, ts.AsTime().Local().Format("2006-01-02 15:04"))
				}
				if sg := state.CleanText(ar.GetSigner()); sg != "" && sg != "own" {
					meta = append(meta, sg)
				}
				rowLabel := strings.Join(meta, " · ")
				bRows = append(bRows, m.HStack(
					m.Text(rowLabel, m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).Truncate()),
					uiBtn(fmt.Sprintf("bkp-rest-ar-%d", i), "Restore", m.ButtonFlat, m.RoleWarning, bkpBusyAny, func() {
						setPendingRestore(&pendingBackupRestore{
							kind:   "archive",
							target: arPath,
							label:  "archive " + arName,
						})
					}),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)).Key("ar-"+arName))
			}
			if len(archs) > limit {
				bRows = append(bRows, m.Text(fmt.Sprintf("Showing %d of %d", limit, len(archs)), m.NewStyle().FGColor(th.FGSecondary).Italic()))
			}
		}
		if len(snaps) == 0 && len(archs) == 0 {
			bRows = append(bRows, m.Text("No snapshots or archives recorded yet.", m.NewStyle().FGColor(th.FGSecondary)))
		}
		estBackupsListH += 2 + len(bRows)
		statNodes = append(statNodes, cardBox(L, th, true, bRows...))
	}

	if statErr != "" {
		statNodes = append(statNodes, m.Text("Failed to load status: "+statErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
	}
	if statLoading && statusRep == nil {
		statNodes = append(statNodes, m.Spinner(m.SpinnerProps{Label: "Loading status…"}))
	} else if !statLoading && statErr == "" && (statusRep == nil || len(statusRep.GetSections()) == 0) {
		statNodes = append(statNodes, m.Text("No status report available.", m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
	}

	statusMarkColor := func(mk statusv1.Mark) m.Color {
		switch mk {
		case statusv1.Mark_MARK_GOOD:
			return th.Success
		case statusv1.Mark_MARK_OFF:
			return th.FGSecondary
		case statusv1.Mark_MARK_WARN:
			return th.Warning
		case statusv1.Mark_MARK_BAD:
			return th.Error
		default:
			return th.FG
		}
	}

	estStatusSectionsH := 0
	if statusRep != nil {
		if left := state.CleanText(statusRep.GetLeft()); left != "" {
			statNodes = append(statNodes, m.Text(left, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
			estStatusSectionsH += settingsWrappedLines(left, statContentW)
		}
		valAvailW := max(12, statCardInnerW-L.StatusLabelW-L.GapInline)
		var appendStatusRows func(dst *[]m.Node, secLines *int, secTitle string, rows []*statusv1.Row, depth int, keyPrefix string)
		appendStatusRows = func(dst *[]m.Node, secLines *int, secTitle string, rows []*statusv1.Row, depth int, keyPrefix string) {
			indent := strings.Repeat("  ", depth)
			noteIndent := 2 + depth*2
			if statCardInnerW >= 56 {
				noteIndent = L.StatusLabelW + L.GapInline + depth*2
			}
			noteAvailW := max(12, statCardInnerW-noteIndent)
			for j, row := range rows {
				lbl := state.CleanText(row.GetLabel())
				if depth == 0 && strings.EqualFold(secTitle, "Server") && strings.EqualFold(lbl, "Server") {
					lbl = "Runtime"
				}
				val, valSetupArg := extractSetupSlashHint(condenseStatusValue(row.GetValue()))
				valCol := statusMarkColor(row.GetMark())
				rowKey := fmt.Sprintf("%s-%d", keyPrefix, j)
				rowItems := []m.Node{
					m.Text(indent+lbl, m.NewStyle().W(L.StatusLabelW).Fixed().FGColor(th.FGSecondary).Truncate()),
					m.Text(val, m.NewStyle().FGColor(valCol).Grow(1).MinW(0).WrapMode(m.WrapWord)),
				}
				if valSetupArg != "" {
					setupTarget := valSetupArg
					btnLbl := "Open Setup"
					if setupTarget == "model" && p.openProviders != nil && p.onTab == nil {
						btnLbl = "Open Providers"
					}
					rowItems = append(rowItems, uiBtn("stat-setup-"+rowKey, btnLbl, m.ButtonFlat, m.RolePrimary, false, func() {
						if p.onTab != nil {
							p.onTab("setup")
						} else if setupTarget == "model" && p.openProviders != nil {
							p.openProviders()
						}
					}))
				}
				*dst = append(*dst, m.HStack(rowItems...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).MinW(0).Align(m.AlignStart)).Key(rowKey))
				*secLines += max(1, settingsWrappedLines(val, valAvailW))
				for k, noteRaw := range row.GetNotes() {
					note, noteSetupArg := extractSetupSlashHint(strings.TrimRight(state.CleanText(noteRaw), "\n"))
					if note == "" && noteSetupArg == "" {
						continue
					}
					noteCol := th.FGSecondary
					if row.GetMark() == statusv1.Mark_MARK_WARN {
						noteCol = th.Warning
					} else if row.GetMark() == statusv1.Mark_MARK_BAD {
						noteCol = th.Error
					}
					noteKey := fmt.Sprintf("%s-n%d", rowKey, k)
					if noteSetupArg != "" {
						setupTarget := noteSetupArg
						btnLbl := "Open Setup"
						if setupTarget == "model" && p.openProviders != nil && p.onTab == nil {
							btnLbl = "Open Providers"
						}
						noteText := cmp.Or(note, "Configure a model in Setup.")
						*dst = append(*dst, m.Box(m.Props{
							Key:   noteKey,
							Style: m.NewStyle().WPct(100).PadTRBL(0, 0, 0, noteIndent),
						}, m.HStack(
							m.Text(noteText, m.NewStyle().FGColor(noteCol).Grow(1).MinW(0).WrapMode(m.WrapWord)),
							uiBtn("stat-setup-"+noteKey, btnLbl, m.ButtonFlat, m.RolePrimary, false, func() {
								if p.onTab != nil {
									p.onTab("setup")
								} else if setupTarget == "model" && p.openProviders != nil {
									p.openProviders()
								}
							}),
						).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignStart))))
						*secLines += max(1, settingsWrappedLines(noteText, max(12, noteAvailW-m.StringWidth(btnLbl)-4-L.GapInline)))
					} else {
						*dst = append(*dst, m.Box(m.Props{
							Key:   noteKey,
							Style: m.NewStyle().WPct(100).PadTRBL(0, 0, 0, noteIndent),
						}, m.Text(note, m.NewStyle().FGColor(noteCol).WrapMode(m.WrapWord))))
						*secLines += max(1, settingsWrappedLines(note, noteAvailW))
					}
				}
				if sub := row.GetRows(); len(sub) > 0 {
					appendStatusRows(dst, secLines, secTitle, sub, depth+1, rowKey+"-c")
				}
			}
		}
		for i, sec := range statusRep.GetSections() {
			secTitle := cleanStatusSectionTitle(sec.GetTitle())
			var rows []m.Node
			secLines := 0
			appendStatusRows(&rows, &secLines, secTitle, sec.GetRows(), 0, fmt.Sprintf("sr-%d", i))
			estStatusSectionsH += 2 + max(1, settingsWrappedLines(secTitle, statCardInnerW)) + secLines
			statNodes = append(statNodes, keyedNode(fmt.Sprintf("ss-%d", i), cardBox(L, th, true,
				m.Text(secTitle, m.NewStyle().FGColor(th.FGHighlight).Bold().WrapMode(m.WrapWord)),
				m.VStack(rows...).Gap(0).Style(m.NewStyle().WPct(100)),
			)))
		}
	}

	var docToolbar m.Node
	if !docEmpty {
		docToolbar = m.Box(m.Props{Style: m.NewStyle().WPct(100).Fixed().Col()},
			m.Box(m.Props{Style: m.NewStyle().WPct(100).Fixed().Row().Align(m.AlignCenter).PadXY(L.PaneX, max(1, L.PaneY))},
				docActions(),
			),
			m.Divider(),
		)
	}

	docAvailH := max(1, docWinH-8)
	statAvailH := max(1, docWinH-8)
	if narrow && !narrowSingle {
		docAvailH = max(1, (docWinH-11)/2)
		statAvailH = max(1, (docWinH-11)/2)
	}
	docPadY := max(1, L.PaneY)
	if docToolbar != nil {
		docAvailH = max(1, docAvailH-(2*docPadY+2))
	}
	docPaneW := docWinW
	if !narrow {
		docPaneW = (docWinW*2)/5 - 1
	}
	docContentW := max(16, docPaneW-2*L.PaneX)
	docCardContentW := max(16, docContentW-2*L.CardX-2)

	estDocH := 2*docPadY + max(0, len(docNodes)-1)*L.GapBlock
	if docEmpty {
		estDocH += settingsWrappedLines("Checks providers, config, tools, and runtime.", docContentW) + L.GapBlock + 1
		if len(scheduledAreaRows) > 0 {
			estDocH += 1 + 1 // divider + microLabel
			for _, line := range scheduledAreaRows {
				estDocH += max(1, settingsWrappedLines(line, docContentW))
			}
		}
	} else {
		if running {
			estDocH++
		}
		if docErr != "" {
			estDocH += settingsWrappedLines("Doctor error: "+docErr, docContentW)
		}
		for _, res := range results {
			findings := res.GetFindings()
			repairs := res.GetRepairs()
			if len(findings) == 0 && len(repairs) == 0 {
				continue
			}
			title := state.CleanText(cmp.Or(res.GetCheck().GetTitle(), res.GetCheck().GetName()))
			cardH := 2 + max(1, settingsWrappedLines(title, docCardContentW))
			for _, f := range findings {
				cardH += max(1, settingsWrappedLines("✓ "+state.CleanText(f.GetText()), max(12, docCardContentW-10)))
				if det := state.CleanText(f.GetDetail()); det != "" {
					cardH += max(1, settingsWrappedLines(det, max(10, docCardContentW-2)))
				}
				if fix := state.CleanText(f.GetFix()); fix != "" && !f.GetDismissed() {
					cardH += max(1, settingsWrappedLines("Fix: "+fix, max(10, docCardContentW-2)))
				}
			}
			for _, rep := range repairs {
				msg := cmp.Or(state.CleanText(rep.GetSaid()), state.CleanText(rep.GetError()), rep.GetRef())
				cardH += max(1, settingsWrappedLines("✓ Repaired: "+msg, docCardContentW))
			}
			estDocH += cardH
		}
	}
	docScrolls := estDocH > docAvailH

	estStatH := 2*docPadY + max(0, len(statNodes)-1)*L.GapBlock + estTopCardsH + estBackupsListH + estStatusSectionsH
	if statErr != "" {
		estStatH += settingsWrappedLines("Failed to load status: "+statErr, statContentW)
	}
	statScrolls := estStatH > statAvailH

	m.UseEffect(c, func() m.Cleanup {
		if appHandle.SetFocus != nil {
			appHandle.SetFocus("doc-run-btn")
		}
		return nil
	}, m.OnMount)

	var daemonRemoveModal m.Node
	if confirmDaemonRemove {
		rmFooter := m.HStack(
			uiBtn("svc-rm-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, func() { setConfirmDaemonRemove(false) }),
			uiBtn("svc-rm-confirm", "Uninstall", m.ButtonSolid, m.RoleDanger, false, func() {
				setConfirmDaemonRemove(false)
				runDaemonAction("Uninstall service", func(ctx context.Context, svc installv1connect.DaemonServiceClient) error {
					_, err := svc.Remove(ctx, &installv1.RemoveRequest{})
					return err
				})
			}),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifyEnd).BGColor(th.BG))
		unitDesc := cmp.Or(daemonUnitName, "the background service")
		daemonRemoveModal = uiModal(
			true,
			"Uninstall background service?",
			"",
			L.DialogFormW,
			win.W,
			win.H,
			rmFooter,
			func() { setConfirmDaemonRemove(false) },
			m.Text("This stops "+unitDesc+" and removes the service definition written by icebath.", m.NewStyle().FGColor(th.FG).BGColor(th.BG).WrapMode(m.WrapWord)),
		)
	}

	var daemonInterruptModal m.Node
	if daemonInterrupt != nil {
		pend := *daemonInterrupt
		confirmLbl := "Interrupt & Restart"
		if pend.action == "stop" {
			confirmLbl = "Interrupt & Stop"
		}
		intBody := []m.Node{
			m.Text(pend.reason, m.NewStyle().FGColor(th.Warning).BGColor(th.BG).WrapMode(m.WrapWord)),
		}
		if daemonWorking != "" && !strings.Contains(pend.reason, daemonWorking) {
			intBody = append(intBody, m.Text("Active work: "+daemonWorking, m.NewStyle().FGColor(th.FGSecondary).BGColor(th.BG).WrapMode(m.WrapWord)))
		}
		intFooter := m.HStack(
			uiBtn("svc-int-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, func() { setDaemonInterrupt(nil) }),
			uiBtn("svc-int-confirm", confirmLbl, m.ButtonSolid, m.RoleDanger, daemonBusy, func() {
				act := pend.action
				setDaemonInterrupt(nil)
				runDaemonStopOrRestart(act, true)
			}),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifyEnd).BGColor(th.BG))
		daemonInterruptModal = uiModal(
			true,
			pend.title+" while busy?",
			"",
			L.DialogFormW,
			win.W,
			win.H,
			intFooter,
			func() { setDaemonInterrupt(nil) },
			intBody...,
		)
	}

	var updConfirmModal m.Node
	if updConfirmQuestion != "" {
		qText := updConfirmQuestion
		updFooter := m.HStack(
			uiBtn("upd-confirm-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, func() { setUpdConfirmQuestion("") }),
			uiBtn("upd-confirm-yes", "Confirm & Apply", m.ButtonSolid, m.RoleWarning, false, func() {
				setUpdConfirmQuestion("")
				applyUpdate(true)
			}),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifyEnd).BGColor(th.BG))
		updConfirmModal = uiModal(
			true,
			"Confirm update",
			"",
			L.DialogFormW,
			win.W,
			win.H,
			updFooter,
			func() { setUpdConfirmQuestion("") },
			m.Text(qText, m.NewStyle().FGColor(th.FG).BGColor(th.BG).WrapMode(m.WrapWord)),
		)
	}

	var restoreModal m.Node
	if pendingRestore != nil {
		req := *pendingRestore
		bodyLines := []m.Node{
			m.Text("Restore "+req.label+" into this installation? A safety snapshot of overwritten files will be taken first.", m.NewStyle().FGColor(th.FG).BGColor(th.BG).WrapMode(m.WrapWord)),
		}
		confirmLbl := "Restore"
		if req.untrusted {
			warnMsg := "This backup is unsigned or signed by an untrusted key."
			if req.key != "" {
				warnMsg += " Key: " + req.key
			}
			bodyLines = append(bodyLines, m.Text(warnMsg, m.NewStyle().FGColor(th.Warning).BGColor(th.BG).WrapMode(m.WrapWord)))
			confirmLbl = "Trust & Restore"
		}
		if req.windows > 0 {
			bodyLines = append(bodyLines, m.Text(fmt.Sprintf("%s currently hold affected profiles open.", pluralCount(int(req.windows), "other window", "other windows")), m.NewStyle().FGColor(th.Warning).BGColor(th.BG).WrapMode(m.WrapWord)))
			confirmLbl = "Restore Anyway"
		}
		restFooter := m.HStack(
			uiBtn("bkp-rest-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, func() { setPendingRestore(nil) }),
			uiBtn("bkp-rest-confirm", confirmLbl, m.ButtonSolid, m.RoleWarning, false, func() {
				next := req
				if req.untrusted {
					next.trust = true
					next.untrusted = false
					next.key = ""
				}
				if req.windows > 0 {
					next.others = true
					next.windows = 0
				}
				setPendingRestore(nil)
				runBackupRestore(next)
			}),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifyEnd).BGColor(th.BG))
		restoreModal = uiModal(
			true,
			"Restore "+req.label+"?",
			"",
			L.DialogFormW,
			win.W,
			win.H,
			restFooter,
			func() { setPendingRestore(nil) },
			bodyLines...,
		)
	}

	docScroll := m.ScrollView(m.ScrollViewProps{
		ID:        "doc-scroll",
		Focusable: docScrolls,
		Style:     m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
	}, m.VStack(docNodes...).Gap(L.GapBlock).Style(cardScrollPad(L, docScrolls)))

	statScroll := m.ScrollView(m.ScrollViewProps{
		ID:        "stat-scroll",
		Focusable: statScrolls,
		Style:     m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
	}, m.VStack(statNodes...).Gap(L.GapBlock).Style(cardScrollPad(L, statScrolls)))

	buildDoctorPane := func(st m.Style) m.Node {
		parts := []m.Node{
			paneHeader(L, th, paneTitleText(th, "Doctor"), docSummary),
		}
		if docToolbar != nil {
			parts = append(parts, docToolbar)
		}
		parts = append(parts, docScroll)
		return m.Box(m.Props{Style: st}, parts...)
	}

	buildStatusPane := func(st m.Style) m.Node {
		return m.Box(m.Props{Style: st},
			paneHeader(L, th, paneTitleText(th, "Status"), refreshBtn("doc-refresh", "Refresh", reloadAllStatus)),
			statScroll,
		)
	}

	var body m.Node
	if narrowSingle {
		switcher := m.HStack(
			segmentedChip("doc-pane-doctor", "Doctor", m.Color{}, narrowPane != "status", func() {
				setNarrowPane("doctor")
			}),
			segmentedChip("doc-pane-status", "Status", m.Color{}, narrowPane == "status", func() {
				setNarrowPane("status")
			}),
		).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).MinW(0).Clip())
		if narrowPane == "status" {
			body = m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Col().Clip()},
				paneHeader(L, th, switcher, refreshBtn("doc-refresh", "Refresh", reloadAllStatus)),
				statScroll,
			)
		} else {
			parts := []m.Node{paneHeader(L, th, switcher, docSummary)}
			if docToolbar != nil {
				parts = append(parts, docToolbar)
			}
			parts = append(parts, docScroll)
			body = m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Col().Clip()}, parts...)
		}
	} else if narrow {
		leftCol := buildDoctorPane(m.NewStyle().WPct(100).Flex(1).MinH(0).Col())
		rightCol := buildStatusPane(m.NewStyle().WPct(100).Flex(1).MinH(0).Col())
		body = m.VStack(leftCol, m.Divider(), rightCol).Gap(0).Style(m.NewStyle().WPct(100).HPct(100).Clip())
	} else {
		leftCol := buildDoctorPane(m.NewStyle().Flex(2).MinW(0).HPct(100).Col().WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border))
		rightCol := buildStatusPane(m.NewStyle().Flex(3).MinW(0).HPct(100).Col())
		body = m.HStack(leftCol, rightCol).Style(m.NewStyle().WPct(100).HPct(100).Clip())
	}

	return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100)}, body, daemonRemoveModal, daemonInterruptModal, updConfirmModal, restoreModal)
})

// 5. Profiles, Remote Server & Peers (ProfileService, RemoteService, PeersService)
var sysProfilesComp = m.Component(func(c *m.Ctx, p sysSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	L := p.layout

	// Profiles state.
	profiles, setProfiles := m.UseState(c, []*profilev1.Profile(nil))
	newName, setNewName := m.UseState(c, "")
	renaming, setRenaming := m.UseState(c, "")
	renameBuf, setRenameBuf := m.UseState(c, "")
	confirmDel, setConfirmDel := m.UseState(c, "")
	pendingRetry, setPendingRetry := m.UseState(c, (*pendingProfRetry)(nil))
	loading, setLoading := m.UseState(c, false)
	loadErr, setLoadErr := m.UseState(c, "")
	busy, setBusy := m.UseState(c, false)
	narrowPane, setNarrowPane := m.UseState(c, "profiles")

	// Remote Server state (RemoteService).
	remoteResp, setRemoteResp := m.UseState(c, (*remotev1.GetResponse)(nil))
	remoteErr, setRemoteErr := m.UseState(c, "")
	remoteEditing, setRemoteEditing := m.UseState(c, false)
	remoteAddrBuf, setRemoteAddrBuf := m.UseState(c, "")
	remotePassBuf, setRemotePassBuf := m.UseState(c, "")
	remoteBusy, setRemoteBusy := m.UseState(c, false)
	remoteCheckRes, setRemoteCheckRes := m.UseState(c, (*remotev1.CheckResponse)(nil))
	remoteChecking, setRemoteChecking := m.UseState(c, false)

	// Peers state (PeersService).
	peersResp, setPeersResp := m.UseState(c, (*peersv1.ListResponse)(nil))
	peersErr, setPeersErr := m.UseState(c, "")
	peersLoading, setPeersLoading := m.UseState(c, false)
	peerBusy, setPeerBusy := m.UseState(c, false)
	peerAdding, setPeerAdding := m.UseState(c, false)
	peerEditing, setPeerEditing := m.UseState(c, "")
	peerNameBuf, setPeerNameBuf := m.UseState(c, "")
	peerURLBuf, setPeerURLBuf := m.UseState(c, "")
	peerKeyBuf, setPeerKeyBuf := m.UseState(c, "")
	peerProfileBuf, setPeerProfileBuf := m.UseState(c, "")
	peerNoteBuf, setPeerNoteBuf := m.UseState(c, "")
	confirmPeerDel, setConfirmPeerDel := m.UseState(c, (*peersv1.Peer)(nil))
	peerCheckName, setPeerCheckName := m.UseState(c, "")
	peerChecks, setPeerChecks := m.UseState(c, map[string]*peersv1.CheckResponse(nil))

	reloadProfiles := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setLoading(true)
		setLoadErr("")
		go func() {
			defer setLoading(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			r, err := profilev1connect.NewProfileServiceClient(cli.Conn()).List(ctx, &profilev1.ListRequest{})
			if err != nil {
				setLoadErr(state.ErrorMessage(err))
				return
			}
			if r != nil {
				setProfiles(r.GetProfiles())
			}
		}()
	}

	reloadRemote := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setRemoteErr("")
		go func() {
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			r, err := remotev1connect.NewRemoteServiceClient(cli.Conn()).Get(ctx, &remotev1.GetRequest{})
			if err != nil {
				setRemoteErr(state.ErrorMessage(err))
				return
			}
			setRemoteResp(r)
		}()
	}

	reloadPeers := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setPeersLoading(true)
		setPeersErr("")
		go func() {
			defer setPeersLoading(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			r, err := peersv1connect.NewPeersServiceClient(cli.Conn()).List(ctx, &peersv1.ListRequest{})
			if err != nil {
				setPeersErr(state.ErrorMessage(err))
				return
			}
			setPeersResp(r)
		}()
	}

	reloadRight := func() {
		reloadRemote()
		reloadPeers()
	}

	m.UseEffect(c, func() m.Cleanup {
		setPeerChecks(nil)
		setPeerCheckName("")
		setRemoteCheckRes(nil)
		setRenaming("")
		setRenameBuf("")
		setConfirmDel("")
		setPendingRetry(nil)
		setRemoteEditing(false)
		setRemotePassBuf("")
		setPeerEditing("")
		setPeerNameBuf("")
		setPeerURLBuf("")
		setPeerKeyBuf("")
		setPeerProfileBuf("")
		setPeerNoteBuf("")
		setPeerAdding(false)
		setConfirmPeerDel(nil)
		reloadProfiles()
		reloadRight()
		return nil
	}, p.linkRev, p.profile)

	m.UseEffect(c, func() m.Cleanup {
		if appHandle.SetFocus != nil {
			appHandle.SetFocus("prof-create-input")
		}
		return nil
	}, m.OnMount)

	runProf := func(title, okMsg string, fn func(context.Context, profilev1connect.ProfileServiceClient) error) {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		setBusy(true)
		go func() {
			defer setBusy(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			if err := fn(ctx, profilev1connect.NewProfileServiceClient(cli.Conn())); err != nil {
				p.app.Notify("error", title, state.ErrorMessage(err))
				return
			}
			if okMsg != "" {
				p.app.Notify("success", title, okMsg)
			}
			reloadProfiles()
		}()
	}

	trimmedNew := strings.TrimSpace(newName)
	createProfile := func(v string) {
		n := strings.TrimSpace(v)
		if n == "" || busy {
			return
		}
		runProf("Profile", "Created "+n+".", func(ctx context.Context, svc profilev1connect.ProfileServiceClient) error {
			_, err := svc.Create(ctx, &profilev1.CreateRequest{Name: n})
			if err == nil {
				setNewName("")
			}
			return err
		})
	}

	doRenameProfile := func(oldName, target string, others bool) {
		cli := p.app.Client()
		if cli == nil || busy || oldName == "" || target == "" {
			return
		}
		setBusy(true)
		go func() {
			defer setBusy(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			resp, err := profilev1connect.NewProfileServiceClient(cli.Conn()).Rename(ctx, &profilev1.RenameRequest{
				Old:    oldName,
				New:    target,
				Others: others,
			})
			if err != nil {
				p.app.Notify("error", "Rename", state.ErrorMessage(err))
				return
			}
			if resp != nil && resp.GetWindows() > 0 && !others {
				setPendingRetry(&pendingProfRetry{
					kind:    "rename",
					oldName: oldName,
					newName: target,
					windows: resp.GetWindows(),
				})
				return
			}
			setRenaming("")
			if resp != nil && len(resp.GetFailed()) > 0 {
				p.app.Notify("warning", "Rename", "Renamed to "+cmp.Or(resp.GetName(), target)+", with unfinished cleanup: "+strings.Join(resp.GetFailed(), "; "))
			} else {
				finalName := target
				if resp != nil && resp.GetName() != "" {
					finalName = resp.GetName()
				}
				p.app.Notify("success", "Rename", "Renamed to "+finalName+".")
			}
			reloadProfiles()
		}()
	}

	doDeleteProfile := func(target string, others bool) {
		cli := p.app.Client()
		if cli == nil || busy || target == "" {
			return
		}
		setBusy(true)
		go func() {
			defer setBusy(false)
			ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
			defer cancel()
			resp, err := profilev1connect.NewProfileServiceClient(cli.Conn()).Delete(ctx, &profilev1.DeleteRequest{
				Name:   target,
				Others: others,
			})
			if err != nil {
				p.app.Notify("error", "Delete profile", state.ErrorMessage(err))
				return
			}
			if resp != nil && resp.GetWindows() > 0 && !others {
				setPendingRetry(&pendingProfRetry{
					kind:    "delete",
					oldName: target,
					windows: resp.GetWindows(),
				})
				return
			}
			if resp != nil && state.CleanText(resp.GetFailure()) != "" {
				p.app.Notify("error", "Delete profile", state.CleanText(resp.GetFailure()))
				reloadProfiles()
				return
			}
			if resp != nil && len(resp.GetFailed()) > 0 {
				p.app.Notify("warning", "Delete profile", "Deleted "+target+", with unfinished cleanup: "+strings.Join(resp.GetFailed(), "; "))
			} else {
				p.app.Notify("success", "Delete profile", "Deleted "+target+".")
			}
			reloadProfiles()
		}()
	}

	resetPeerForm := func(open bool) {
		setPeerEditing("")
		setPeerNameBuf("")
		setPeerURLBuf("")
		setPeerKeyBuf("")
		setPeerProfileBuf("")
		setPeerNoteBuf("")
		setPeerAdding(open)
	}

	openPeerEdit := func(pr *peersv1.Peer) {
		if pr == nil {
			return
		}
		setPeerEditing(pr.GetName())
		setPeerNameBuf(pr.GetName())
		setPeerURLBuf(pr.GetUrl())
		setPeerKeyBuf("")
		setPeerProfileBuf(pr.GetProfile())
		setPeerNoteBuf(pr.GetNote())
		setPeerAdding(true)
	}

	profWinH := win.H
	if profWinH <= 0 {
		profWinH = 28
	}
	profWinW := win.W
	if profWinW <= 0 {
		profWinW = 180
	}
	narrowSplit := win.W > 0 && win.W < profSplitBreakpoint
	narrowSingle := narrowSplit && profWinH <= 34
	profPaneW := profWinW
	if !narrowSplit {
		profPaneW = profWinW/2 - 1
	}
	profContentW := max(16, profPaneW-2*L.PaneX)
	narrowCard := win.W > 0 && profContentW < profCardInnerBreak
	narrowCreate := win.W > 0 && profContentW < 42
	rightPaneW := profWinW
	if !narrowSplit {
		rightPaneW = profWinW - profWinW/2
	}
	rightContentW := max(16, rightPaneW-2*L.PaneX)
	remStackActs := win.W > 0 && rightContentW < remCardInnerBreak
	peerFormTwoRows := narrowSplit || (win.W > 0 && rightContentW < 76)

	createDisabled := busy || trimmedNew == ""
	createVariant, createRole := m.ButtonSolid, m.RolePrimary
	if createDisabled {
		createVariant, createRole = m.ButtonFlat, m.RoleDefault
	}
	createInputStyle := formInputStyle(th).Grow(1).MinW(0)
	if narrowCreate {
		createInputStyle = formInputStyle(th).WPct(100)
	}
	createInput := m.Input(m.InputProps{
		ID:          "prof-create-input",
		Value:       &newName,
		Placeholder: "New profile name…",
		Rounded:     m.RadiusNone,
		OnChange:    setNewName,
		OnSubmit:    createProfile,
		Style:       createInputStyle,
	})
	createBtn := uiBtn("prof-create-btn", "Create Profile", createVariant, createRole, createDisabled, func() {
		createProfile(newName)
	})
	var createRow m.Node
	if narrowCreate {
		createRow = m.VStack(microLabel(th, "New Profile"), createInput, createBtn).Gap(0).Style(m.NewStyle().WPct(100))
	} else {
		createRow = m.VStack(
			microLabel(th, "New Profile"),
			m.HStack(createInput, createBtn).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
		).Gap(0).Style(m.NewStyle().WPct(100))
	}

	profAvailH := max(1, profWinH-8)
	if narrowSplit && !narrowSingle {
		profAvailH = max(1, (profWinH-11)/2)
	}
	profPadY := max(1, L.PaneY)
	estProfH := 2*profPadY + 3
	if narrowCreate {
		estProfH++
	}

	var profSectionRows []m.Node
	profSectionRows = append(profSectionRows, microLabel(th, "Profiles"))
	estProfH++
	if loadErr != "" {
		msg := "Failed to load profiles: " + loadErr
		profSectionRows = append(profSectionRows, m.Text(msg, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
		estProfH += settingsWrappedLines(msg, profContentW)
	}
	if loading && len(profiles) == 0 {
		profSectionRows = append(profSectionRows, m.Spinner(m.SpinnerProps{Label: "Loading profiles…"}))
		estProfH++
	} else if !loading && loadErr == "" && len(profiles) == 0 {
		profSectionRows = append(profSectionRows, m.Text("No profiles", m.NewStyle().FGColor(th.FGSecondary)))
		estProfH++
	}

	for idx, pr := range profiles {
		prof := pr
		name := prof.GetName()
		dispName := cmp.Or(prof.GetDisplayName(), name)
		unusable := state.CleanText(prof.GetUnusable())
		badges := []m.Node{
			m.Text(dispName, m.NewStyle().FGColor(th.FGHighlight).Bold().NoWrapText()),
		}
		if prof.GetActive() {
			badges = append(badges,
				m.Text("·", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
				statusTag(th, "Active", th.Success),
			)
		}
		if prof.GetSticky() {
			badges = append(badges,
				m.Text("·", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
				statusTag(th, "Startup", th.FGSecondary),
			)
		}
		if unusable != "" {
			badges = append(badges,
				m.Text("·", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
				statusTag(th, "Unusable", th.Error),
			)
		}

		var metaParts []string
		if prof.GetDefault() {
			metaParts = append(metaParts, "Built-in")
		}
		if prof.GetModel() != "" {
			if prov := state.CleanText(prof.GetProvider()); prov != "" {
				metaParts = append(metaParts, fmt.Sprintf("%s (%s)", prof.GetModel(), prov))
			} else {
				metaParts = append(metaParts, prof.GetModel())
			}
		} else {
			metaParts = append(metaParts, "No primary model")
		}
		if prof.GetSkills() > 0 {
			metaParts = append(metaParts, pluralCount(int(prof.GetSkills()), "skill", "skills"))
		}

		var acts []m.Node
		if !prof.GetActive() {
			acts = append(acts, uiBtn("prof-sw-"+name, "Switch", m.ButtonFlat, m.RolePrimary, busy || unusable != "", func() {
				p.app.SwitchProfile(name)
			}))
		}
		if !prof.GetSticky() {
			acts = append(acts, uiBtn("prof-open-"+name, "Startup", m.ButtonText, m.RoleDefault, busy || unusable != "", func() {
				runProf("Profile", "Startup profile set to "+name+".", func(ctx context.Context, svc profilev1connect.ProfileServiceClient) error {
					_, err := svc.SetOpening(ctx, &profilev1.SetOpeningRequest{Name: name})
					return err
				})
			}))
		}
		acts = append(acts, uiBtn("prof-ren-"+name, "Rename", m.ButtonFlat, m.RoleDefault, busy, func() {
			setRenaming(name)
			setRenameBuf(dispName)
		}))
		if !prof.GetDefault() && !prof.GetActive() {
			acts = append(acts, uiBtn("prof-del-"+name, "Delete", m.ButtonText, m.RoleDanger, busy, func() {
				setConfirmDel(name)
			}))
		}

		summaryStack := m.VStack(
			m.HStack(badges...).Gap(0).Style(m.NewStyle().Align(m.AlignCenter).GapXY(1, 0).WrapItems()),
			m.Text(strings.Join(metaParts, " · "), m.NewStyle().FGColor(th.FGSecondary).Truncate()),
		).Gap(0)
		var headerRow m.Node
		rowH := 2
		if narrowCard {
			rowH = 3 + L.GapBlock
			headerRow = m.VStack(
				summaryStack.Style(m.NewStyle().WPct(100)),
				m.HStack(acts...).Gap(0).Style(m.NewStyle().Align(m.AlignCenter).GapXY(L.GapInline, 0).WrapItems()),
			).Gap(L.GapBlock).Style(m.NewStyle().WPct(100))
		} else {
			headerRow = m.HStack(
				summaryStack.Style(m.NewStyle().Grow(1).MinW(0)),
				m.HStack(acts...).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed()),
			).Gap(L.GapCol).Style(m.NewStyle().WPct(100).Align(m.AlignCenter))
		}
		itemRows := []m.Node{headerRow}
		if unusable != "" {
			itemRows = append(itemRows, m.Text(unusable, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
			rowH += settingsWrappedLines(unusable, profContentW)
		}
		if desc := state.CleanText(prof.GetDescription()); desc != "" {
			itemRows = append(itemRows, m.Text(desc, m.NewStyle().FGColor(th.FGSecondary).WrapMode(m.WrapWord)))
			rowH += settingsWrappedLines(desc, profContentW)
		}
		if renaming == name {
			saveRename := func(v string) {
				target := strings.TrimSpace(v)
				if target == "" || busy {
					return
				}
				doRenameProfile(name, target, false)
			}
			saveDisabled := busy || strings.TrimSpace(renameBuf) == ""
			saveVariant, saveRole := m.ButtonSolid, m.RolePrimary
			if saveDisabled {
				saveVariant, saveRole = m.ButtonFlat, m.RoleDefault
			}
			renInputStyle := formInputStyle(th).Grow(1).MinW(0)
			if narrowCard {
				renInputStyle = formInputStyle(th).WPct(100)
			}
			renInput := m.Input(m.InputProps{
				ID: "ren-" + name, Value: &renameBuf, AutoFocus: true, Rounded: m.RadiusNone,
				OnChange: setRenameBuf, OnSubmit: saveRename,
				OnKeyDown: func(ev *m.KeyEvent) {
					if ev.Key == m.KeyEscape && ev.Mod == m.ModNone {
						ev.StopPropagation()
						ev.PreventDefault()
						setRenaming("")
					}
				},
				Style: renInputStyle,
			})
			renSaveBtn := uiBtn("ren-save-"+name, "Save", saveVariant, saveRole, saveDisabled, func() { saveRename(renameBuf) })
			renCancelBtn := uiBtn("ren-cancel-"+name, "Cancel", m.ButtonText, m.RoleDefault, false, func() { setRenaming("") })
			if narrowCard {
				itemRows = append(itemRows, m.VStack(
					renInput,
					m.HStack(renSaveBtn, renCancelBtn).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter)),
				).Gap(L.GapBlock).Style(m.NewStyle().WPct(100)))
				rowH += 2 + L.GapBlock
			} else {
				itemRows = append(itemRows, m.HStack(renInput, renSaveBtn, renCancelBtn).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
				rowH++
			}
		}

		if idx > 0 {
			profSectionRows = append(profSectionRows, m.Box(m.Props{Style: m.NewStyle().WPct(100).PadXY(0, 1)}, m.Divider()).Key("prof-div-"+name))
			estProfH += 3
		}
		estProfH += rowH
		profSectionRows = append(profSectionRows, keyedNode("prof-card-"+name, m.VStack(itemRows...).Gap(0).Style(m.NewStyle().WPct(100))))
	}
	profNodes := []m.Node{
		createRow,
		m.Divider(),
		m.VStack(profSectionRows...).Gap(0).Style(m.NewStyle().WPct(100)),
	}
	estProfH += max(0, len(profNodes)-1) * L.GapBlock
	profScrolls := estProfH > profAvailH

	// Build Right Column: hairline-separated Server and Peers sections.
	hasRemote := remoteResp != nil && strings.TrimSpace(cmp.Or(remoteResp.GetShown(), remoteResp.GetAddress())) != ""
	trimmedRemAddr := strings.TrimSpace(remoteAddrBuf)
	canCheckRemote := hasRemote || (remoteEditing && trimmedRemAddr != "")
	var remActs []m.Node
	if canCheckRemote {
		remActs = append(remActs, uiBtnLoading("rem-check", "Check", m.ButtonText, m.RoleDefault, remoteChecking, remoteChecking, func() {
			cli := p.app.Client()
			if cli == nil || remoteChecking {
				return
			}
			req := &remotev1.CheckRequest{}
			if remoteEditing && trimmedRemAddr != "" {
				req.Address = trimmedRemAddr
				req.Password = remotePassBuf
			}
			setRemoteChecking(true)
			setRemoteCheckRes(nil)
			go func() {
				defer setRemoteChecking(false)
				ctx, cancel := context.WithTimeout(p.app.Context(), 18*time.Second)
				defer cancel()
				r, err := remotev1connect.NewRemoteServiceClient(cli.Conn()).Check(ctx, req)
				if err != nil {
					p.app.Notify("error", "Remote Server", state.ErrorMessage(err))
					return
				}
				setRemoteCheckRes(r)
			}()
		}))
	}
	remEditLabel := "Configure"
	remEditVariant := m.ButtonFlat
	if remoteEditing {
		remEditLabel = "Cancel"
		remEditVariant = m.ButtonText
	}
	remActs = append(remActs, uiBtn("rem-edit", remEditLabel, remEditVariant, m.RoleDefault, remoteBusy, func() {
		if remoteEditing {
			setRemoteEditing(false)
			setRemoteCheckRes(nil)
		} else {
			if remoteResp != nil {
				setRemoteAddrBuf(cmp.Or(remoteResp.GetShown(), stripURLPassword(remoteResp.GetAddress())))
			}
			setRemotePassBuf("")
			setRemoteEditing(true)
		}
	}))
	if hasRemote {
		remActs = append(remActs, uiBtn("rem-clear", "Use Local", m.ButtonText, m.RoleWarning, remoteBusy, func() {
			cli := p.app.Client()
			if cli == nil || remoteBusy {
				return
			}
			setRemoteBusy(true)
			go func() {
				defer setRemoteBusy(false)
				ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
				defer cancel()
				if _, err := remotev1connect.NewRemoteServiceClient(cli.Conn()).Set(ctx, &remotev1.SetRequest{Clear: true}); err != nil {
					p.app.Notify("error", "Remote Server", state.ErrorMessage(err))
					return
				}
				setRemoteEditing(false)
				setRemoteCheckRes(nil)
				p.app.Notify("success", "Remote Server", "Switched back to local server.")
				reloadRemote()
			}()
		}))
	}

	var remRows []m.Node
	estRemH := 0
	if remStackActs {
		remRows = append(remRows,
			microLabel(th, "Server"),
			m.HStack(remActs...).Gap(0).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(L.GapInline, 0).WrapItems()),
		)
		estRemH += 2
	} else {
		remRows = append(remRows, m.HStack(
			m.Box(m.Props{Style: m.NewStyle().Grow(1).MinW(0).Clip()}, microLabel(th, "Server")),
			m.HStack(remActs...).Gap(L.GapInline).Style(m.NewStyle().Fixed().Align(m.AlignCenter)),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
		estRemH++
	}
	if remoteErr != "" {
		msg := "Failed to load remote config: " + remoteErr
		remRows = append(remRows, m.Text(msg, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
		estRemH += settingsWrappedLines(msg, rightContentW)
	} else if hasRemote {
		addrText := cmp.Or(state.CleanText(remoteResp.GetShown()), state.CleanText(stripURLPassword(remoteResp.GetAddress())))
		if remoteResp.GetHasPassword() {
			addrText += " · password saved"
		}
		remRows = append(remRows, m.HStack(
			statusDot(th, "●", "Remote", th.Primary, th.FGHighlight, m.Color{}),
			m.Text("·", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
			m.Text(addrText, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).WrapMode(m.WrapWord)),
		).Gap(1).Style(m.NewStyle().WPct(100).Align(m.AlignStart)))
		estRemH += settingsWrappedLines(addrText, max(12, rightContentW-12))
		if remoteResp.GetCleartext() {
			msg := "Warning: connection is unencrypted HTTP."
			remRows = append(remRows, m.Text(msg, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
			estRemH += settingsWrappedLines(msg, rightContentW)
		}
		if prob := state.CleanText(remoteResp.GetProblem()); prob != "" {
			remRows = append(remRows, m.Text(prob, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
			estRemH += settingsWrappedLines(prob, rightContentW)
		}
	} else if remoteResp != nil && state.CleanText(remoteResp.GetProblem()) != "" {
		prob := state.CleanText(remoteResp.GetProblem())
		remRows = append(remRows, m.HStack(
			statusDot(th, "●", "Error", th.Error, th.Error, m.Color{}),
			m.Text("·", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
			m.Text(prob, m.NewStyle().FGColor(th.Error).Grow(1).MinW(0).WrapMode(m.WrapWord)),
		).Gap(1).Style(m.NewStyle().WPct(100).Align(m.AlignStart)))
		estRemH += settingsWrappedLines(prob, max(12, rightContentW-10))
	} else {
		remRows = append(remRows, statusDot(th, "●", "Local", th.Success, th.FG, m.Color{}))
		estRemH++
	}
	if remoteCheckRes != nil {
		col := th.Success
		msg := "Remote server responded cleanly."
		if remoteCheckRes.GetRejected() {
			col = th.Error
			msg = cmp.Or(state.CleanText(remoteCheckRes.GetProblem()), "Authentication rejected.")
		} else if !remoteCheckRes.GetAnswers() {
			col = th.Error
			msg = cmp.Or(state.CleanText(remoteCheckRes.GetProblem()), "Server did not answer.")
		}
		remRows = append(remRows, m.Text(msg, m.NewStyle().FGColor(col).WrapMode(m.WrapWord)))
		estRemH += settingsWrappedLines(msg, rightContentW)
	}
	if remoteEditing {
		saveRemote := func() {
			addr := strings.TrimSpace(remoteAddrBuf)
			cli := p.app.Client()
			if cli == nil || remoteBusy || addr == "" {
				return
			}
			pass := remotePassBuf
			setRemoteBusy(true)
			go func() {
				defer setRemoteBusy(false)
				ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
				defer cancel()
				r, err := remotev1connect.NewRemoteServiceClient(cli.Conn()).Set(ctx, &remotev1.SetRequest{
					Address:  addr,
					Password: pass,
				})
				if err != nil {
					p.app.Notify("error", "Remote Server", state.ErrorMessage(err))
					return
				}
				setRemoteEditing(false)
				setRemotePassBuf("")
				note := "Saved remote server."
				if r != nil && r.GetNote() != "" {
					note = state.CleanText(r.GetNote())
				}
				p.app.Notify("success", "Remote Server", note)
				reloadRemote()
			}()
		}
		remCancelOnEsc := func(ev *m.KeyEvent) {
			if ev.Key == m.KeyEscape && ev.Mod == m.ModNone {
				ev.StopPropagation()
				ev.PreventDefault()
				setRemoteEditing(false)
				setRemoteCheckRes(nil)
			}
		}
		remAddrStyle := formInputStyle(th).Grow(1).MinW(12)
		remPassStyle := formInputStyle(th).W(20).Fixed()
		if peerFormTwoRows {
			remAddrStyle = formInputStyle(th).WPct(100)
			remPassStyle = formInputStyle(th).Grow(1).MinW(12)
		}
		remAddrIn := m.Input(m.InputProps{
			ID:          "rem-addr-in",
			Value:       &remoteAddrBuf,
			AutoFocus:   true,
			Placeholder: "https://host:port",
			Rounded:     m.RadiusNone,
			OnChange:    setRemoteAddrBuf,
			OnSubmit:    func(string) { saveRemote() },
			OnKeyDown:   remCancelOnEsc,
			Style:       remAddrStyle,
		})
		remPassIn := m.Input(m.InputProps{
			ID:          "rem-pass-in",
			Value:       &remotePassBuf,
			Password:    true,
			Placeholder: "Password (optional)",
			Rounded:     m.RadiusNone,
			OnChange:    setRemotePassBuf,
			OnSubmit:    func(string) { saveRemote() },
			OnKeyDown:   remCancelOnEsc,
			Style:       remPassStyle,
		})
		remSaveBtn := uiBtn("rem-save", "Save", m.ButtonSolid, m.RolePrimary, remoteBusy || strings.TrimSpace(remoteAddrBuf) == "", saveRemote)
		if peerFormTwoRows {
			remRows = append(remRows,
				m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)}, remAddrIn),
				m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)},
					m.HStack(remPassIn, remSaveBtn).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				),
			)
			estRemH += 4
		} else {
			remRows = append(remRows,
				m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)},
					m.HStack(remAddrIn, remPassIn, remSaveBtn).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				),
			)
			estRemH += 2
		}
	}

	peersList := []*peersv1.Peer(nil)
	reachedAt := ""
	if peersResp != nil {
		peersList = peersResp.GetPeers()
		reachedAt = state.CleanText(peersResp.GetReachedAt())
	}

	peersHdrTitle := "Peers"
	if len(peersList) > 0 {
		peersHdrTitle = fmt.Sprintf("Peers (%d)", len(peersList))
	}
	peersHdrLeft := []m.Node{
		m.Box(m.Props{Style: m.NewStyle().Fixed()}, microLabel(th, peersHdrTitle)),
	}
	if reachedAt != "" {
		peersHdrLeft = append(peersHdrLeft,
			m.Text("·", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
			m.Text(reachedAt, m.NewStyle().FGColor(th.FGSecondary).Grow(1).MinW(0).Truncate()),
		)
	}
	peersHdrRowItems := []m.Node{
		m.HStack(peersHdrLeft...).Gap(1).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip()),
	}
	if !peerAdding {
		peersHdrRowItems = append(peersHdrRowItems, uiBtn("peers-add-toggle", "Add Peer", m.ButtonFlat, m.RolePrimary, peerBusy, func() {
			resetPeerForm(true)
		}))
	}
	peersSectionRows := []m.Node{
		m.HStack(peersHdrRowItems...).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
	}
	estRightH := 2*profPadY + estRemH + 1 + 1

	if peerAdding {
		savePeer := func() {
			pname := strings.TrimSpace(peerNameBuf)
			purl := strings.TrimSpace(peerURLBuf)
			cli := p.app.Client()
			if cli == nil || peerBusy || pname == "" || purl == "" {
				return
			}
			pkey := peerKeyBuf
			pprof := strings.TrimSpace(peerProfileBuf)
			pnote := strings.TrimSpace(peerNoteBuf)
			wasEditing := peerEditing != ""
			setPeerBusy(true)
			go func() {
				defer setPeerBusy(false)
				ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
				defer cancel()
				if _, err := peersv1connect.NewPeersServiceClient(cli.Conn()).Save(ctx, &peersv1.SaveRequest{
					Peer: &peersv1.Peer{
						Name:    pname,
						Url:     purl,
						Profile: pprof,
						Note:    pnote,
					},
					Key: pkey,
				}); err != nil {
					p.app.Notify("error", "Peers", state.ErrorMessage(err))
					return
				}
				resetPeerForm(false)
				if wasEditing {
					p.app.Notify("success", "Peers", "Updated peer "+pname+".")
				} else {
					p.app.Notify("success", "Peers", "Saved peer "+pname+".")
				}
				reloadPeers()
			}()
		}
		peerCancelOnEsc := func(ev *m.KeyEvent) {
			if ev.Key == m.KeyEscape && ev.Mod == m.ModNone {
				ev.StopPropagation()
				ev.PreventDefault()
				resetPeerForm(false)
			}
		}
		editingPeer := peerEditing != ""
		peerNameIn := m.Input(m.InputProps{
			ID:          "peer-name-in",
			Value:       &peerNameBuf,
			AutoFocus:   !editingPeer,
			ReadOnly:    editingPeer,
			Placeholder: "Name",
			Rounded:     m.RadiusNone,
			OnChange:    setPeerNameBuf,
			OnSubmit: func(string) {
				if strings.TrimSpace(peerURLBuf) == "" && appHandle.SetFocus != nil {
					appHandle.SetFocus("peer-url-in")
					return
				}
				savePeer()
			},
			OnKeyDown: peerCancelOnEsc,
			Style:     formInputStyle(th).W(14).Fixed(),
		})
		peerURLIn := m.Input(m.InputProps{
			ID:          "peer-url-in",
			Value:       &peerURLBuf,
			AutoFocus:   editingPeer,
			Placeholder: "https://peer-host:port",
			Rounded:     m.RadiusNone,
			OnChange:    setPeerURLBuf,
			OnSubmit:    func(string) { savePeer() },
			OnKeyDown:   peerCancelOnEsc,
			Style:       formInputStyle(th).Grow(1).MinW(14),
		})
		keyPlaceholder := "API key"
		if editingPeer {
			keyPlaceholder = "API key (keep current)"
		}
		peerKeyIn := m.Input(m.InputProps{
			ID:          "peer-key-in",
			Value:       &peerKeyBuf,
			Password:    true,
			Placeholder: keyPlaceholder,
			Rounded:     m.RadiusNone,
			OnChange:    setPeerKeyBuf,
			OnSubmit:    func(string) { savePeer() },
			OnKeyDown:   peerCancelOnEsc,
			Style:       formInputStyle(th).Grow(1).MinW(12),
		})
		peerProfileIn := m.Input(m.InputProps{
			ID:          "peer-profile-in",
			Value:       &peerProfileBuf,
			Placeholder: "Remote profile (optional)",
			Rounded:     m.RadiusNone,
			OnChange:    setPeerProfileBuf,
			OnSubmit:    func(string) { savePeer() },
			OnKeyDown:   peerCancelOnEsc,
			Style:       formInputStyle(th).Grow(1).MinW(12),
		})
		peerNoteIn := m.Input(m.InputProps{
			ID:          "peer-note-in",
			Value:       &peerNoteBuf,
			Placeholder: "Note (optional)",
			Rounded:     m.RadiusNone,
			OnChange:    setPeerNoteBuf,
			OnSubmit:    func(string) { savePeer() },
			OnKeyDown:   peerCancelOnEsc,
			Style:       formInputStyle(th).Grow(1).MinW(12),
		})
		peerSaveBtn := uiBtn("peer-save-btn", "Save", m.ButtonSolid, m.RolePrimary, peerBusy || strings.TrimSpace(peerNameBuf) == "" || strings.TrimSpace(peerURLBuf) == "", savePeer)
		peerCancelBtn := uiBtn("peer-cancel-btn", "Cancel", m.ButtonText, m.RoleDefault, peerBusy, func() { resetPeerForm(false) })
		var formRows []m.Node
		if editingPeer {
			formRows = append(formRows, m.Text("Edit peer "+peerEditing, m.NewStyle().FGColor(th.FGHighlight).Bold().Truncate()))
		}
		if peerFormTwoRows {
			formRows = append(formRows,
				m.HStack(peerNameIn, peerURLIn).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				m.HStack(peerKeyIn, peerProfileIn).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				m.HStack(peerNoteIn, peerSaveBtn, peerCancelBtn).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
			)
		} else {
			formRows = append(formRows,
				m.HStack(peerNameIn, peerURLIn, peerKeyIn).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
				m.HStack(peerProfileIn, peerNoteIn, peerSaveBtn, peerCancelBtn).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
			)
		}
		peerFormH := 3 + len(formRows) + max(0, len(formRows)-1)*L.GapBlock
		estRightH += peerFormH
		peersSectionRows = append(peersSectionRows, m.Box(m.Props{Style: m.NewStyle().WPct(100).PadTRBL(1, 0, 0, 0)},
			cardBox(L, th, true, m.VStack(formRows...).Gap(L.GapBlock).Style(m.NewStyle().WPct(100))),
		))
	}

	if peersErr != "" {
		msg := "Failed to load peers: " + peersErr
		peersSectionRows = append(peersSectionRows, m.Text(msg, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
		estRightH += settingsWrappedLines(msg, rightContentW)
	} else if peersLoading && len(peersList) == 0 {
		peersSectionRows = append(peersSectionRows, m.Spinner(m.SpinnerProps{Label: "Loading peers…"}))
		estRightH++
	} else if len(peersList) == 0 {
		peersSectionRows = append(peersSectionRows, m.Text("No peers", m.NewStyle().FGColor(th.FGSecondary)))
		estRightH++
	} else {
		peerStackHdr := win.W > 0 && rightContentW < 64
		for idx, peer := range peersList {
			pr := peer
			pname := pr.GetName()
			keyLbl, keyCol := "No key", th.Warning
			if pr.GetKeyed() {
				keyLbl, keyCol = "Keyed", th.Success
			}
			checkingThis := peerCheckName == pname
			pActs := []m.Node{
				uiBtnLoading("peer-chk-"+pname, "Check", m.ButtonText, m.RoleDefault, peerCheckName != "", checkingThis, func() {
					cli := p.app.Client()
					if cli == nil {
						return
					}
					setPeerCheckName(pname)
					go func() {
						defer setPeerCheckName("")
						ctx, cancel := context.WithTimeout(p.app.Context(), 15*time.Second)
						defer cancel()
						r, err := peersv1connect.NewPeersServiceClient(cli.Conn()).Check(ctx, &peersv1.CheckRequest{Target: pname})
						if err != nil {
							p.app.Notify("error", pname, state.ErrorMessage(err))
							return
						}
						next := make(map[string]*peersv1.CheckResponse, len(peerChecks)+1)
						for k, v := range peerChecks {
							next[k] = v
						}
						next[pname] = r
						setPeerChecks(next)
					}()
				}),
				uiBtn("peer-edit-"+pname, "Edit", m.ButtonText, m.RoleDefault, peerBusy, func() {
					openPeerEdit(pr)
				}),
				uiBtn("peer-rm-"+pname, "Remove", m.ButtonText, m.RoleDanger, peerBusy, func() {
					setConfirmPeerDel(pr)
				}),
			}
			var pRows []m.Node
			peerRowH := 0
			if peerStackHdr {
				pRows = append(pRows,
					m.HStack(
						m.Text(pname, m.NewStyle().FGColor(th.FGHighlight).Bold().MinW(0).Truncate()),
						m.Text("·", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
						statusTag(th, keyLbl, keyCol),
					).Gap(1).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)),
					m.HStack(pActs...).Gap(0).Style(m.NewStyle().WPct(100).Align(m.AlignCenter).GapXY(L.GapInline, 0).WrapItems()),
				)
				peerRowH += 2
			} else {
				pRows = append(pRows, m.HStack(
					m.HStack(
						m.Text(pname, m.NewStyle().FGColor(th.FGHighlight).Bold().MinW(0).Truncate()),
						m.Text("·", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
						statusTag(th, keyLbl, keyCol),
					).Gap(1).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip()),
					m.HStack(pActs...).Gap(L.GapInline).Style(m.NewStyle().Fixed().Align(m.AlignCenter)),
				).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Align(m.AlignCenter)))
				peerRowH++
			}
			var meta []string
			if u := state.CleanText(pr.GetUrl()); u != "" {
				meta = append(meta, u)
			}
			if pr.GetProfile() != "" {
				meta = append(meta, "profile: "+pr.GetProfile())
			}
			if note := state.CleanText(pr.GetNote()); note != "" {
				meta = append(meta, note)
			}
			if len(meta) > 0 {
				pRows = append(pRows, m.Text(strings.Join(meta, " · "), m.NewStyle().FGColor(th.FGSecondary).Truncate()))
				peerRowH++
			}
			if needs := pr.GetNeeds(); len(needs) > 0 {
				needMsg := "Used by: " + strings.Join(needs, ", ")
				pRows = append(pRows, m.Text(needMsg, m.NewStyle().FGColor(th.Warning).WrapMode(m.WrapWord)))
				peerRowH += settingsWrappedLines(needMsg, rightContentW)
			}
			if cr, ok := peerChecks[pname]; ok && cr != nil {
				if cr.GetReached() {
					info := fmt.Sprintf("Reachable · %s · %dms", cmp.Or(cr.GetVersion(), "ok"), cr.GetTook())
					pRows = append(pRows, m.Text(info, m.NewStyle().FGColor(th.Success).Truncate()))
					peerRowH++
				} else {
					prob := cmp.Or(state.CleanText(cr.GetProblem()), "Unreachable")
					pRows = append(pRows, m.Text(prob, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)))
					peerRowH += settingsWrappedLines(prob, rightContentW)
				}
			}
			if idx > 0 {
				peersSectionRows = append(peersSectionRows, m.Box(m.Props{Style: m.NewStyle().WPct(100).PadXY(0, 1)}, m.Divider()).Key("peer-div-"+pname))
				estRightH += 3
			}
			estRightH += peerRowH
			peersSectionRows = append(peersSectionRows, keyedNode("peer-"+pname, m.VStack(pRows...).Gap(0).Style(m.NewStyle().WPct(100))))
		}
	}
	rightNodes := []m.Node{
		m.VStack(remRows...).Gap(0).Style(m.NewStyle().WPct(100)),
		m.Divider(),
		m.VStack(peersSectionRows...).Gap(0).Style(m.NewStyle().WPct(100)),
	}
	estRightH += max(0, len(rightNodes)-1) * L.GapBlock
	peersScrolls := estRightH > profAvailH

	var delModal m.Node
	if confirmDel != "" {
		target := confirmDel
		delFooter := m.HStack(
			uiBtn("prof-del-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, func() { setConfirmDel("") }),
			uiBtn("prof-del-confirm", "Delete", m.ButtonSolid, m.RoleDanger, false, func() {
				setConfirmDel("")
				doDeleteProfile(target, false)
			}),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifyEnd).BGColor(th.BG))
		delModal = uiModal(
			true,
			"Delete profile "+target+"?",
			"",
			L.DialogFormW,
			win.W,
			win.H,
			delFooter,
			func() { setConfirmDel("") },
			m.Text("This deletes the profile folder and its settings permanently.", m.NewStyle().FGColor(th.FG).BGColor(th.BG).WrapMode(m.WrapWord)),
		)
	}

	var retryModal m.Node
	if pendingRetry != nil {
		pr := *pendingRetry
		title := "Confirm profile action"
		bodyMsg := fmt.Sprintf("%s currently hold %s open.", pluralCount(int(pr.windows), "other window", "other windows"), pr.oldName)
		actionLbl := "Continue"
		actionRole := m.RoleWarning
		if pr.kind == "rename" {
			title = "Rename " + pr.oldName + " while open?"
			bodyMsg += " Confirm to move those windows to " + pr.newName + " and rename the profile."
			actionLbl = "Move Windows & Rename"
		} else {
			title = "Delete " + pr.oldName + " while open?"
			bodyMsg += " Confirm to move those windows to the default profile and delete " + pr.oldName + "."
			actionLbl = "Move Windows & Delete"
			actionRole = m.RoleDanger
		}
		retryFooter := m.HStack(
			uiBtn("prof-retry-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, func() { setPendingRetry(nil) }),
			uiBtn("prof-retry-confirm", actionLbl, m.ButtonSolid, actionRole, false, func() {
				setPendingRetry(nil)
				if pr.kind == "rename" {
					doRenameProfile(pr.oldName, pr.newName, true)
				} else {
					doDeleteProfile(pr.oldName, true)
				}
			}),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifyEnd).BGColor(th.BG))
		retryModal = uiModal(
			true,
			title,
			"",
			L.DialogFormW,
			win.W,
			win.H,
			retryFooter,
			func() { setPendingRetry(nil) },
			m.Text(bodyMsg, m.NewStyle().FGColor(th.FG).BGColor(th.BG).WrapMode(m.WrapWord)),
		)
	}

	var peerDelModal m.Node
	if confirmPeerDel != nil {
		pr := confirmPeerDel
		pname := pr.GetName()
		bodyNodes := []m.Node{
			m.Text("This removes peer "+pname+" and its stored API key from this profile.", m.NewStyle().FGColor(th.FG).BGColor(th.BG).WrapMode(m.WrapWord)),
		}
		if needs := pr.GetNeeds(); len(needs) > 0 {
			bodyNodes = append(bodyNodes, m.Text("Warning: still referenced by "+strings.Join(needs, ", ")+".", m.NewStyle().FGColor(th.Warning).BGColor(th.BG).WrapMode(m.WrapWord)))
		}
		peerDelFooter := m.HStack(
			uiBtn("peer-del-cancel", "Cancel", m.ButtonFlat, m.RoleDefault, false, func() { setConfirmPeerDel(nil) }),
			uiBtn("peer-del-confirm", "Remove", m.ButtonSolid, m.RoleDanger, false, func() {
				setConfirmPeerDel(nil)
				cli := p.app.Client()
				if cli == nil || peerBusy {
					return
				}
				setPeerBusy(true)
				go func() {
					defer setPeerBusy(false)
					ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
					defer cancel()
					if _, err := peersv1connect.NewPeersServiceClient(cli.Conn()).Remove(ctx, &peersv1.RemoveRequest{Name: pname}); err != nil {
						p.app.Notify("error", pname, state.ErrorMessage(err))
						return
					}
					if peerEditing == pname {
						resetPeerForm(false)
					}
					p.app.Notify("info", "Peers", "Removed peer "+pname+".")
					reloadPeers()
				}()
			}),
		).Gap(L.GapInline).Style(m.NewStyle().WPct(100).Justify(m.JustifyEnd).BGColor(th.BG))
		peerDelModal = uiModal(
			true,
			"Remove peer "+pname+"?",
			"",
			L.DialogFormW,
			win.W,
			win.H,
			peerDelFooter,
			func() { setConfirmPeerDel(nil) },
			bodyNodes...,
		)
	}

	profScroll := m.ScrollView(m.ScrollViewProps{
		ID:        "profiles-scroll",
		Focusable: profScrolls,
		Style:     m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
	}, m.VStack(profNodes...).Gap(L.GapBlock).Style(cardScrollPad(L, profScrolls)))

	peersScroll := m.ScrollView(m.ScrollViewProps{
		ID:        "peers-scroll",
		Focusable: peersScrolls,
		Style:     m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)),
	}, m.VStack(rightNodes...).Gap(L.GapBlock).Style(cardScrollPad(L, peersScrolls)))

	buildLeft := func(st m.Style) m.Node {
		return m.Box(m.Props{Style: st},
			paneHeader(L, th, paneTitleText(th, "Profiles"), refreshBtn("prof-refresh", "Refresh", reloadProfiles)),
			profScroll,
		)
	}
	buildRight := func(st m.Style) m.Node {
		return m.Box(m.Props{Style: st},
			paneHeader(L, th, paneTitleText(th, "Server & Peers"), refreshBtn("peers-refresh", "Refresh", reloadRight)),
			peersScroll,
		)
	}

	var content m.Node
	if narrowSingle {
		switcher := m.HStack(
			segmentedChip("prof-pane-profiles", "Profiles", m.Color{}, narrowPane != "peers", func() {
				setNarrowPane("profiles")
			}),
			segmentedChip("prof-pane-peers", "Server & Peers", m.Color{}, narrowPane == "peers", func() {
				setNarrowPane("peers")
			}),
		).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).MinW(0).Clip())
		activeRefresh := refreshBtn("prof-refresh", "Refresh", reloadProfiles)
		activeScroll := profScroll
		if narrowPane == "peers" {
			activeRefresh = refreshBtn("peers-refresh", "Refresh", reloadRight)
			activeScroll = peersScroll
		}
		content = m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Col().Clip()},
			paneHeader(L, th, switcher, activeRefresh),
			activeScroll,
		)
	} else if narrowSplit {
		content = m.VStack(
			buildLeft(m.NewStyle().WPct(100).Flex(1).MinH(0).Col()),
			m.Divider(),
			buildRight(m.NewStyle().WPct(100).Flex(1).MinH(0).Col()),
		).Gap(0).Style(m.NewStyle().WPct(100).HPct(100).Clip())
	} else {
		content = m.HStack(
			buildLeft(m.NewStyle().Flex(1).MinW(0).HPct(100).Col().WithBorder(m.BorderSingle, m.BorderRight).WithBorderColor(th.Border)),
			buildRight(m.NewStyle().Flex(1).MinW(0).HPct(100).Col()),
		).Style(m.NewStyle().WPct(100).HPct(100).Clip())
	}

	return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100)}, content, delModal, retryModal, peerDelModal)
})

// 6. Full-Width Live Tail-Scrolled Logs Viewer (LogsService: Files, Read, Follow)
var sysLogsComp = m.Component(func(c *m.Ctx, p sysSubProps) m.Node {
	th := m.UseTheme(c)
	win := m.UseWindowSize(c)
	appHandle := m.UseApp(c)
	L := p.layout

	logFiles, setLogFiles := m.UseState(c, []*logsv1.File(nil))
	selectedLog, setSelectedLog := m.UseState(c, "")
	levelFilter, setLevelFilter := m.UseState(c, "")
	logLines, setLogLines := m.UseState(c, []string(nil))
	logFilter, setLogFilter := m.UseState(c, "")
	searchQuery, setSearchQuery := m.UseState(c, "")
	logSel, setLogSel := m.UseState(c, 0)
	logFollow, setLogFollow := m.UseState(c, true)
	liveStream, setLiveStream := m.UseState(c, false)
	streamStatus, setStreamStatus := m.UseState(c, "")
	streamErr, setStreamErr := m.UseState(c, "")
	logsLoading, setLogsLoading := m.UseState(c, false)
	logsErr, setLogsErr := m.UseState(c, "")

	selectedLogRef := m.UseRef(c, &atomic.Value{})
	levelRef := m.UseRef(c, &atomic.Value{})
	searchRef := m.UseRef(c, &atomic.Value{})
	logSeqRef := m.UseRef(c, &atomic.Uint64{})
	logsFilterFocusedRef := m.UseRef(c, false)
	followCancelRef := m.UseRef(c, &streamCancelBox{})
	logBodyRef, logBodyRect := m.UseMeasure(c)

	enableFollow := func(focusList bool) {
		if !logFollow {
			setLogFollow(true)
		}
		if focusList && appHandle.SetFocus != nil {
			appHandle.SetFocus("logs-list")
		}
	}

	m.UseEffect(c, func() m.Cleanup {
		return func() {
			followCancelRef.Current.stop()
		}
	}, m.OnMount)

	m.UseKey(c, func(ev *m.KeyEvent) {
		if !logsFilterFocusedRef.Current && !anyUIModalOpen() && !ev.PropagationStopped() && !ev.DefaultPrevented() && ev.Key == m.KeyRune && ev.Rune == '/' && ev.Mod == m.ModNone {
			ev.StopPropagation()
			ev.PreventDefault()
			if appHandle.SetFocus != nil {
				appHandle.SetFocus("logs-filter")
			}
		}
	})

	getSelectedLog := func() string {
		if v, ok := selectedLogRef.Current.Load().(string); ok {
			return v
		}
		return ""
	}
	getLevel := func() string {
		if v, ok := levelRef.Current.Load().(string); ok {
			return v
		}
		return ""
	}
	getSearch := func() string {
		if v, ok := searchRef.Current.Load().(string); ok {
			return v
		}
		return ""
	}

	readAndFollow := func(svc logsv1connect.LogsServiceClient, name, lv, search string, seq uint64) {
		streamCtx, cancel := context.WithCancel(p.app.Context())
		followCancelRef.Current.replace(cancel)
		defer func() {
			cancel()
			if logSeqRef.Current.Load() == seq {
				setLiveStream(false)
			}
		}()

		var filt *logsv1.Filter
		if lv != "" || search != "" {
			filt = &logsv1.Filter{
				Level:  strings.ToLower(lv),
				Search: search,
			}
		}

		readSnapshot := func() (acc []string, offsets []int64, marks []string, err error) {
			readCtx, readCancel := context.WithTimeout(streamCtx, 12*time.Second)
			r, rerr := svc.Read(readCtx, &logsv1.ReadRequest{
				File:   name,
				Filter: filt,
				Count:  500,
			})
			readCancel()
			if rerr != nil {
				return nil, nil, nil, rerr
			}
			acc = make([]string, 0, len(r.GetRecords()))
			if r != nil {
				for _, rec := range r.GetRecords() {
					if line := formatLogRecord(rec); line != "" {
						acc = append(acc, line)
					}
				}
				offsets = r.GetOffsets()
				marks = r.GetMarks()
			}
			return acc, offsets, marks, nil
		}

		acc, offsets, marks, err := readSnapshot()
		if logSeqRef.Current.Load() != seq {
			return
		}
		if err != nil {
			setLogsErr(state.ErrorMessage(err))
			setLogsLoading(false)
			setLiveStream(false)
			setStreamStatus("")
			setStreamErr("")
			return
		}
		setLogLines(append([]string(nil), acc...))
		setLogsLoading(false)
		setStreamErr("")

		// Stream live appended records and resume from the latest server offsets/marks with bounded backoff.
		backoff := time.Second
		const maxBackoff = 15 * time.Second
		for streamCtx.Err() == nil && logSeqRef.Current.Load() == seq {
			stream, ferr := svc.Follow(streamCtx, &logsv1.FollowRequest{
				File:    name,
				Filter:  filt,
				Offsets: offsets,
				Marks:   marks,
			})
			if ferr == nil {
				for {
					resp, rerr := stream.Receive()
					if rerr != nil {
						ferr = rerr
						break
					}
					if logSeqRef.Current.Load() != seq {
						_ = stream.Close()
						return
					}
					backoff = time.Second
					setLiveStream(true)
					setStreamStatus("live")
					setStreamErr("")
					if len(resp.GetOffsets()) > 0 {
						offsets = resp.GetOffsets()
						marks = resp.GetMarks()
					}
					if recs := resp.GetRecords(); len(recs) > 0 {
						for _, rec := range recs {
							if line := formatLogRecord(rec); line != "" {
								acc = append(acc, line)
							}
						}
						if len(acc) > logsMaxLines {
							acc = acc[len(acc)-logsMaxLines:]
						}
						setLogLines(append([]string(nil), acc...))
					}
				}
				_ = stream.Close()
			}
			if streamCtx.Err() != nil || logSeqRef.Current.Load() != seq {
				return
			}
			setLiveStream(false)
			code := connect.CodeOf(ferr)
			if code == connect.CodeNotFound || code == connect.CodeUnimplemented {
				setStreamStatus("disconnected")
				setStreamErr(state.ErrorMessage(ferr))
				return
			}
			if code == connect.CodeInvalidArgument {
				// Offsets or marks no longer match the rotated log; re-read once and resume from fresh offsets.
				nextAcc, nextOffsets, nextMarks, rerr := readSnapshot()
				if streamCtx.Err() != nil || logSeqRef.Current.Load() != seq {
					return
				}
				if rerr == nil {
					acc = nextAcc
					offsets = nextOffsets
					marks = nextMarks
					setLogLines(append([]string(nil), acc...))
					backoff = time.Second
					continue
				}
				if connect.CodeOf(rerr) == connect.CodeInvalidArgument || connect.CodeOf(rerr) == connect.CodeNotFound {
					setStreamStatus("disconnected")
					setStreamErr(state.ErrorMessage(rerr))
					return
				}
				ferr = rerr
			}
			setStreamStatus("reconnecting")
			if ferr != nil && !errors.Is(ferr, io.EOF) {
				setStreamErr("Log stream interrupted (" + state.ErrorMessage(ferr) + "), reconnecting…")
			} else {
				setStreamErr("Log stream closed, reconnecting…")
			}
			waitTimer := time.NewTimer(backoff)
			select {
			case <-streamCtx.Done():
				waitTimer.Stop()
				return
			case <-waitTimer.C:
			}
			backoff = min(backoff*2, maxBackoff)
		}
	}

	loadLog := func(name, lv, search string) {
		cli := p.app.Client()
		if cli == nil || name == "" {
			return
		}
		if name != getSelectedLog() || lv != getLevel() {
			setLogLines(nil)
		}
		setLogFollow(true)
		setLogSel(0)
		setStreamStatus("")
		setStreamErr("")
		selectedLogRef.Current.Store(name)
		levelRef.Current.Store(lv)
		searchRef.Current.Store(search)
		setSelectedLog(name)
		setLevelFilter(lv)
		seq := logSeqRef.Current.Add(1)
		setLogsLoading(true)
		setLogsErr("")
		go readAndFollow(logsv1connect.NewLogsServiceClient(cli.Conn()), name, lv, search, seq)
	}

	reloadLogs := func() {
		cli := p.app.Client()
		if cli == nil {
			return
		}
		seq := logSeqRef.Current.Add(1)
		followCancelRef.Current.stop()
		setLogLines(nil)
		setLogFollow(true)
		setLogSel(0)
		setLogsLoading(true)
		setLogsErr("")
		setStreamStatus("")
		setStreamErr("")
		go func() {
			ctx, cancel := context.WithTimeout(p.app.Context(), 12*time.Second)
			defer cancel()
			logsSvc := logsv1connect.NewLogsServiceClient(cli.Conn())
			rf, ferr := logsSvc.Files(ctx, &logsv1.FilesRequest{})
			if logSeqRef.Current.Load() != seq {
				return
			}
			if ferr != nil {
				setLogsErr(state.ErrorMessage(ferr))
				setLogsLoading(false)
				return
			}
			if rf == nil {
				setLogsLoading(false)
				return
			}
			files := rf.GetFiles()
			setLogFiles(files)
			target := getSelectedLog()
			found := false
			for _, f := range files {
				if f.GetName() == target {
					found = true
					break
				}
			}
			if !found && len(files) > 0 {
				next := files[0].GetName()
				if next != target {
					setLogLines(nil)
				}
				target = next
				selectedLogRef.Current.Store(target)
				setSelectedLog(target)
			} else if len(files) == 0 {
				selectedLogRef.Current.Store("")
				setSelectedLog("")
				setLogLines(nil)
				setLogsLoading(false)
				return
			}
			if target != "" {
				readAndFollow(logsSvc, target, getLevel(), getSearch(), seq)
			} else {
				setLogsLoading(false)
			}
		}()
	}

	// Debounce search text into server-side Filter.Search reads without blocking typing.
	m.UseEffect(c, func() m.Cleanup {
		trimmed := strings.TrimSpace(logFilter)
		if trimmed == getSearch() {
			return nil
		}
		ctx, cancel := context.WithCancel(p.app.Context())
		go func() {
			t := time.NewTimer(220 * time.Millisecond)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				searchRef.Current.Store(trimmed)
				setSearchQuery(trimmed)
			}
		}()
		return cancel
	}, logFilter)

	m.UseEffect(c, func() m.Cleanup {
		if cur := getSelectedLog(); cur != "" {
			loadLog(cur, getLevel(), searchQuery)
		}
		return nil
	}, searchQuery)

	m.UseEffect(c, func() m.Cleanup {
		reloadLogs()
		return func() {
			followCancelRef.Current.stop()
		}
	}, p.linkRev, p.profile)

	lq := strings.ToLower(strings.TrimSpace(logFilter))
	lqWords := strings.Fields(lq)
	filteredLogs := logLines
	if len(lqWords) > 0 {
		filteredLogs = make([]string, 0, len(logLines))
		for _, line := range logLines {
			low := strings.ToLower(line)
			match := true
			for _, w := range lqWords {
				if !strings.Contains(low, w) {
					match = false
					break
				}
			}
			if match {
				filteredLogs = append(filteredLogs, line)
			}
		}
	}

	lineCountLabel := ""
	if len(logLines) > 0 {
		if lq != "" && len(filteredLogs) != len(logLines) {
			lineCountLabel = fmt.Sprintf("%d of %d lines", len(filteredLogs), len(logLines))
		} else if len(filteredLogs) == 1 {
			lineCountLabel = "1 line"
		} else {
			lineCountLabel = fmt.Sprintf("%d lines", len(filteredLogs))
		}
	}

	fullW := win.W
	if fullW <= 0 {
		fullW = 180
	}
	levelGap := 1
	sepGap := L.GapInline
	fileTabGap := L.GapInline

	activeLogLabel := humanLogTitle(selectedLog, "")
	totalTabW := 0
	var fileBtns []m.Node
	for i, f := range logFiles {
		fname := f.GetName()
		flabel := humanLogTitle(fname, f.GetTitle())
		if fname == selectedLog {
			activeLogLabel = flabel
		}
		if i > 0 {
			totalTabW += fileTabGap
		}
		totalTabW += m.StringWidth(flabel)
		fileBtns = append(fileBtns, flushTabBtn("log-tab-"+fname, flabel, fname == selectedLog, false, func() {
			loadLog(fname, levelFilter, getSearch())
		}))
	}

	logsRefresh := refreshBtn("logs-refresh", "Refresh", reloadLogs)
	// Budget against worst-case fixed widths so typing in search or scrolling never flips mergedHeader mid-keystroke.
	worstCountW := 3 + m.StringWidth("999 of 999 lines")
	worstStatusW := 3 + max(m.StringWidth("Scrolled"), m.StringWidth("Reconnecting"))
	neededInlineW := m.StringWidth("Logs") + worstCountW + worstStatusW + L.GapCol + totalTabW + sepGap + 1 + sepGap + m.StringWidth("Refresh") + 2*L.PaneX
	narrowInlineFiles := len(fileBtns) > 0 && len(fileBtns) <= 2 &&
		m.StringWidth("Logs")+L.GapCol+totalTabW+sepGap+1+sepGap+m.StringWidth("Refresh")+2*L.PaneX <= fullW
	inlineSelector := len(fileBtns) > 0 && ((len(fileBtns) <= 4 && (win.W == 0 || (win.W >= logsInlineBreakpoint && neededInlineW <= fullW))) || narrowInlineFiles)

	mergedSearchW := logsMergedSearchInputW
	if fullW >= 150 {
		mergedSearchW = 28
	}
	worstTitleMetaW := m.StringWidth("Logs") + worstCountW + worstStatusW
	worstExtraSearchW := (L.GapInline + m.StringWidth("Clear")) + (L.GapInline + m.StringWidth("Tail") + 4)
	sepW := 1 + 2*sepGap
	rightGroupW := m.StringWidth("Refresh")
	if len(fileBtns) > 0 {
		rightGroupW += totalTabW + sepW
	}
	levelTabsW := 34 + 4*levelGap
	neededMergedW := worstTitleMetaW + sepW + levelTabsW + sepW + mergedSearchW + worstExtraSearchW + L.GapCol + rightGroupW + 2*L.PaneX
	mergedHeader := (win.W == 0 || win.W >= logsMergedBreakpoint) && len(fileBtns) <= 4 && neededMergedW <= fullW

	logsHeaderTitle := "Logs"
	if !mergedHeader && !inlineSelector && len(fileBtns) == 1 && activeLogLabel != "" {
		logsHeaderTitle = "Logs · " + activeLogLabel
	}
	headerLeftParts := []m.Node{
		m.Text(logsHeaderTitle, m.NewStyle().FGColor(th.FGHighlight).Bold().NoWrapText().Truncate()),
	}
	if lineCountLabel != "" {
		headerLeftParts = append(headerLeftParts,
			m.Text("·", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
			m.Text(lineCountLabel, m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
		)
	}
	switch {
	case streamStatus == "reconnecting":
		headerLeftParts = append(headerLeftParts,
			m.Text("·", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
			statusTag(th, "Reconnecting", th.Warning),
		)
	case streamStatus == "disconnected":
		headerLeftParts = append(headerLeftParts,
			m.Text("·", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
			statusTag(th, "Offline", th.Error),
		)
	case liveStream && logFollow:
		headerLeftParts = append(headerLeftParts,
			m.Text("·", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
			statusTag(th, "Live", th.Success),
		)
	case !logFollow && len(filteredLogs) > 0:
		headerLeftParts = append(headerLeftParts,
			m.Text("·", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()),
			statusTag(th, "Scrolled", th.FGSecondary),
		)
	}

	// Level filter chips ordered by minimum threshold severity.
	levels := []struct {
		id    string
		label string
	}{
		{id: "", label: "All"},
		{id: "DEBUG", label: "Debug+"},
		{id: "INFO", label: "Info+"},
		{id: "WARN", label: "Warn+"},
		{id: "ERROR", label: "Error"},
	}
	levelTabBtns := make([]m.Node, 0, len(levels))
	for _, lv := range levels {
		id := lv.id
		levelTabBtns = append(levelTabBtns, segmentedChip("log-lv-"+cmp.Or(id, "all"), lv.label, m.Color{}, strings.EqualFold(levelFilter, id), func() {
			if cur := getSelectedLog(); cur != "" {
				loadLog(cur, id, getSearch())
			} else {
				levelRef.Current.Store(id)
				setLevelFilter(id)
			}
		}))
	}

	narrowToolbar := !mergedHeader && fullW < 96
	searchWrapSt := m.NewStyle().W(logsSearchInputW).Fixed()
	if mergedHeader {
		searchWrapSt = m.NewStyle().W(mergedSearchW).Fixed()
	} else if narrowToolbar {
		searchWrapSt = m.NewStyle().Grow(1).MinW(12).MaxW(20)
	} else if win.W > 0 && win.W < 115 {
		searchWrapSt = m.NewStyle().W(20).Fixed()
	}
	searchRight := []m.Node{
		m.Box(m.Props{
			Style:          searchWrapSt,
			OnFocusCapture: func(*m.FocusEvent) { logsFilterFocusedRef.Current = true },
			OnBlurCapture:  func(*m.FocusEvent) { logsFilterFocusedRef.Current = false },
		}, m.Input(m.InputProps{
			ID:          "logs-filter",
			Value:       &logFilter,
			Placeholder: "Search logs…",
			Rounded:     m.RadiusNone,
			OnChange: func(v string) {
				setLogFilter(v)
				enableFollow(false)
			},
			OnSubmit: func(string) {
				if appHandle.SetFocus != nil {
					appHandle.SetFocus("logs-list")
				}
			},
			OnKeyDown: func(ev *m.KeyEvent) {
				if ev.Mod != m.ModNone {
					return
				}
				switch ev.Key {
				case m.KeyDown:
					if len(filteredLogs) > 0 && appHandle.SetFocus != nil {
						ev.StopPropagation()
						ev.PreventDefault()
						appHandle.SetFocus("logs-list")
					}
				case m.KeyEscape:
					ev.StopPropagation()
					ev.PreventDefault()
					if logFilter != "" {
						setLogFilter("")
						enableFollow(false)
					} else if appHandle.SetFocus != nil {
						appHandle.SetFocus("logs-list")
					}
				}
			},
			Style: formInputStyle(th).WPct(100),
		})),
	}
	if logFilter != "" {
		searchRight = append(searchRight, uiBtn("logs-filter-clear", "Clear", m.ButtonText, m.RoleDefault, false, func() {
			setLogFilter("")
			enableFollow(true)
		}))
	}
	if !logFollow && len(filteredLogs) > 0 {
		tailLabel := "Jump to End"
		if mergedHeader || narrowToolbar {
			tailLabel = "Tail"
		}
		searchRight = append(searchRight, uiBtn("logs-tail-btn", tailLabel, m.ButtonFlat, m.RolePrimary, false, func() {
			enableFollow(true)
		}))
	}

	var topBars []m.Node
	if mergedHeader {
		// Wide terminals merge Logs metadata, level tabs, search input, log tabs, and Refresh into one header bar.
		barSep := func() m.Node { return m.Text("│", m.NewStyle().FGColor(th.Border).NoWrapText().Fixed()) }
		mergedLeft := m.HStack(
			m.HStack(headerLeftParts...).Gap(1).Style(m.NewStyle().Align(m.AlignCenter).Fixed()),
			barSep(),
			m.HStack(levelTabBtns...).Gap(levelGap).Style(m.NewStyle().Align(m.AlignCenter).Fixed()),
			barSep(),
			m.HStack(searchRight...).Gap(L.GapInline).Style(m.NewStyle().Align(m.AlignCenter).Fixed()),
		).Gap(sepGap).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip())
		var mergedRight m.Node = logsRefresh
		if len(fileBtns) > 0 {
			mergedRight = m.HStack(
				m.HStack(fileBtns...).Gap(fileTabGap).Style(m.NewStyle().Align(m.AlignCenter).Fixed()),
				barSep(),
				logsRefresh,
			).Gap(sepGap).Style(m.NewStyle().Align(m.AlignCenter).Fixed())
		}
		topBars = append(topBars, paneHeader(L, th, mergedLeft, mergedRight))
	} else {
		headerLeft := m.HStack(headerLeftParts...).Gap(1).Style(m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Clip())
		var headerRight m.Node
		var wrappedSelector m.Node
		if inlineSelector {
			headerRight = m.HStack(
				m.HStack(fileBtns...).Gap(fileTabGap).Style(m.NewStyle().Align(m.AlignCenter).Fixed()),
				m.Text("│", m.NewStyle().FGColor(th.Border).NoWrapText().Fixed()),
				logsRefresh,
			).Gap(sepGap).Style(m.NewStyle().Align(m.AlignCenter).Fixed())
		} else {
			headerRight = logsRefresh
			if len(fileBtns) > 1 {
				selStyle := m.NewStyle().WPct(100).H(1).Fixed().Align(m.AlignCenter).GapXY(fileTabGap, 0).PadXY(L.PaneX, 0).Clip()
				if totalTabW+2*L.PaneX > fullW {
					selStyle = m.NewStyle().WPct(100).Fixed().Align(m.AlignCenter).GapXY(fileTabGap, 0).PadXY(L.PaneX, 0).WrapItems()
				}
				wrappedSelector = m.Box(m.Props{Style: m.NewStyle().WPct(100).Fixed().Col()},
					m.HStack(fileBtns...).Gap(0).Style(selStyle),
					m.Divider(),
				)
			}
		}
		levelBtns := make([]m.Node, 0, len(levelTabBtns)+1)
		if !narrowToolbar {
			levelBtns = append(levelBtns, m.Text("Level:", m.NewStyle().FGColor(th.FGSecondary).NoWrapText().Fixed()))
		}
		levelBtns = append(levelBtns, levelTabBtns...)
		levelRowSt := m.NewStyle().Align(m.AlignCenter).MinW(0).Clip()
		searchRowSt := m.NewStyle().Align(m.AlignCenter).Fixed()
		if narrowToolbar {
			levelRowSt = m.NewStyle().Align(m.AlignCenter).Fixed()
			searchRowSt = m.NewStyle().Grow(1).MinW(0).Align(m.AlignCenter).Justify(m.JustifyEnd)
		}
		toolbar := m.Box(m.Props{Style: m.NewStyle().WPct(100).Fixed().Col()},
			m.Box(m.Props{
				Style: m.NewStyle().WPct(100).Fixed().Row().
					Justify(m.JustifySpaceBetween).Align(m.AlignCenter).
					GapAll(L.GapCol).PadTRBL(L.PaneY, L.PaneX, L.PaneY, L.PaneX).Clip(),
			},
				m.HStack(levelBtns...).Gap(levelGap).Style(levelRowSt),
				m.HStack(searchRight...).Gap(L.GapInline).Style(searchRowSt),
			),
			m.Divider(),
		)
		topBars = append(topBars, paneHeader(L, th, headerLeft, headerRight))
		if wrappedSelector != nil {
			topBars = append(topBars, wrappedSelector)
		}
		topBars = append(topBars, toolbar)
	}

	var logBody m.Node
	switch {
	case logsErr != "":
		logBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, 0)},
			m.Text("Failed to load logs: "+logsErr, m.NewStyle().FGColor(th.Error).WrapMode(m.WrapWord)),
		)
	case logsLoading && len(logLines) == 0:
		logBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, 0)},
			m.Spinner(m.SpinnerProps{Label: "Loading logs…"}),
		)
	case len(logFiles) == 0:
		logBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, 0)},
			m.Text("No log files", m.NewStyle().FGColor(th.FGSecondary)),
		)
	case len(logLines) == 0:
		emptyMsg := "No log entries in " + cmp.Or(activeLogLabel, selectedLog) + "."
		if levelFilter != "" {
			emptyMsg = fmt.Sprintf("No %s log entries in %s.", levelFilter, cmp.Or(activeLogLabel, selectedLog))
		}
		logBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, 0)},
			m.Text(emptyMsg, m.NewStyle().FGColor(th.FGSecondary)),
		)
	case len(filteredLogs) == 0:
		logBody = m.Box(m.Props{Style: m.NewStyle().WPct(100).Grow(1).PadXY(L.PaneX, 0)},
			m.Text("No matching log lines", m.NewStyle().FGColor(th.FGSecondary)),
		)
	default:
		// Reserve listRowFocus leftPad, rail(1), inner right pad(1), outer rightPad, and scrollbar(1).
		logRightPad := L.ScrollGap
		availW := max(20, fullW-(max(0, L.PaneX-1)+1+1+logRightPad+1))
		displayRows, tsW, hasLevel, prefixW := buildLogDisplayRows(filteredLogs, availW)
		logViewH := max(0, logBodyRect.H-2)
		if logViewH <= 0 {
			winH := win.H
			if winH <= 0 {
				winH = 28
			}
			chromeH := 9
			if !mergedHeader {
				chromeH = 11
			}
			logViewH = max(1, winH-chromeH)
		}
		effLogSel := 0
		if len(displayRows) > 0 {
			if logFollow {
				effLogSel = len(displayRows) - 1
			} else {
				effLogSel = min(max(0, logSel), len(displayRows)-1)
			}
		}
		selectedRecIdx := -1
		if len(displayRows) > 0 && effLogSel >= 0 && effLogSel < len(displayRows) {
			selectedRecIdx = displayRows[effLogSel].recIdx
		}
		logBody = m.Box(m.Props{
			Style: m.NewStyle().WPct(100).HPct(100),
			OnWheelCapture: func(ev *m.MouseEvent) {
				if ev.Action == m.MouseWheelUp && logFollow && len(displayRows) > logViewH {
					setLogSel(max(0, len(displayRows)-1-3))
					setLogFollow(false)
				}
			},
		}, m.VirtualList(m.VirtualListProps[logDisplayRow]{
			ID:              "logs-list",
			AutoFocus:       !logsFilterFocusedRef.Current,
			FollowEnd:       logFollow,
			DefaultSelected: max(0, len(displayRows)-1),
			Items:           displayRows,
			Selected:        &effLogSel,
			ItemHeight:      1,
			ItemKey:         func(r logDisplayRow) string { return r.key },
			Style:           m.NewStyle().WPct(100).HPct(100),
			OnSelect: func(i int, _ logDisplayRow) {
				setLogSel(i)
				if i >= len(displayRows)-1 {
					if !logFollow {
						setLogFollow(true)
					}
				} else if logFollow {
					setLogFollow(false)
				}
			},
			RenderItem: func(row logDisplayRow, _ int, selected, focused bool) m.Node {
				rowSelected := selected || (selectedRecIdx >= 0 && row.recIdx == selectedRecIdx)
				var parts []m.Node
				if row.cont {
					if prefixW > 0 {
						parts = append(parts, m.Box(m.Props{Style: m.NewStyle().W(prefixW).Fixed()}))
					}
				} else {
					if tsW > 0 {
						tsFG := m.Mix(th.FGSecondary, th.BG, 0.15)
						if rowSelected {
							tsFG = th.FGHighlight
						}
						tsSt := m.NewStyle().W(tsW + 1).Fixed().FGColor(tsFG).NoWrapText()
						parts = append(parts, m.Text(row.ts, tsSt))
					}
					if hasLevel {
						lvSt := m.NewStyle().W(6).Fixed().NoWrapText()
						switch row.level {
						case "INFO":
							if rowSelected && focused {
								lvSt = lvSt.FGColor(th.FGHighlightStrong).Bold()
							} else {
								lvSt = lvSt.FGColor(m.Mix(th.FGSecondary, th.Primary, 0.65))
							}
						case "WARN":
							if rowSelected && focused {
								lvSt = lvSt.FGColor(m.Mix(th.Warning, th.FGHighlightStrong, 0.35)).Bold()
							} else {
								lvSt = lvSt.FGColor(th.Warning).Bold()
							}
						case "ERROR", "FATAL":
							if rowSelected && focused {
								lvSt = lvSt.FGColor(m.Mix(th.Error, th.FGHighlightStrong, 0.35)).Bold()
							} else {
								lvSt = lvSt.FGColor(th.Error).Bold()
							}
						case "DEBUG", "TRACE":
							if rowSelected && focused {
								lvSt = lvSt.FGColor(th.FGHighlightStrong)
							} else if rowSelected {
								lvSt = lvSt.FGColor(th.FGHighlight)
							} else {
								lvSt = lvSt.FGColor(th.FGSecondary).Dim()
							}
						default:
							if rowSelected && focused {
								lvSt = lvSt.FGColor(th.FGHighlightStrong)
							} else if rowSelected {
								lvSt = lvSt.FGColor(th.FGHighlight)
							} else {
								lvSt = lvSt.FGColor(th.FGSecondary)
							}
						}
						parts = append(parts, m.Text(fmt.Sprintf("%-5s", row.level), lvSt))
					}
				}
				bodySt := m.NewStyle().FGColor(th.FG).Grow(1).MinW(0).NoWrapText().Truncate()
				if rowSelected {
					if focused {
						bodySt = bodySt.FGColor(th.FGHighlightStrong).Bold()
					} else {
						bodySt = bodySt.FGColor(th.FGHighlight)
					}
				}
				parts = append(parts, m.Text(row.body, bodySt))
				content := m.HStack(parts...).Gap(0).Style(
					m.NewStyle().WPct(100).MinW(0).Align(m.AlignCenter),
				)
				return listRowFocus(L, th, rowSelected, focused, logRightPad, content)
			},
		}))
	}

	var cols []m.Node
	cols = append(cols, topBars...)
	if streamErr != "" && logsErr == "" {
		bannerCol := th.Warning
		if streamStatus == "disconnected" {
			bannerCol = th.Error
		}
		cols = append(cols, m.Box(m.Props{
			Style: m.NewStyle().WPct(100).Fixed().PadXY(L.PaneX, 0),
		}, m.Text(streamErr, m.NewStyle().FGColor(bannerCol).Truncate())))
	}
	cols = append(cols, m.Box(m.Props{
		Ref:   logBodyRef,
		Style: m.NewStyle().WPct(100).Grow(1).MinH(0).Basis(m.Cells(0)).PadTRBL(1, 0, 1, 0),
	}, logBody))

	return m.Box(m.Props{Style: m.NewStyle().WPct(100).HPct(100).Col()}, cols...)
})
