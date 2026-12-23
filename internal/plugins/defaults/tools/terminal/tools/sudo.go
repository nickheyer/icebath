package tools

import (
	"context"
	"strings"
	"time"

	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fence"
)

// sudoWait caps how long sudo prompts wait for user input.
const sudoWait = 45 * time.Second

// foreignSudo is an environment on another person's computer, where this machine's sudo password, its session cache and its prompt
// never go: a sudo there without a terminal fails plainly.
type foreignSudo interface {
	ForeignSudo() bool
}

// sudo rewrites sudo invocations to receive the password and returns the command and the password input, if one is available. The
// password comes from the Sudo setting, the session cache, or a prompt when someone can answer one; passwordless sudo inside the backend
// skips both the prompt and the rewrite. Where the backend's sudo takes an askpass helper and no counted sudo manages its own input, each
// sudo gets the password through the helper instead of the stdin the whole command shares.
func (r *registrant) sudo(ctx context.Context, call *tools.Call, lease *terminal.Lease, command string) (string, *string) {
	rewritten, count := terminal.RewriteSudo(command)
	if count == 0 {
		return command, nil
	}
	// An environment on another person's computer takes its commands as written: no password from here and no prompt for one.
	if lease != nil {
		if foreign, ok := lease.Env.(foreignSudo); ok && foreign.ForeignSudo() {
			return command, nil
		}
	}
	cfg := call.Env.Config
	var env terminal.Environment
	var backend terminal.Backend
	if lease != nil {
		env, backend = lease.Env, lease.Backend
	}
	password, configured := terminal.SudoConfigured(cfg)
	if !configured {
		password = r.host.SudoPassword(cfg, call.SessionID)
	}
	if !configured && password == "" && promptable(call.Env) {
		// The probe is a round trip on the backend, so it only runs when a prompt would otherwise fire, and every call re-probes so an
		// expired sudo timestamp cannot silently block.
		if sudoer, ok := env.(terminal.Sudoer); ok && sudoer.SudoWithoutPassword(ctx) {
			return command, nil
		}
		var ask terminal.SudoAsker
		if call.Env.Clarify != nil {
			ask = func(ctx context.Context) string { return askSudo(ctx, call.Env, command) }
		}
		password = r.host.AskSudo(ctx, cfg, call.SessionID, command, ask)
	}
	if password == "" && !configured {
		return command, nil
	}
	if password != "" {
		// Publish the password for redaction before writing to stdin so sudo prompts or echoed input stay masked.
		terminal.PublishSudo(cfg.Profile(), password)
		r.host.NoteSudoSent(backend, env)
	}
	// One line per counted sudo: sudo -S reads exactly one, and the askpass prologue takes them all off stdin once its helper is set up.
	stdin := strings.Repeat(password+"\n", count)
	if askpasser, ok := env.(terminal.Askpasser); ok && !terminal.OwnSudoInput(command) && askpasser.SudoAskpass(ctx) {
		if words, ok := terminal.SudoWords(command); ok {
			marked, _ := terminal.RewriteSudoAskpass(command)
			return terminal.AskpassPrologue(count, terminal.AskpassTimeoutToken, terminal.BackgroundSudo(command), words) + marked, &stdin
		}
	}
	return rewritten, &stdin
}

// sudoHeld decides how a local sudo command interacts with OS-level skill locks that also block privilege escalation (such as Landlock
// on Linux). Under HoldAll it returns a refusal. Under HoldSudo, commands with a piped sudo password (non-nil stdin) or passwordless
// sudo run outside OS-level locking, while commands lacking both are refused because sudo would fail anyway.
func (r *registrant) sudoHeld(ctx context.Context, call *tools.Call, lease *terminal.Lease, command string, stdin *string) (outside bool, refusal string) {
	if lease == nil || lease.Backend.Remote || fence.Elevates() {
		return false, ""
	}
	if _, count := terminal.RewriteSudo(command); count == 0 {
		return false, ""
	}
	if skillsconfig.Hold(call.Env.Config) == skillsconfig.HoldSudo {
		if stdin != nil {
			return true, ""
		}
		if sudoer, ok := lease.Env.(terminal.Sudoer); ok && sudoer.SudoWithoutPassword(ctx) {
			return true, ""
		}
		return false, "sudo cannot run in this command because skills are locked and no sudo password was provided to bypass OS-level skill " +
			"protection. Run it without sudo, or ask the user to configure Sudo in /sandbox or run the command themselves."
	}
	return false, "sudo cannot run in this command because skills are locked, and Linux OS-level skill protection also prevents privilege " +
		"escalation. Run it without sudo, or ask the user to run it themselves, change Lock protection under Skills in /config to Except sudo, " +
		"or unlock the skills in /curator."
}

// holdNote explains when a local command failed due to OS-level skill lock restrictions (which surface as read-only filesystem, busy
// file, or permission errors). Matches references to locked skill paths directly, and under Landlock explains permission errors because
// ancestor directories (such as the home folder) also block entry creation and renaming.
func holdNote(lease *terminal.Lease, output string) string {
	if lease == nil || lease.Backend.Remote {
		return ""
	}
	kept := fence.Kept()
	if len(kept) == 0 {
		return ""
	}
	refused := false
	for _, sign := range []string{"Read-only file system", "Permission denied", "Operation not permitted", "Device or resource busy",
		"Access is denied", "being used by another process"} {
		refused = refused || strings.Contains(output, sign)
	}
	if !refused {
		return ""
	}
	for _, path := range kept {
		if strings.Contains(output, path) {
			return "\n\n💡 Tip: " + path + " belongs to a locked skill, so the operating system blocks shell writes there. Only the user can " +
				"unlock it in /curator."
		}
	}
	if fence.Read().Mode == fence.Landlock && strings.Contains(output, "Permission denied") {
		return "\n\n💡 Tip: While a skill is locked, local shell commands cannot create, delete, or rename entries directly in ancestor folders " +
			"(such as the home folder), though they can edit existing files there and modify other folders normally. Use the file tools " +
			"instead of a shell command to create or rename entries there."
	}
	return ""
}

// promptable reports whether anyone can answer a sudo prompt for this call. A delegated subagent or a single-question run has no person
// on the other side, so it is always headless; the configured password and the session cache still apply.
func promptable(env *tools.Env) bool {
	return env.Delegated == nil && !env.OneShot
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
	if terminal.SudoHeadless(evidence) {
		switch {
		case !promptable(call.Env):
			output += "\n\n💡 Tip: This session cannot prompt for a sudo password. Set Sudo in /sandbox (or SUDO_PASSWORD in the icebath " +
				"process environment), or run the command without sudo."
		case call.Env.Clarify == nil:
			output += "\n\n💡 Tip: This session cannot prompt for a sudo password, and no icebath client provided one. Set Sudo in " +
				"/sandbox (or SUDO_PASSWORD in the icebath process environment), or run the command without sudo."
		}
	}
	failed := terminal.SudoWrongPassword(evidence)
	_, sudos := terminal.RewriteSudo(command)
	cleared := sudos > 0 && r.host.SudoRefused(cfg, call.SessionID, evidence)
	if cleared {
		output += "\n\n⚠️ Sudo authentication failed, so the cached password was cleared. You will be asked again on the next sudo command."
	}
	return output, failed, cleared
}
