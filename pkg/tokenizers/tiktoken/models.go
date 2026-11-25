package tiktoken

import "strings"

// Encodings of OpenAI's models by name, as tiktoken's model.py gives them
var modelEncodings = map[string]string{
	"o1":                           "o200k_base",
	"o3":                           "o200k_base",
	"o4-mini":                      "o200k_base",
	"gpt-5":                        "o200k_base",
	"gpt-4.1":                      "o200k_base",
	"gpt-4o":                       "o200k_base",
	"gpt-4":                        "cl100k_base",
	"gpt-3.5-turbo":                "cl100k_base",
	"gpt-3.5":                      "cl100k_base",
	"gpt-35-turbo":                 "cl100k_base",
	"davinci-002":                  "cl100k_base",
	"babbage-002":                  "cl100k_base",
	"text-embedding-ada-002":       "cl100k_base",
	"text-embedding-3-small":       "cl100k_base",
	"text-embedding-3-large":       "cl100k_base",
	"text-davinci-003":             "p50k_base",
	"text-davinci-002":             "p50k_base",
	"text-davinci-001":             "r50k_base",
	"text-curie-001":               "r50k_base",
	"text-babbage-001":             "r50k_base",
	"text-ada-001":                 "r50k_base",
	"davinci":                      "r50k_base",
	"curie":                        "r50k_base",
	"babbage":                      "r50k_base",
	"ada":                          "r50k_base",
	"code-davinci-002":             "p50k_base",
	"code-davinci-001":             "p50k_base",
	"code-cushman-002":             "p50k_base",
	"code-cushman-001":             "p50k_base",
	"davinci-codex":                "p50k_base",
	"cushman-codex":                "p50k_base",
	"text-davinci-edit-001":        "p50k_edit",
	"code-davinci-edit-001":        "p50k_edit",
	"text-similarity-davinci-001":  "r50k_base",
	"text-similarity-curie-001":    "r50k_base",
	"text-similarity-babbage-001":  "r50k_base",
	"text-similarity-ada-001":      "r50k_base",
	"text-search-davinci-doc-001":  "r50k_base",
	"text-search-curie-doc-001":    "r50k_base",
	"text-search-babbage-doc-001":  "r50k_base",
	"text-search-ada-doc-001":      "r50k_base",
	"code-search-babbage-code-001": "r50k_base",
	"code-search-ada-code-001":     "r50k_base",
	"gpt2":                         "gpt2",
	"gpt-2":                        "gpt2",
}

// Encodings of OpenAI's models by the start of their names, in the order model.py tries them
var prefixEncodings = []struct{ prefix, encoding string }{
	{"o1-", "o200k_base"},
	{"o3-", "o200k_base"},
	{"o4-mini-", "o200k_base"},
	{"gpt-5", "o200k_base"},
	{"gpt-4.5-", "o200k_base"},
	{"gpt-4.1-", "o200k_base"},
	{"chatgpt-4o-", "o200k_base"},
	{"gpt-4o-", "o200k_base"},
	{"gpt-4-", "cl100k_base"},
	{"gpt-3.5-turbo-", "cl100k_base"},
	{"gpt-35-turbo-", "cl100k_base"},
	{"gpt-oss-", "o200k_harmony"},
	{"ft:gpt-4o", "o200k_base"},
	{"ft:gpt-4", "cl100k_base"},
	{"ft:gpt-3.5-turbo", "cl100k_base"},
	{"ft:davinci-002", "cl100k_base"},
	{"ft:babbage-002", "cl100k_base"},
}

// The encoding an OpenAI model reads text with, as tiktoken's encoding_name_for_model names it: the model's own name first, then the
// start of it
func ForModel(model string) (string, bool) {
	if encoding, ok := modelEncodings[model]; ok {
		return encoding, true
	}
	for _, p := range prefixEncodings {
		if strings.HasPrefix(model, p.prefix) {
			return p.encoding, true
		}
	}
	return "", false
}
