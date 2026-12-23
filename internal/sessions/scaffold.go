package sessions

import (
	"regexp"
	"strings"
	"sync"
	"unicode"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Synthetic message prefixes injected by icebath for compaction summaries and expanded skill prompts.
const (
	SummaryPrefix      = "[CONTEXT COMPACTION"
	SkillPrefix        = "[IMPORTANT: The user has invoked the "
	AutoSkillPrefix    = `[IMPORTANT: The "`
	singleSkillMarker  = "The full skill content is loaded below.]"
	skillInstruction   = "The user has provided the following instruction alongside the skill invocation: "
	runtimeNote        = "\n\n[Runtime note:"
	bundleMarker       = " skill bundle,"
	bundleInstruction  = "\nUser instruction: "
	bundleFirstSkill   = "\n\n[Loaded as part of the "
	skillDirNoteEnd    = "then run them with the terminal tool using the absolute path."
	supportingFilesEnd = "/scripts/foo.js`)."
	// skillExcerptJoint separates a skill turn's instruction from a trailing excerpt.
	skillExcerptJoint = "\x1e"
)

var (
	// skillName matches SkillPrefix and captures the quoted skill name after it.
	skillName = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`^` + regexp.QuoteMeta(SkillPrefix) + `"([^"]*)"`)
	})
	// autoSkillName matches AutoSkillPrefix and captures the skill name up to the closing quote.
	autoSkillName = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`^` + regexp.QuoteMeta(AutoSkillPrefix) + `([^"]*)"`)
	})
	trailingBlockEnds = [][2]string{{"[Skill config (", "\n]"}, {"[Skill setup note: ", "]\n\n"}, {"[This skill has supporting files", supportingFilesEnd}}
)

// IsSummary reports whether text starts with SummaryPrefix after leading whitespace.
func IsSummary(text string) bool {
	return strings.HasPrefix(strings.TrimLeftFunc(text, unicode.IsSpace), SummaryPrefix)
}

// cutAfter extracts trimmed text between marker and stop in message.
func cutAfter(message, marker, stop string, last bool) (string, bool) {
	at := strings.Index(message, marker)
	if last {
		at = strings.LastIndex(message, marker)
	}
	if at < 0 {
		return "", false
	}
	span, _, _ := strings.Cut(message[at+len(marker):], stop)
	span = strings.TrimSpace(span)
	return span, span != ""
}

// SkillInstruction extracts the user instruction from a skill-expanded message, or returns content unchanged for normal messages.
func SkillInstruction(content string) (string, bool) {
	switch {
	case !strings.HasPrefix(content, SkillPrefix):
		return content, true
	case strings.Contains(content, bundleMarker):
		return cutAfter(content, bundleInstruction, bundleFirstSkill, false)
	case strings.Contains(content, singleSkillMarker):
		return cutAfter(content, skillInstruction, runtimeNote, true)
	}
	return "", false
}

// DescribeSkill formats a skill-expanded turn as its slash command and user instruction joined by separator.
// Returns false for non-skill messages.
func DescribeSkill(content, separator string) (string, bool) {
	if strings.HasPrefix(content, AutoSkillPrefix) {
		return describeAutoSkill(content)
	}
	if !strings.HasPrefix(content, SkillPrefix) {
		return "", false
	}
	name := ""
	if match := skillName().FindStringSubmatch(content); match != nil {
		name = strings.TrimSpace(match[1])
	}
	label := name
	if !strings.HasPrefix(name, "/") {
		label = "/" + name
	}
	if instruction, ok := SkillInstruction(content); ok && instruction != "" {
		head, _, _ := strings.Cut(instruction, skillExcerptJoint)
		if instruction = strs.Line(head); instruction != "" {
			if name != "" {
				return label + separator + instruction, true
			}
			return instruction, true
		}
	}
	if name != "" {
		return label, true
	}
	return "", false
}

// describeAutoSkill extracts the user prompt after auto-loaded skill metadata, or falls back to the skill slash command.
func describeAutoSkill(content string) (string, bool) {
	name := ""
	if match := autoSkillName().FindStringSubmatch(content); match != nil {
		name = match[1]
	}
	bare := func() (string, bool) {
		if name != "" {
			return "/" + name, true
		}
		return "", false
	}
	end := strings.LastIndex(content, skillDirNoteEnd)
	if end < 0 {
		return bare()
	}
	tail := strings.TrimLeftFunc(content[end+len(skillDirNoteEnd):], unicode.IsSpace)
	for {
		blockEnd := ""
		for _, pair := range trailingBlockEnds {
			if strings.HasPrefix(tail, pair[0]) {
				blockEnd = pair[1]
				break
			}
		}
		if blockEnd == "" {
			break
		}
		if cut := strings.Index(tail, blockEnd); cut >= 0 {
			tail = strings.TrimLeftFunc(tail[cut+len(blockEnd):], unicode.IsSpace)
		} else {
			tail = ""
		}
	}
	if joined := strs.Line(tail); joined != "" {
		return joined, true
	}
	return bare()
}
