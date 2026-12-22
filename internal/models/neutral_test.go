package models

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// neutralRuleSpec defines one case-insensitive RE2 pattern for a real model family or model-ID prefix.
type neutralRuleSpec struct {
	name    string
	pattern string
}

// neutralRule pairs a rule label with its compiled case-insensitive matcher.
type neutralRule struct {
	name    string
	pattern *regexp.Regexp
}

// neutralAllow permits a matched token under a narrow path when it identifies a vendor, CLI, codec,
// or wire protocol rather than a hardcoded model name (RULES.md §3).
type neutralAllow struct {
	// path is an exact slash-separated relative file path or a directory prefix ending in "/".
	path string
	// rule restricts the exemption to one rule label, or empty for any rule (third-party catalogs only).
	rule string
	// tokens restricts the exemption to specific lowercased tokens. When nil, any token matching rule is permitted.
	tokens *regexp.Regexp
}

// neutralHit records one unallowed match at a specific file and line.
type neutralHit struct {
	path  string
	line  int
	rule  string
	token string
	text  string
}

var neutralRuleSpecs = []neutralRuleSpec{
	{"gpt-", `\bgpt-[a-z0-9]+(?:[.-][a-z0-9]+)*`},
	{"gpt-version", `\bgpt[2345][a-z0-9]*\b`},
	{"chatgpt-model", `\bchatgpt-[0-9][a-z0-9.-]*`},
	{"o-series", `\bo[1-9]-[a-z0-9]+(?:[.-][a-z0-9]+)*`},
	{"claude-", `\bclaude-[a-z0-9]+(?:[.-][a-z0-9]+)*`},
	{"sonnet", `\bsonnet\b`},
	{"opus", `\bopus(?:-[a-z0-9]+)*\b`},
	{"haiku", `\bhaiku\b`},
	{"gemini-", `\bgemini-[a-z0-9]+(?:[.-][a-z0-9]+)*`},
	{"llama", `\bllama(?:[-0-9][a-z0-9.-]*|\b)`},
	{"llama-variant", `\b(?:codellama|tinyllama)\b`},
	{"qwen", `\bqwen[-0-9][a-z0-9.-]*`},
	{"qwq-qvq", `\bqw[qv]-[a-z0-9]+(?:[.-][a-z0-9]+)*`},
	{"mistral", `\bmistral(?:-[a-z0-9]+)*\b`},
	{"mistral-sub", `\b(?:mixtral|codestral|devstral|pixtral|ministral|voxtral|magistral)\b`},
	{"deepseek-", `\bdeepseek-[a-z0-9]+(?:[.-][a-z0-9]+)*`},
	{"grok-", `\bgrok-[a-z0-9]+(?:[.-][a-z0-9]+)*`},
	{"kimi-", `\bkimi-[a-z0-9]+(?:[.-][a-z0-9]+)*`},
	{"moonshot-id", `\b(?:k2-thinking|moonshot-v[0-9]+)\b`},
	{"glm", `\b(?:glm[-0-9][a-z0-9.-]*|chatglm[a-z0-9.-]*)\b`},
	{"minimax-m", `\bminimax-m[0-9][a-z0-9.-]*`},
	{"gemma", `\bgemma(?:[-0-9][a-z0-9.-]*|\b)`},
	{"phi-", `\bphi-[0-9][a-z0-9.-]*`},
	{"whisper-model", `\bwhisper-(?:[0-9]|tiny|base|small|medium|large|turbo)[a-z0-9.-]*`},
	{"tts-model", `\btts-[0-9][a-z0-9.-]*`},
	{"media-model", `\b(?:dall-e(?:-[0-9]+)?|imagen-[0-9][a-z0-9.-]*|veo-[0-9][a-z0-9.-]*|sora-[0-9][a-z0-9.-]*)\b`},
	{"other-family", `\b(?:command-r|nemotron|granite-[0-9][a-z0-9.-]*|starcoder[0-9]*|nova-(?:pro|lite|micro))\b`},
}

var neutralRules, neutralMaster = compileNeutralRules()

// compileNeutralRules compiles every pattern in neutralRuleSpecs and builds a combined prefilter regex.
func compileNeutralRules() ([]neutralRule, *regexp.Regexp) {
	parts := make([]string, 0, len(neutralRuleSpecs))
	rules := make([]neutralRule, 0, len(neutralRuleSpecs))
	for _, spec := range neutralRuleSpecs {
		rules = append(rules, neutralRule{
			name:    spec.name,
			pattern: regexp.MustCompile("(?i)" + spec.pattern),
		})
		parts = append(parts, "(?:"+spec.pattern+")")
	}
	return rules, regexp.MustCompile("(?i)" + strings.Join(parts, "|"))
}

