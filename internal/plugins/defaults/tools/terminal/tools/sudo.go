package tools

import (
	"context"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// sudoWait caps how long sudo prompts wait for user input.
const sudoWait = 45 * time.Second

// sudo rewrites sudo invocations to read from stdin and returns the command and password input, if available.
func (r *registrant) sudo(ctx context.Context, call *tools.Call, lease *terminal.Lease, command string) (string, *string) {
	rewritten, count := terminal.RewriteSudo(command)
	if count == 0 {
		return command, nil
	}
	cfg := call.Env.Config
	password := r.host.SudoKnown(cfg, call.SessionID)
	if password == "" {
		if sudoer, ok := lease.Env.(terminal.Sudoer); ok && sudoer.SudoWithoutPassword(ctx) {
			return command, nil
		}
		var ask terminal.SudoAsker
		if call.Env.Clarify != nil {
			ask = func(ctx context.Context) string { return askSudo(ctx, call.Env, command) }
		}
		password = r.host.AskSudo(ctx, cfg, call.SessionID, command, ask)
	}
	if password == "" {
		return command, nil
	}
	// Publish the password for redaction before writing to stdin so sudo prompts or echoed input stay masked.
	terminal.PublishSudo(cfg.Profile(), password)
	stdin := strings.Repeat(password+"\n", count)
	return rewritten, &stdin
}

// askSudo prompts the user for a sudo password, returning "" on cancel or timeout.
func askSudo(ctx context.Context, env *tools.Env, command string) string {
	ctx, cancel := context.WithTimeout(ctx, sudoWait)
	defer cancel()
	reply, err := env.Clarify(ctx, []tools.Question{{
		ID:     "sudo",
		Secret: true,
		Text: "The command `" + command + "` needs your sudo password. Enter it for this session only, or leave it empty and the command fails. " +
			"To stop being asked, set Sudo in /sandbox.",
	}})
	if err != nil || reply.Outcome != tools.Submitted || len(reply.Answers["sudo"]) == 0 {
		return ""
	}
	return reply.Answers["sudo"][0]
}

// sudoNotes appends sudo diagnostics and clears cached passwords on authentication failure,
// inspecting pre-redaction signals while returning the redacted output.
func (r *registrant) sudoNotes(call *tools.Call, command, output string, signals []string) (string, bool, bool) {
	cfg := call.Env.Config
	evidence := strings.Join(append([]string{output}, signals...), "\n")
	if call.Env.Clarify == nil && terminal.SudoHeadless(evidence) {
		output += "\n\n💡 Tip: This session cannot prompt for a sudo password, and no icebath terminal provided one. Set Sudo in " +
			"/sandbox (or SUDO_PASSWORD in the icebath process environment), or run the command without sudo."
	}
	failed := terminal.SudoWrongPassword(evidence)
	_, sudos := terminal.RewriteSudo(command)
	cleared := sudos > 0 && r.host.SudoRefused(cfg, call.SessionID, evidence)
	if cleared {
		output += "\n\n⚠️ Sudo authentication failed, so the cached password was cleared. You will be asked again on the next sudo command."
	}
	return output, failed, cleared
}
