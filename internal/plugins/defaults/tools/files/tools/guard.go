package tools

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Unwritable refuses another plugin tool's write to a local path, such as text_to_speech's output file: the protected paths, and the SSH
// client config, which the file tools write only after approval.
func (r *registrant) Unwritable(cfg *config.Config, path string) string {
	o := &ops{r: r, cfg: cfg, host: true}
	if refusal := o.denied(path, "Write", false); refusal != "" {
		return refusal
	}
	if at := o.asked(path, path); at >= 0 {
		return "Write denied: '" + path + "' is the user's " + askedWrites[at].noun + ", which is written only once the user approves it."
	}
	return ""
}

// Unreadable refuses when another plugin's tool reads a local path, such as a recording that a transcription uploads.
func (r *registrant) Unreadable(cfg *config.Config, path string) string {
	o := &ops{r: r, cfg: cfg, host: true}
	return o.readBlock(path, fsx.Resolved(o.hostTilde(path)))
}
