package shell

import (
	"regexp"
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Package runners, environment managers, and secret loaders that prepare an environment and execute a trailing command: npx, uvx, bunx,
// pnpx, command-running subcommands of npm/pnpm/yarn/bun/uv/pipx/poetry/hatch/pdm/rye/conda/nix/devbox/mise/asdf/direnv/pixi/bundle, and
// version managers. Multi-purpose tools are marked ordinary so only their command-running subcommands emit runs. Option tables list valued
// options and common flags, evaluating unlisted options both ways so wrapped commands stay visible.

// commandRun returns a Run for args[at:], or nil if at is past the end.
func commandRun(args []string, at int) []Run {
	if at >= len(args) {
		return nil
	}
	return []Run{{At: at, End: len(args)}}
}

// selfRun returns a Run starting at the subcommand word immediately before rest, positioned within args.
func selfRun(rest []string) []Run {
	return []Run{{At: -1, End: len(rest)}}
}

// lineRuns emits both an argument-vector run and a joined shell-text run for runners that pass a single line to a shell.
func lineRuns(words []string) []Run {
	if len(words) == 0 {
		return nil
	}
	return []Run{{At: 0, End: len(words)}, {Code: strings.Join(words, " "), Shell: true}}
}

// behind reads [options] [--] COMMAND [ARG...] under each reading of w and returns the command as an argument vector.
func behind(l Lexer, w wrapper, args []string) []Run {
	return readsThrough(l, w, args, func(rest []string, _ reading) []Run { return commandRun(rest, 0) })
}

// subcommand parses `PROGRAM [options] SUBCOMMAND [WORD...]` across all option readings of w, delegating the subcommand slice to next
// and mapping returned offsets back onto args.
func subcommand(l Lexer, w wrapper, args []string, next func(sub string, rest []string) []Run) []Run {
	return readsThrough(l, w, args, func(rest []string, _ reading) []Run {
		if len(rest) == 0 {
			return nil
		}
		return shiftRuns(next(rest[0], rest[1:]), 1)
	})
}

// gathered builds a Run from operands at idx: an argument vector if contiguous, or joined shell text if options are interleaved.
func gathered(args []string, idx []int) []Run {
	if len(idx) == 0 {
		return nil
	}
	if idx[len(idx)-1]-idx[0] == len(idx)-1 {
		return []Run{{At: idx[0], End: idx[len(idx)-1] + 1}}
	}
	words := make([]string, len(idx))
	for i, k := range idx {
		words[i] = args[k]
	}
	return []Run{{Code: Join(words...), Shell: true}}
}

// pythonRun parses Python runner invocations (uv run, pipx run): -m modules, script files, and '-' stdin execute under python, while other
// words execute directly as commands.
func pythonRun(words []string, module, script bool) []Run {
	if len(words) == 0 {
		return nil
	}
	lower := strings.ToLower(words[0])
	switch {
	case module:
		return []Run{{Code: "python -m " + Join(words...), Shell: true}}
	case script || lower == "-" || strings.HasSuffix(lower, ".py") || strings.HasSuffix(lower, ".pyw"):
		return []Run{{Code: "python " + Join(words...), Shell: true}}
	}
	return commandRun(words, 0)
}

// npm and npx option definitions (identical except for -p), listing valued options and common flags permitted anywhere before '--'.
var (
	npmLong = longs("call:", "package:", "workspace:", "prefix:", "script-shell:", "shell:", "cache:", "userconfig:", "globalconfig:",
		"registry:", "loglevel:", "tag:", "otp:", "scope:", "node-options:", "location:", "message:", "before:", "omit:", "include:",
		"install-strategy:", "access:", "depth:", "logs-dir:", "logs-max:", "node-arg:", "npm:", "yes", "no", "no-install", "ignore-existing",
		"always-spawn", "shell-auto-fallback", "workspaces", "include-workspace-root", "global", "force", "json", "long", "parseable",
		"silent", "quiet", "verbose", "offline", "prefer-offline", "prefer-online", "ignore-scripts", "foreground-scripts", "dry-run",
		"legacy-peer-deps", "strict-peer-deps", "audit", "fund", "progress", "if-present", "save", "save-dev", "save-exact",
		"save-optional", "save-prod", "save-peer", "no-save", "package-lock", "package-lock-only", "production", "all", "help", "usage",
		"version")
	npmOptions = wrapper{short: "c:w:C:m:L:ydqsgflavhHDEOPSB", long: npmLong, exact: true, permute: true,
		queries: []string{"--help", "--usage", "--version", "-h", "-H", "-v"}}
)

// npmShells emits runs for non-shell --script-shell executables, pairing them with -c command strings or emitting them standalone when the
// script body comes from package.json.
func npmShells(r reading, calls []string) []Run {
	var out []Run
	for _, program := range r.values("--script-shell", "--shell") {
		if _, known := ShellName(program); known || strings.TrimSpace(program) == "" {
			continue
		}
		if len(calls) == 0 {
			out = append(out, Run{Code: Join(program), Shell: true})
		}
		for _, code := range calls {
			out = append(out, Run{Code: Join(program, "-c", code), Shell: true})
		}
	}
	return out
}

// npmCalls extracts -c/--call command strings and custom script-shell executables from npm exec or npx invocations.
func npmCalls(r reading) []Run {
	var out []Run
	calls := r.values("-c", "--call")
	for _, code := range calls {
		if strings.TrimSpace(code) != "" {
			out = append(out, Run{Code: code, Shell: true})
		}
	}
	return append(out, npmShells(r, calls)...)
}

// npxRuns reads npx [options] [--] COMMAND [ARG...] and npx -c STRING: the command runs as an argument vector, and the string in a shell.
func npxRuns(_ Lexer, args []string, r reading) []Run {
	return append(npmCalls(r), commandRun(args, r.rest)...)
}

// npmRuns parses npm invocations with permuting options: exec/x run positional commands and -c/--call strings, `explore PACKAGE -- COMMAND`
// runs COMMAND in a shell, and `config set script-shell` configures the script runner. package.json scripts are handled by file-reading walks.
func npmRuns(_ Lexer, args []string, r reading) []Run {
	if len(r.operands) == 0 {
		return nil
	}
	words := make([]string, len(r.operands))
	for i, k := range r.operands {
		words[i] = args[k]
	}
	switch words[0] {
	case "exec", "x":
		return append(npmCalls(r), gathered(args, r.operands[1:])...)
	case "explore":
		out := npmShells(r, nil)
		if len(words) > 2 {
			out = append(out, Run{Code: strings.Join(words[2:], " "), Shell: true})
		}
		return out
	case "config", "c", "set":
		return append(npmShells(r, nil), scriptShellSet(words)...)
	}
	return npmShells(r, nil)
}

// scriptShellSet returns the program a config set script-shell VALUE or script-shell=VALUE among words makes every later script run
// under, unless it is a shell.
func scriptShellSet(words []string) []Run {
	var out []Run
	for i, word := range words {
		key, value, inline := strings.Cut(word, "=")
		if key != "script-shell" {
			continue
		}
		if !inline && i+1 < len(words) {
			value = words[i+1]
		}
		if _, known := ShellName(value); !known && strings.TrimSpace(value) != "" {
			out = append(out, Run{Code: Join(value), Shell: true})
		}
	}
	return out
}

// pnpm options (valid before or directly after the subcommand) and non-executing subcommands. -c/--shell-mode runs commands via a shell.
var (
	pnpmOptions = wrapper{short: "+C:F:wrcshvPDOEgL", long: longs("dir:", "filter:", "filter-prod:", "package:", "reporter:",
		"loglevel:", "workspace-concurrency:", "resume-from:", "use-node-version:", "script-shell:", "prefix:", "store-dir:",
		"virtual-store-dir:", "global-dir:", "registry:", "test-pattern:", "changed-files-ignore-pattern:", "allow-build:", "npm-path:",
		"node-linker:", "cpu:", "os:", "libc:", "recursive", "shell-mode", "workspace-root", "silent", "stream", "parallel", "if-present",
		"no-bail", "bail", "aggregate-output", "reverse", "sort", "no-sort", "sequential", "color", "no-color", "use-stderr",
		"ignore-workspace", "include-workspace-root", "frozen-lockfile", "offline", "prefer-offline", "global", "prod", "dev",
		"shell-emulator", "enable-pre-post-scripts", "ignore-scripts", "report-summary", "help", "version"), exact: true,
		queries: []string{"--help", "--version", "-h", "-v"}}
	pnpmCommands = strs.Set("add", "approve-builds", "audit", "bin", "cache", "cat-file", "cat-index", "ci", "config", "c", "get", "set",
		"create", "dedupe", "deploy", "doctor", "env", "fetch", "find-hash", "help", "i", "ignored-builds", "import", "info", "init",
		"install", "install-test", "it", "licenses", "link", "ln", "list", "ls", "ll", "la", "login", "logout", "outdated", "pack", "patch",
		"patch-commit", "patch-remove", "pkg", "prune", "publish", "rebuild", "rb", "remove", "rm", "uninstall", "un", "restart", "root",
		"run", "run-script", "search", "self-update", "server", "setup", "show", "view", "start", "stop", "store", "test", "t", "tst",
		"unlink", "dislink", "update", "up", "upgrade", "why", "whoami", "dist-tag", "completion", "install-completion", "lock", "sync",
		"download", "freeze")
)

// pnpmCommand reads the command words of pnpm dlx or exec: an argument vector, or with shell mode the words joined for a shell.
func pnpmCommand(words []string, shellMode bool) []Run {
	switch {
	case len(words) == 0:
		return nil
	case shellMode:
		return []Run{{Code: strings.Join(words, " "), Shell: true}}
	}
	return commandRun(words, 0)
}

// pnpxRuns reads pnpx, which is pnpm dlx: [options] [--] COMMAND [ARG...].
func pnpxRuns(_ Lexer, args []string, r reading) []Run {
	return append(npmShells(r, nil), shiftRuns(pnpmCommand(args[r.rest:], r.has("-c", "--shell-mode")), r.rest)...)
}

// pnpmRuns parses pnpm: dlx and exec run trailing commands, recursive/multi/m recurse into pnpm subcommands, and unrecognized first words
// run either a project script or an executable directly.
func pnpmRuns(l Lexer, args []string, _ reading) []Run {
	return readsThrough(l, pnpmOptions, args, func(rest []string, before reading) []Run {
		if len(rest) == 0 {
			return nil
		}
		out := npmShells(before, nil)
		switch sub := rest[0]; {
		case sub == "dlx" || sub == "exec":
			return append(out, shiftRuns(readsThrough(l, pnpmOptions, rest[1:], func(words []string, after reading) []Run {
				return append(npmShells(after, nil), pnpmCommand(words, before.has("-c", "--shell-mode") || after.has("-c", "--shell-mode"))...)
			}), 1)...)
		case sub == "recursive" || sub == "multi" || sub == "m":
			return append(out, shiftRuns(pnpmRuns(l, rest[1:], reading{}), 1)...)
		case sub == "config" || sub == "c" || sub == "set":
			return append(out, scriptShellSet(rest)...)
		case pnpmCommands[sub]:
			return out
		}
		return append(out, pnpmCommand(rest, before.has("-c", "--shell-mode"))...)
	})
}

// yarn options including flags used by dlx and workspaces foreach.
var yarnOptions = wrapper{short: "+p:j:sqvhARWitn", long: longs("cwd:", "package:", "jobs:", "from:", "include:", "exclude:", "mutex:",
	"use-yarnrc:", "modules-folder:", "cache-folder:", "registry:", "network-timeout:", "network-concurrency:", "emoji:", "link-folder:",
	"global-folder:", "https-proxy:", "proxy:", "otp:", "script-shell:", "silent", "quiet", "verbose", "json", "no-progress", "prod",
	"frozen-lockfile", "non-interactive", "prefer-offline", "offline", "ignore-scripts", "ignore-engines", "check-files", "pure-lockfile",
	"no-lockfile", "all", "recursive", "worktree", "parallel", "interlaced", "topological", "topological-dev", "no-private", "dry-run",
	"help", "version"), exact: true, queries: []string{"--help", "--version", "-h", "-v"}}

// yarnRuns parses yarn: exec/dlx run trailing commands, node runs node, workspace/workspaces foreach recurse into yarn subcommands, and
// `config set script-shell` sets the script runner. Project scripts and package binaries are handled by file-reading walks.
func yarnRuns(l Lexer, args []string, _ reading) []Run {
	return readsThrough(l, yarnOptions, args, func(rest []string, before reading) []Run {
		if len(rest) == 0 {
			return nil
		}
		out := npmShells(before, nil)
		switch rest[0] {
		case "exec", "dlx":
			return append(out, shiftRuns(behind(l, yarnOptions, rest[1:]), 1)...)
		case "node":
			return append(out, commandRun(rest, 0)...)
		case "workspace":
			if len(rest) > 2 {
				return append(out, shiftRuns(yarnRuns(l, rest[2:], reading{}), 2)...)
			}
		case "workspaces":
			if len(rest) > 1 && rest[1] == "foreach" {
				return append(out, shiftRuns(readsThrough(l, yarnOptions, rest[2:], func(words []string, _ reading) []Run {
					return yarnRuns(l, words, reading{})
				}), 2)...)
			}
		case "config":
			return append(out, scriptShellSet(rest)...)
		}
		return out
	})
}

// bun and bunx options along with built-in bun subcommands. Unrecognized first words resolve to project scripts, files, or binaries.
var (
	bunOptions = wrapper{short: "+p:r:c:F:e:d:l:bihv", long: longs("package:", "preload:", "require:", "import:", "config:", "filter:",
		"cwd:", "env-file:", "shell:", "elide-lines:", "install:", "port:", "conditions:", "main-fields:", "extension-order:",
		"tsconfig-override:", "define:", "loader:", "eval:", "print:", "jsx-factory:", "jsx-fragment:", "jsx-import-source:", "jsx-runtime:",
		"title:", "console-depth:", "bun", "watch", "hot", "smol", "if-present", "silent", "no-install", "verbose", "prefer-offline",
		"prefer-latest", "no-clear-screen", "expose-gc", "no-deprecation", "throw-deprecation", "zero-fill-buffers", "revision", "help",
		"version"), exact: true, queries: []string{"--help", "--version", "--revision", "-h", "-v"}}
	bunCommands = strs.Set("test", "repl", "install", "i", "add", "a", "remove", "rm", "update", "outdated", "link", "unlink", "publish",
		"patch", "patch-commit", "pm", "info", "why", "audit", "build", "init", "create", "c", "upgrade", "completions", "discord", "help",
		"getcompletes", "ci", "list", "ls", "pkg", "view", "show", "search", "sync", "lock", "download", "freeze", "uninstall", "up",
		"feedback")
)

// bunRuns parses bun: x and run execute trailing commands (run falling back from scripts/files to binaries), exec passes words to bun's
// shell, and unrecognized first words behave like run.
func bunRuns(l Lexer, args []string, _ reading) []Run {
	return subcommand(l, bunOptions, args, func(sub string, rest []string) []Run {
		switch {
		case sub == "x" || sub == "run":
			return behind(l, bunOptions, rest)
		case sub == "exec":
			if len(rest) > 0 {
				return []Run{{Code: strings.Join(rest, " "), Shell: true}}
			}
			return nil
		case bunCommands[sub]:
			return nil
		}
		return selfRun(rest)
	})
}

// uv global, run, and tool run options (shared with uvx).
var uvOptions = wrapper{short: "+p:w:i:f:P:C:c:b:msqvnUhV", long: longs("from:", "with:", "with-editable:", "with-requirements:",
	"constraints:", "overrides:", "build-constraints:", "python:", "python-platform:", "python-preference:", "project:", "directory:",
	"env-file:", "extra:", "no-extra:", "group:", "no-group:", "only-group:", "package:", "index:", "default-index:", "index-url:",
	"extra-index-url:", "find-links:", "upgrade-package:", "reinstall-package:", "refresh-package:", "index-strategy:",
	"keyring-provider:", "resolution:", "prerelease:", "fork-strategy:", "exclude-newer:", "exclude-newer-package:", "config-setting:",
	"config-settings-package:", "no-build-isolation-package:", "no-build-package:", "no-binary-package:", "link-mode:", "cache-dir:",
	"color:", "allow-insecure-host:", "config-file:", "torch-backend:", "module", "script", "gui-script", "isolated", "no-env-file",
	"no-index", "upgrade", "reinstall", "pre", "no-build-isolation", "compile-bytecode", "no-sources", "no-build", "no-binary", "refresh",
	"no-cache", "managed-python", "no-managed-python", "no-python-downloads", "native-tls", "offline", "no-progress", "no-config", "quiet",
	"verbose", "all-extras", "no-dev", "only-dev", "no-default-groups", "all-groups", "no-editable", "inexact", "exact", "all-packages",
	"no-project", "locked", "frozen", "active", "no-sync", "show-resolution", "lfs", "help", "version"), exact: true,
	queries: []string{"--help", "--version", "-h", "-V"}}

// uvRuns parses uv: `uv run` executes trailing commands, scripts, or python modules, and `uv tool run` (uvx) executes a package binary.
func uvRuns(l Lexer, args []string, _ reading) []Run {
	return subcommand(l, uvOptions, args, func(sub string, rest []string) []Run {
		switch {
		case sub == "run":
			return readsThrough(l, uvOptions, rest, func(words []string, r reading) []Run {
				return pythonRun(words, r.has("-m", "--module"), r.has("-s", "--script", "--gui-script"))
			})
		case sub == "tool" && len(rest) > 0 && (rest[0] == "run" || rest[0] == "uvx"):
			return shiftRuns(behind(l, uvOptions, rest[1:]), 1)
		}
		return nil
	})
}

// Option definitions for Python project tools that execute commands inside project environments.
var (
	pipxOptions = wrapper{short: "+i:qvhe", long: longs("spec:", "python:", "pip-args:", "index-url:", "with:", "path", "no-cache",
		"pypackages", "system-site-packages", "editable", "fetch-missing-python", "verbose", "quiet", "global", "help", "version"),
		exact: true, queries: []string{"--help", "--version", "-h"}}
	poetryOptions = wrapper{short: "+C:P:vqnVh", long: longs("directory:", "project:", "no-plugins", "no-cache", "ansi", "no-ansi",
		"no-interaction", "verbose", "quiet", "version", "help"), exact: true, queries: []string{"--help", "--version", "-h", "-V"}}
	hatchOptions = wrapper{short: "+e:p:i:x:f:vqh", long: longs("env:", "project:", "data-dir:", "cache-dir:", "config:", "include:",
		"exclude:", "filter:", "color", "no-color", "interactive", "no-interactive", "force-continue", "ignore-compat", "verbose", "quiet",
		"version", "help"), exact: true, queries: []string{"--help", "--version", "-h"}}
	pdmOptions = wrapper{short: "+c:p:k:L:vqgsljnIVh", long: longs("config:", "project:", "skip:", "venv:", "lockfile:", "global",
		"site-packages", "list", "json", "recreate", "verbose", "quiet", "non-interactive", "ignore-python", "no-cache", "version", "help"),
		exact: true, queries: []string{"--list", "--help", "--version", "-l", "-h", "-V"}}
	ryeOptions = wrapper{short: "+lvqh", long: longs("pyproject:", "env-file:", "list", "verbose", "quiet", "help", "version"), exact: true,
		queries: []string{"--list", "--help", "--version", "-l", "-h"}}
	condaOptions = wrapper{short: "+n:p:a:e:r:dvqh", long: longs("name:", "prefix:", "cwd:", "attach:", "env:", "label:", "root-prefix:",
		"rc-file:", "log-level:", "dev", "debug-wrapper-scripts", "no-capture-output", "live-stream", "detach", "clean-env", "verbose",
		"quiet", "json", "yes", "offline", "dry-run", "no-rc", "no-env", "help", "version"), exact: true,
		queries: []string{"--help", "--version", "-h"}}
	pixiOptions = wrapper{short: "+e:s:w:c:p:xnvqhV", long: longs("manifest-path:", "environment:", "spec:", "with:", "channel:",
		"platform:", "auth-file:", "pypi-keyring-provider:", "concurrent-downloads:", "concurrent-solves:", "color:", "frozen", "locked",
		"no-install", "no-lockfile-update", "clean-env", "skip-deps", "executable", "dry-run", "tls-no-verify", "force-reinstall",
		"revalidate", "force-activate", "no-progress", "list", "verbose", "quiet", "help", "version"), exact: true,
		queries: []string{"--list", "--help", "--version", "-h", "-V"}}
)

// pipxRuns parses `pipx run [options] APP [ARG...]`, executing a package binary or running a script under python.
func pipxRuns(l Lexer, args []string, _ reading) []Run {
	return subcommand(l, pipxOptions, args, func(sub string, rest []string) []Run {
		if sub != "run" {
			return nil
		}
		return readsThrough(l, pipxOptions, rest, func(words []string, r reading) []Run { return pythonRun(words, false, r.has("--path")) })
	})
}

// runSubcommand builds a runner parser for tools with a `run` subcommand (such as poetry run, pdm run, rye run, and conda run).
func runSubcommand(w wrapper) func(Lexer, []string, reading) []Run {
	return func(l Lexer, args []string, _ reading) []Run {
		return subcommand(l, w, args, func(sub string, rest []string) []Run {
			if sub != "run" {
				return nil
			}
			return behind(l, w, rest)
		})
	}
}

// hatchCommand reads the words hatch run runs: a first word may name environments before a colon (test:pytest, +py=3.12:pytest), which
// leaves the command after it.
func hatchCommand(words []string, _ reading) []Run {
	if len(words) == 0 {
		return nil
	}
	prefix, command, found := strings.Cut(words[0], ":")
	switch {
	case !found || strings.ContainsAny(prefix, `/\`) || strings.HasPrefix(command, `\`) || strings.HasPrefix(command, "/"):
		return commandRun(words, 0)
	case command == "":
		return commandRun(words, 1)
	}
	return []Run{{Code: Join(append([]string{command}, words[1:]...)...), Shell: true}}
}

// hatchRuns reads hatch run and hatch env run, which run the command after their options in the environments they name.
func hatchRuns(l Lexer, args []string, _ reading) []Run {
	return subcommand(l, hatchOptions, args, func(sub string, rest []string) []Run {
		switch {
		case sub == "run":
			return readsThrough(l, hatchOptions, rest, hatchCommand)
		case sub == "env" && len(rest) > 0 && rest[0] == "run":
			return shiftRuns(readsThrough(l, hatchOptions, rest[1:], hatchCommand), 1)
		}
		return nil
	})
}

// pixiRuns parses pixi: `pixi run` passes the task or command to pixi's shell, and `pixi exec` runs a command in a temporary environment.
func pixiRuns(l Lexer, args []string, _ reading) []Run {
	return subcommand(l, pixiOptions, args, func(sub string, rest []string) []Run {
		switch sub {
		case "run", "r":
			return readsThrough(l, pixiOptions, rest, func(words []string, _ reading) []Run { return lineRuns(words) })
		case "exec", "x":
			return behind(l, pixiOptions, rest)
		}
		return nil
	})
}

// nix option arities (0, 1, or 2 following words). Unlisted options are evaluated as taking 0 or 1 word.
var (
	nixTwo = strs.Set("--option", "--arg", "--argstr", "--override-input", "--override-flake", "--redirect", "--set-env-var")
	nixOne = strs.Set("--extra-experimental-features", "--experimental-features", "--log-format", "-j", "--max-jobs", "--cores", "-I",
		"--include", "--update-input", "--inputs-from", "--reference-lock-file", "--output-lock-file", "--profile", "-k", "--keep", "-u",
		"--unset", "--keep-env-var", "--unset-env-var", "--eval-store", "--store", "--expr", "-f", "--file", "--access-tokens",
		"--substituters", "--extra-substituters", "--trusted-public-keys", "--extra-trusted-public-keys", "--system", "--builders", "-o",
		"--out-link", "--phase")
	nixNone = strs.Set("--impure", "--pure-eval", "--refresh", "--offline", "--no-net", "-L", "--print-build-logs",
		"--accept-flake-config", "--no-write-lock-file", "--no-update-lock-file", "--recreate-lock-file", "--commit-lock-file",
		"--no-registries", "--show-trace", "-v", "--verbose", "--quiet", "--debug", "--repair", "--keep-going", "--keep-failed",
		"--fallback", "--ignore-environment", "-i", "--ignore-env", "--no-link", "--print-out-paths", "--json", "--rebuild", "--help",
		"--version", "--no-substitute", "--dry-run", "--stdin")
)

// nixStart marks a candidate index for the first positional nix operand and records whether an option guess was needed.
type nixStart struct {
	at    int
	guess bool
}

// nixFirst finds every candidate position for the first operand in args[from:to] using nixArity.
func nixFirst(l Lexer, args []string, from, to int) []nixStart {
	var out []nixStart
	seen := map[int]bool{}
	pending := []nixStart{{from, false}}
	for len(pending) > 0 {
		s := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		if s.at >= to || seen[s.at] {
			continue
		}
		seen[s.at] = true
		l.spend(1)
		switch word := args[s.at]; {
		case word == "-" || !strings.HasPrefix(word, "-"):
			out = append(out, s)
		case strings.Contains(word, "=") || nixNone[word]:
			pending = append(pending, nixStart{s.at + 1, s.guess})
		case nixTwo[word]:
			pending = append(pending, nixStart{s.at + 3, s.guess})
		case nixOne[word]:
			pending = append(pending, nixStart{s.at + 2, s.guess})
		default:
			pending = append(pending, nixStart{s.at + 2, true}, nixStart{s.at + 1, true})
		}
	}
	return out
}

// nixProgram extracts the executable name from a nix run installable (the final attribute after '#', like bash in nixpkgs#bash), or "".
func nixProgram(installable string) string {
	_, attr, found := strings.Cut(installable, "#")
	if !found {
		return ""
	}
	attr, _, _ = strings.Cut(attr, "^")
	return strings.Trim(attr[strings.LastIndexByte(attr, '.')+1:], `"`)
}

// nixRuns reads nix run, shell and develop: -c or --command runs the words after it, and nix run INSTALLABLE -- ARG... runs the program
// the installable names with those arguments.
func nixRuns(l Lexer, args []string, _ reading) []Run {
	var out []Run
	for _, sub := range nixFirst(l, args, 0, len(args)) {
		name := args[sub.at]
		if name != "run" && name != "shell" && name != "develop" {
			continue
		}
		dash := len(args)
		first := true
		for i := sub.at + 1; i < len(args); i++ {
			if args[i] == "--" {
				dash = i
				break
			}
			if args[i] == "-c" || args[i] == "--command" {
				if i+1 < len(args) {
					out = append(out, Run{At: i + 1, End: len(args), Guess: sub.guess || !first})
				}
				first = false
			}
		}
		if name != "run" || !first {
			continue
		}
		for _, installable := range nixFirst(l, args, sub.at+1, dash) {
			if program := nixProgram(args[installable.at]); program != "" {
				words := append([]string{program}, args[min(dash+1, len(args)):]...)
				out = append(out, Run{Code: Join(words...), Shell: true, Guess: sub.guess || installable.guess})
			}
		}
	}
	return out
}

// nixShellRuns parses nix-shell --run and --command shell strings.
func nixShellRuns(_ Lexer, args []string, _ reading) []Run {
	var out []Run
	for i := 0; i < len(args); i++ {
		name, value, inline := strings.Cut(args[i], "=")
		if name != "--run" && name != "--command" {
			continue
		}
		if !inline {
			if i+1 >= len(args) {
				break
			}
			i++
			value = args[i]
		}
		if strings.TrimSpace(value) != "" {
			out = append(out, Run{Code: value, Shell: true})
		}
	}
	return out
}

// Option definitions for environment and version managers that execute wrapped commands.
var (
	devboxOptions = wrapper{short: "+c:e:qlh", long: longs("config:", "env:", "env-file:", "environment:", "pure", "quiet", "list",
		"all-projects", "omit-nix-env", "recompute", "help"), exact: true, queries: []string{"--list", "--help", "-l", "-h"}}
	miseOptions = wrapper{short: "+C:E:j:c:qvyhV", long: longs("cd:", "env:", "jobs:", "command:", "log-level:", "output:", "raw",
		"quiet", "silent", "verbose", "yes", "no-config", "timings", "no-timings", "help", "version"), exact: true,
		queries: []string{"--help", "--version", "-h", "-V"}}
	miseExec      = wrapper{short: miseOptions.short, long: miseOptions.long, exact: true, permute: true, queries: miseOptions.queries}
	bundleOptions = wrapper{short: "+rVh", long: longs("gemfile:", "retry:", "keep-file-descriptors", "no-keep-file-descriptors",
		"no-color", "verbose", "help", "version"), exact: true, queries: []string{"--help", "--version", "-h"}}
	rustupOptions = wrapper{short: "+vqhV", long: longs("install", "no-self-update", "verbose", "quiet", "help", "version"), exact: true,
		queries: []string{"--help", "--version", "-h", "-V"}}
	voltaOptions = wrapper{short: "+vh", long: longs("node:", "npm:", "yarn:", "pnpm:", "env:", "bundled-npm", "no-yarn", "no-pnpm",
		"verbose", "very-verbose", "quiet", "help", "version"), exact: true, queries: []string{"--help", "--version", "-h", "-v"}}
	fnmOptions = wrapper{short: "+hV", long: longs("using:", "fnm-dir:", "node-dist-mirror:", "log-level:", "arch:",
		"version-file-strategy:", "corepack-enabled", "resolve-engines", "help", "version"), exact: true,
		queries: []string{"--help", "--version", "-h", "-V"}}
	dotenvxOptions = wrapper{short: "+f:e:", long: longs("env-file:", "env:", "convention:", "log-level:", "ignore:", "overload", "strict",
		"quiet", "verbose", "debug", "help", "version"), exact: true, queries: []string{"--help", "--version"}}
)

// devboxRuns parses `devbox run` and `devbox global run`, passing the script or command after options to a shell.
func devboxRuns(l Lexer, args []string, _ reading) []Run {
	line := func(words []string, _ reading) []Run { return lineRuns(words) }
	return subcommand(l, devboxOptions, args, func(sub string, rest []string) []Run {
		switch {
		case sub == "run":
			return readsThrough(l, devboxOptions, rest, line)
		case sub == "global" && len(rest) > 0 && rest[0] == "run":
			return shiftRuns(readsThrough(l, devboxOptions, rest[1:], line), 1)
		}
		return nil
	})
}

// miseRuns parses `mise exec` (and x), where commands follow '--' and -c/--command passes a shell string. `mise run` tasks come from project files.
func miseRuns(l Lexer, args []string, _ reading) []Run {
	return subcommand(l, miseOptions, args, func(sub string, rest []string) []Run {
		if sub != "exec" && sub != "x" {
			return nil
		}
		return readsThrough(l, miseExec, rest, func(words []string, r reading) []Run {
			var out []Run
			for _, code := range r.values("-c", "--command") {
				if strings.TrimSpace(code) != "" {
					out = append(out, Run{Code: code, Shell: true})
				}
			}
			return append(out, commandRun(words, 0)...)
		})
	})
}

// execSubcommand builds a runner parser for tools where named subcommands execute commands after options in w and skip operands
// (such as asdf exec, direnv exec DIR, bundle exec, rustup run TOOLCHAIN, volta run, and fnm exec).
func execSubcommand(w wrapper, skip int, names ...string) func(Lexer, []string, reading) []Run {
	return func(l Lexer, args []string, _ reading) []Run {
		return subcommand(l, w, args, func(sub string, rest []string) []Run {
			for _, name := range names {
				if sub == name {
					return readsThrough(l, w, rest, func(words []string, _ reading) []Run { return commandRun(words, skip) })
				}
			}
			return nil
		})
	}
}

// asdfRuns reads asdf exec COMMAND [ARG...], and asdf env COMMAND [UTILITY [ARG...]], which runs the utility with the command's
// environment.
func asdfRuns(l Lexer, args []string, _ reading) []Run {
	return subcommand(l, wrapper{}, args, func(sub string, rest []string) []Run {
		switch sub {
		case "exec":
			return commandRun(rest, 0)
		case "env":
			return commandRun(rest, 1)
		}
		return nil
	})
}

// dotenvRuns parses dotenv invocations, handling both direct options before the command and the `dotenv run` subcommand form.
func dotenvRuns(_ Lexer, args []string, r reading) []Run {
	at := r.rest
	if at >= len(args) {
		return nil
	}
	if args[at] != "run" {
		return commandRun(args, at)
	}
	after := at + 1
	for after < len(args) && strings.HasPrefix(args[after], "--") && args[after] != "--" {
		after++
	}
	if after < len(args) && args[after] == "--" {
		after++
	}
	out := commandRun(args, after)
	return append(out, Run{At: at, End: len(args), Guess: len(out) > 0})
}

// dashRuns parses runners where wrapped commands follow '--' after subcommands and options (doppler run, op run, aws-vault exec, chamber exec),
// plus --command shell strings.
func dashRuns(_ Lexer, args []string, _ reading) []Run {
	var out []Run
	for i, word := range args {
		if word == "--" {
			return append(out, commandRun(args, i+1)...)
		}
		if name, value, inline := strings.Cut(word, "="); name == "--command" {
			if !inline && i+1 < len(args) {
				value = args[i+1]
			}
			if strings.TrimSpace(value) != "" {
				out = append(out, Run{Code: value, Shell: true})
			}
		}
	}
	return out
}

// setarch's options, which linux32, linux64 and its other names read too.
var setarchOptions = wrapper{short: "+hVv3BFILRSTXZ", long: longs("addr-no-randomize", "fdpic-funcptrs", "mmap-page-zero",
	"addr-compat-layout", "read-implies-exec", "32bit", "short-inode", "whole-seconds", "sticky-timeouts", "3gb", "4gb", "uname-2.6",
	"verbose", "list", "show?", "help", "version"), queries: []string{"--list", "--show", "--help", "--version", "-h", "-V"}}

// setarchRuns reads setarch [ARCH] [options] [PROGRAM [ARG...]]: with options first the architecture was left out and the first
// operand is the program, and otherwise the first word is the architecture, with the options and the program after it, or else the
// program itself.
func setarchRuns(l Lexer, args []string, r reading) []Run {
	if r.rest > 0 || len(args) == 0 {
		return commandRun(args, r.rest)
	}
	return append(shiftRuns(behind(l, setarchOptions, args[1:]), 1), Run{At: 0, End: len(args), Guess: true})
}

// entrRuns parses `entr [options] UTILITY [ARG...]`, where -s passes the first operand to a shell.
func entrRuns(_ Lexer, args []string, r reading) []Run {
	if r.rest >= len(args) {
		return nil
	}
	if r.has("-s") {
		return []Run{{Code: args[r.rest], Shell: true}}
	}
	return commandRun(args, r.rest)
}

// watchexecRuns parses `watchexec [options] [--] COMMAND [ARG...]`, joining words for a shell unless shell execution is disabled.
func watchexecRuns(_ Lexer, args []string, r reading) []Run {
	return shiftRuns(lineRuns(args[r.rest:]), r.rest)
}

// scriptShorthand matches concurrently operands referencing a project script (such as npm:build).
var scriptShorthand = regexp.MustCompile(`^(npm|pnpm|yarn|bun|node|deno):(\S+)$`)

// stringRuns parses runners treating each positional operand as a shell command (hyperfine, concurrently), guessing when a word might be
// an option value and expanding concurrently shorthands (npm:NAME -> npm run NAME, node:NAME -> node --run NAME, deno:NAME -> deno task NAME).
func stringRuns(_ Lexer, args []string, _ reading) []Run {
	var out []Run
	for i, word := range args {
		if word == "" || strings.HasPrefix(word, "-") {
			continue
		}
		if m := scriptShorthand.FindStringSubmatch(word); m != nil {
			switch m[1] {
			case "node":
				word = "node --run " + Join(m[2])
			case "deno":
				word = "deno task " + Join(m[2])
			default:
				word = m[1] + " run " + Join(m[2])
			}
		}
		valued := i > 0 && strings.HasPrefix(args[i-1], "-") && args[i-1] != "--" && !strings.Contains(args[i-1], "=")
		out = append(out, Run{Code: word, Shell: true, Guess: valued})
	}
	return out
}

// nodemonRuns parses nodemon -x/--exec command strings that replace node on file changes.
func nodemonRuns(_ Lexer, args []string, _ reading) []Run {
	var out []Run
	for i := 0; i < len(args); i++ {
		name, value, inline := strings.Cut(args[i], "=")
		if name == "--" {
			break
		}
		if name != "--exec" && name != "-x" {
			continue
		}
		if !inline {
			if i+1 >= len(args) {
				break
			}
			i++
			value = args[i]
		}
		if strings.TrimSpace(value) != "" {
			out = append(out, Run{Code: value, Shell: true})
		}
	}
	return out
}
