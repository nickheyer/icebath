package tools

import (
	"context"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
)

// Longest the user is waited on for a sudo password
const sudoWait = 45 * time.Second

// The command with each sudo it runs reading its password from stdin, and that stdin: the configured password, otherwise the one the
// session gave, otherwise one the user is asked for when sudo can't run without one, in the session where it has a place to ask, otherwise
// at the terminals of icebath. The command as it was when no password is had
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
	stdin := strings.Repeat(password+"\n", count)
	return rewritten, &stdin
}

// Asks the user for the sudo password, empty when they skip it, time runs out or nobody answers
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

// Output with what to do about a failed sudo, and whether sudo turned the password down and the session's one was forgotten for it
func (r *registrant) sudoNotes(call *tools.Call, command, output string) (string, bool, bool) {
	cfg := call.Env.Config
	if call.Env.Clarify == nil && terminal.SudoHeadless(output) {
		output += "\n\n💡 Tip: This session can't ask for a sudo password, and no icebath terminal provided one. Set Sudo in " +
			"/sandbox (or SUDO_PASSWORD in the environment icebath runs in), or run the command without sudo."
	}
	failed := terminal.SudoWrongPassword(output)
	_, sudos := terminal.RewriteSudo(command)
	cleared := sudos > 0 && r.host.SudoRefused(cfg, call.SessionID, output)
	if cleared {
		output += "\n\n⚠️ Sudo authentication failed, so the cached password was cleared. You will be asked again on the next sudo command."
	}
	return output, failed, cleared
}