var neutralAllowlist = []neutralAllow{
	// Anthropic provider and Messages transport: Claude Code CLI identity, OAuth beta header, and provider aliases.
	{path: "internal/plugins/defaults/modelproviders/anthropic/", rule: "claude-", tokens: regexp.MustCompile(`^(?:claude-code(?:-[0-9]+)?|claude-oauth)$`)},
	{path: "internal/plugins/defaults/transports/anthropicmessages/", rule: "claude-", tokens: regexp.MustCompile(`^claude-code(?:-[0-9]+)?$`)},

	// Kimi Coding provider: provider IDs, aliases, and the coding endpoint's required User-Agent header.
	{path: "internal/plugins/defaults/modelproviders/kimicoding/", rule: "kimi-", tokens: regexp.MustCompile(`^(?:kimi-coding(?:-cn)?|kimi-cn)$`)},
	{path: "internal/plugins/defaults/modelproviders/kimicoding/provider/wire.go", rule: "claude-", tokens: regexp.MustCompile(`^claude-code$`)},

	// Alibaba provider: Qwen CLI and OAuth credential type identifiers.
	{path: "internal/plugins/defaults/modelproviders/alibaba/", rule: "qwen", tokens: regexp.MustCompile(`^(?:qwen-oauth|qwen-cli)$`)},

	// xAI provider: OAuth scope (grok-cli:access) and prompt-cache header (x-grok-conv-id).
	{path: "internal/plugins/defaults/modelproviders/xai/", rule: "grok-", tokens: regexp.MustCompile(`^(?:grok-cli|grok-conv-id)$`)},

	// llama.cpp provider: runtime product name, llama-server binary, and release archive names (real Llama model IDs stay banned).
	{path: "internal/plugins/defaults/modelproviders/llamacpp/", rule: "llama", tokens: regexp.MustCompile(`^(?:llama|llama-cpp|llama-server(?:\.exe|\.log)?|llama-b(?:[0-9]+[a-z0-9.-]*)?|llama-bin-[0-9a-z.-]*)$`)},

	// Custom provider host and billing table matching the mistral.ai domain.
	{path: "internal/plugins/defaults/modelproviders/custom/", rule: "mistral", tokens: regexp.MustCompile(`^mistral$`)},

	// Provider registry tests asserting kimi-coding endpoint matching and qwen-oauth alias resolution.
	{path: "internal/plugins/defaults/modelproviders/modelproviders_test.go", rule: "kimi-", tokens: regexp.MustCompile(`^kimi-coding$`)},
	{path: "internal/plugins/defaults/modelproviders/modelproviders_test.go", rule: "qwen", tokens: regexp.MustCompile(`^qwen-oauth$`)},

	// Gemini native transport: API docs link, User-Agent tag, x-gemini-service-tier header, and refusal parser label.
	{path: "internal/plugins/defaults/transports/gemininative/", rule: "gemini-", tokens: regexp.MustCompile(`^(?:gemini-api|gemini-native|gemini-service-tier|gemini-specific)$`)},

	// Mistral speech plugin, registration, and egress allowlist identifying the Mistral vendor and API host.
	{path: "internal/plugins/defaults/speech/mistral/", rule: "mistral", tokens: regexp.MustCompile(`^mistral$`)},
	{path: "internal/plugins/defaults/speech/speech.go", rule: "mistral", tokens: regexp.MustCompile(`^mistral$`)},
	{path: "internal/plugins/defaults/speech/commands/service/service.go", rule: "mistral", tokens: regexp.MustCompile(`^mistral$`)},
	{path: "internal/plugins/defaults/egress/ironproxy/terminal/proxy.go", rule: "mistral", tokens: regexp.MustCompile(`^mistral$`)},

	// NeuTTS Python lock metadata depending on the llama-cpp-python wheel.
	{path: "internal/plugins/defaults/speech/neutts/packages/extras.json", rule: "llama", tokens: regexp.MustCompile(`^(?:llama|llama-cpp-python)$`)},

	// External agent importers and design skill packs referencing upstream product IDs and manifest folders.
	{path: "internal/plugins/defaults/importers/claudecode/", rule: "claude-", tokens: regexp.MustCompile(`^(?:claude-code(?:-endpoint)?|claude-plugin|claude-md)$`)},
	{path: "internal/plugins/defaults/importers/grokbot/", rule: "grok-", tokens: regexp.MustCompile(`^grok-bot(?:-export)?$`)},
	{path: "internal/plugins/defaults/skills/design/payload/", rule: "claude-", tokens: regexp.MustCompile(`^(?:claude-plugin|claude-code)$`)},

	// Portable extension manifest directories (.claude-plugin, .kimi-plugin) and curated third-party catalog disclosures.
	{path: "internal/extensions/", rule: "claude-", tokens: regexp.MustCompile(`^claude-plugin$`)},
	{path: "internal/extensions/places/places.go", rule: "kimi-", tokens: regexp.MustCompile(`^kimi-plugin$`)},
	{path: "internal/extensions/extension-catalog.json"},

	// Migration and session insights referencing the claude-code importer source identifier.
	{path: "internal/migrate/", rule: "claude-", tokens: regexp.MustCompile(`^claude-code$`)},
	{path: "internal/sessions/insights/insights_test.go", rule: "claude-", tokens: regexp.MustCompile(`^claude-code$`)},

	// Schema grammar tests and tokenizer specs referencing llama.cpp, GGUF tokenizer.ggml.model constants, and GPT-2 byte BPE.
	{path: "internal/tools/schema/schema_test.go", rule: "llama", tokens: regexp.MustCompile(`^llama$`)},
	{path: "pkg/tokenizers/gguf.go", rule: "llama", tokens: regexp.MustCompile(`^llama$`)},
	{path: "pkg/tokenizers/gguf.go", rule: "gpt-version", tokens: regexp.MustCompile(`^gpt2$`)},
	{path: "internal/tokenizers/pre_test.go", rule: "gpt-version", tokens: regexp.MustCompile(`^gpt2$`)},
	{path: "pkg/tokenizers/pattern/pattern.go", rule: "llama", tokens: regexp.MustCompile(`^llama$`)},
	{path: "pkg/tokenizers/text.go", rule: "gpt-", tokens: regexp.MustCompile(`^gpt-2$`)},

	// Non-model homonyms: Ogg/Opus audio codec in speech, media, and chat platforms, plus the Slack llama animal emoji.
	{path: "internal/speech/", rule: "opus", tokens: regexp.MustCompile(`^opus$`)},
	{path: "internal/plugins/defaults/speech/", rule: "opus", tokens: regexp.MustCompile(`^opus$`)},
	{path: "internal/mediacache/", rule: "opus", tokens: regexp.MustCompile(`^opus$`)},
	{path: "internal/gateway/", rule: "opus", tokens: regexp.MustCompile(`^opus$`)},
	{path: "internal/plugins/defaults/platforms/", rule: "opus", tokens: regexp.MustCompile(`^(?:opus|opus-in-ogg)$`)},
	{path: "internal/plugins/defaults/extensions/installed/service/voices.go", rule: "opus", tokens: regexp.MustCompile(`^opus$`)},
	{path: "internal/plugins/defaults/automation/kanban/notify/deliver.go", rule: "opus", tokens: regexp.MustCompile(`^opus$`)},
	{path: "internal/plugins/defaults/tools/files/tools/binary.go", rule: "opus", tokens: regexp.MustCompile(`^opus$`)},
	{path: "internal/plugins/defaults/platforms/slack/gateway/emoji.go", rule: "llama", tokens: regexp.MustCompile(`^llama$`)},
}

// neutralModuleRoot locates the repository root by walking upward from cwd until go.mod is found.
func neutralModuleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found in ancestor directories")
		}
		dir = parent
	}
}

// neutralAllowed reports whether a match for rule and lowercased token in relPath matches a narrow §3 allowlist entry.
func neutralAllowed(relPath, rule, lowerToken string) bool {
	for _, entry := range neutralAllowlist {
		if strings.HasSuffix(entry.path, "/") {
			if !strings.HasPrefix(relPath, entry.path) {
				continue
			}
		} else if relPath != entry.path {
			continue
		}
		if entry.rule != "" && entry.rule != rule {
			continue
		}
		if entry.tokens != nil && !entry.tokens.MatchString(lowerToken) {
			continue
		}
		return true
	}
	return false
}

// scanNeutral scans content line by line for real model-family names or model-ID prefixes violating RULES.md §3.1.
func scanNeutral(relPath, content string) []neutralHit {
	var hits []neutralHit
	for idx, line := range strings.Split(content, "\n") {
		if !neutralMaster.MatchString(line) {
			continue
		}
		trimmed := strings.TrimSpace(line)
		for _, rule := range neutralRules {
			for _, token := range rule.pattern.FindAllString(line, -1) {
				if neutralAllowed(relPath, rule.name, strings.ToLower(token)) {
					continue
				}
				hits = append(hits, neutralHit{
					path:  relPath,
					line:  idx + 1,
					rule:  rule.name,
					token: token,
					text:  trimmed,
				})
			}
		}
	}
	return hits
}

// TestNoHardcodedModelNamesInModule enforces RULES.md §3 across all Go, YAML, and JSON files under the module root.
func TestNoHardcodedModelNamesInModule(t *testing.T) {
	root := neutralModuleRoot(t)
	scanned := 0
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if path == root {
				return nil
			}
			base := entry.Name()
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			slashed := filepath.ToSlash(rel)
			if strings.HasPrefix(base, ".") || strings.HasPrefix(base, "_") ||
				base == "node_modules" || base == "vendor" || base == "dist" ||
				slashed == "dev" || slashed == "pkg/gen" {
				return filepath.SkipDir
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(entry.Name()))
		if ext != ".go" && ext != ".yaml" && ext != ".json" {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		slashed := filepath.ToSlash(rel)
		if slashed == "internal/models/neutral_test.go" {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		scanned++
		for _, hit := range scanNeutral(slashed, string(data)) {
			t.Errorf("%s:%d: real model name %q (rule %s): %s", hit.path, hit.line, hit.token, hit.rule, hit.text)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if scanned == 0 {
		t.Fatal("neutrality scan found zero files under module root")
	}
}

// TestNeutralScannerEnforcement verifies positive catches and narrow vendor self-identification exemptions.
func TestNeutralScannerEnforcement(t *testing.T) {
	flagged := []struct {
		path string
		line string
	}{
		{"internal/models/facts.go", `id := "gpt-4o"`},
		{"internal/models/facts.go", `id := "claude-3-sonnet"`},
		{"internal/models/facts.go", `id := "gemini-2.5-pro"`},
		{"internal/models/facts.go", `id := "o3-mini"`},
		{"internal/models/facts.go", `id := "deepseek-r1"`},
		{"internal/models/facts.go", `id := "glm-4.5"`},
		{"internal/models/facts.go", `id := "qwen3-32b"`},
		{"internal/models/facts.go", `id := "opus"`},
		{"internal/models/facts.go", `id := "haiku"`},
		{"internal/models/facts.go", `id := "acme-k2-thinking"`},
		{"internal/models/facts.go", `id := "whisper-1"`},
		{"internal/models/facts.go", `id := "tts-1"`},
		{"internal/plugins/defaults/modelproviders/anthropic/models/models.go", `id := "claude-3-5-sonnet"`},
		{"internal/plugins/defaults/modelproviders/anthropic/models/models.go", `id := "claude-opus-4"`},
		{"internal/plugins/defaults/transports/gemininative/transport/transport.go", `id := "gemini-2.5-flash"`},
		{"internal/plugins/defaults/modelproviders/llamacpp/engine/engine.go", `id := "llama-3.1-8b"`},
		{"internal/plugins/defaults/modelproviders/alibaba/provider/provider.go", `id := "qwen-max"`},
		{"internal/plugins/defaults/modelproviders/xai/provider/provider.go", `id := "grok-3"`},
		{"internal/plugins/defaults/modelproviders/kimicoding/provider/provider.go", `id := "kimi-k2"`},
		{"internal/plugins/defaults/speech/mistral/service/service.go", `id := "mistral-large"`},
		{"internal/speech/tts.go", `id := "opus-4"`},
		{"internal/plugins/defaults/modelproviders/anthropic/provider/provider.go", `aliases := []string{"claude-code", "claude-3-5-haiku"}`},
	}
	for _, tc := range flagged {
		if hits := scanNeutral(tc.path, tc.line); len(hits) == 0 {
			t.Errorf("scanNeutral(%q, %q) returned zero hits, want violation", tc.path, tc.line)
		}
	}

	allowed := []struct {
		path string
		line string
	}{
		{"internal/models/facts.go", `id := "vendor/model-a"`},
		{"internal/plugins/defaults/modelproviders/anthropic/provider/provider.go", `alias := "claude-code"`},
		{"internal/plugins/defaults/speech/mistral/config/config.go", `Name = "mistral"`},
		{"internal/plugins/defaults/modelproviders/llamacpp/engine/server.go", `bin := "llama-server"`},
		{"internal/plugins/defaults/transports/gemininative/transport/transport.go", `ua := "icebath (gemini-native)"`},
		{"internal/speech/audio.go", `// Opus transcodes source audio to Ogg Opus.`},
	}
	for _, tc := range allowed {
		if hits := scanNeutral(tc.path, tc.line); len(hits) > 0 {
			t.Errorf("scanNeutral(%q, %q) unexpectedly flagged %+v", tc.path, tc.line, hits)
		}
	}
}
