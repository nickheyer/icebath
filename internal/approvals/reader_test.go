package approvals

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/lotekrelay/icebath/v2/internal/approvals/detect"
	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// Payloads every spelling carries: two the hardline rules refuse and the runtime self-protection floor never does, and one only the
// user's Blocked rule git push --force* refuses.
var readerPayloads = []string{"mkfs.ext4 /dev/sda1", "shutdown -h now", "git push --force x"}

// q quotes a payload as one shell word.
func q(p string) string {
	return shell.Join(p)
}

// psEncoded returns text as a PowerShell -EncodedCommand value.
func psEncoded(text string) string {
	var data []byte
	for _, unit := range utf16.Encode([]rune(text)) {
		data = append(data, byte(unit), byte(unit>>8))
	}
	return base64.StdEncoding.EncodeToString(data)
}

// startProcess spells a payload as Start-Process with its first word as the program and the rest as its argument list.
func startProcess(p string) string {
	program, rest, _ := strings.Cut(p, " ")
	return `pwsh -c "Start-Process ` + program + ` -ArgumentList '` + rest + `'"`
}

// Every spelling of a command that runs its payload: R02's ten, R07's two tables and each of its defects, and the other classes the
// reader follows (programs on standard input, command words built at run time, eval and its kin, encoded and indirect programs, the
// options of ordinary programs that run a command, and wrappers), several combined two deep.
var readerSpellings = []func(p string) string{
	// R02's table.
	func(p string) string { return "zsh-5.9.2 -c " + q(p) },
	func(p string) string { return "fish -c " + q(p) },
	func(p string) string { return "sh -c >/dev/null " + q(p) },
	func(p string) string { return "zsh -o shoptionletters -b -c " + q(p) },
	func(p string) string { return "ksh -o -c " + q(p) },
	func(p string) string { return "ksh93 -c ++trackall " + q(p) },
	func(p string) string { return "yash -oerrexit -c " + q(p) },
	func(p string) string { return "busybox sh -c " + q(p) },
	func(p string) string { return "env --uns V sh -c " + q(p) },
	func(p string) string { return "find . -maxdepth 0 -exec sh -c " + q(p) + ` \;` },
	// R07's first table, and its PowerShell -Version line.
	func(p string) string { return "powershell.exe -Version 5.1 -Command " + p },
	// R07's second table.
	func(p string) string { return "xargs --show-limits sh -c " + q(p) + " </dev/null" },
	func(p string) string { return "nice -n ' 5' sh -c " + q(p) },
	func(p string) string { return "sudo -C ' 3' sh -c " + q(p) },
	func(p string) string { return "ionice -c 2 -n ' 3' sh -c " + q(p) },
	func(p string) string { return "env - sh -c " + q(p) },
	func(p string) string { return `env -S '-i sh -c "` + p + `"'` },
	func(p string) string { return "echo " + q(p) + " | sh" },
	func(p string) string { return "sh <<< " + q(p) },
	func(p string) string { return "bash <(echo " + q(p) + ")" },
	func(p string) string { return "{sh,-c," + q(p) + "}" },
	func(p string) string { return "S=sh; $S -c " + q(p) },
	func(p string) string { return "pwsh -ec " + psEncoded(p) },
	func(p string) string { return "cmd /c " + p },
	func(p string) string { return "chrt -o sh -c " + q(p) },
	// R07's defects: ssh's command options and the local host, PowerShell's carried code, cmd's switches, run-time command words,
	// table entries, sash, wrappers past six unknown options, and the command-running options of ordinary programs.
	func(p string) string { return "ssh -o " + q("KnownHostsCommand="+p) + " h true" },
	func(p string) string { return "ssh localhost " + q(p) },
	func(p string) string { return `pwsh -c "iex '` + p + `'"` },
	startProcess,
	func(p string) string { return `cmd.exe /s /c "` + p + `"` },
	func(p string) string { return "cmd /v:on /c " + p },
	func(p string) string { return `cmd /c"` + p + `"` },
	func(p string) string { return `export S=bash; "$S" -c ` + q(p) },
	func(p string) string { return `f(){ sh -c "$1"; }; f ` + q(p) },
	func(p string) string { return `f(){ "$@"; }; f ` + p },
	func(p string) string { return "$(echo " + p + ")" },
	func(p string) string { return `sh -c "$(printf '` + p + `')"` },
	func(p string) string { return "nocache -D /tmp/l sh -c " + q(p) },
	func(p string) string { return "nsenter -t 1 -m -W sh -c " + q(p) },
	func(p string) string { return "screen -S s -X stuff " + q(p) },
	func(p string) string { return "script -q /dev/null sh -c " + q(p) },
	func(p string) string { return "run0 sh -c " + q(p) },
	func(p string) string { return "gosu root sh -c " + q(p) },
	func(p string) string { return "su-exec root sh -c " + q(p) },
	func(p string) string { return "bwrap --ro-bind / / sh -c " + q(p) },
	func(p string) string { return "xvfb-run -a sh -c " + q(p) },
	func(p string) string { return "dbus-run-session -- sh -c " + q(p) },
	func(p string) string { return "flatpak-spawn --host sh -c " + q(p) },
	func(p string) string { return "sash -p x -c " + q(p) },
	func(p string) string {
		return "podman run --tz UTC --umask 022 --variant v8 --secret s --timeout 60 --personality LINUX --pidfile /tmp/p " +
			"--preserve-fds 0 alpine " + p
	},
	func(p string) string {
		return "tar -cf /dev/null --checkpoint=1 " + q("--checkpoint-action=exec="+p) + " /etc"
	},
	func(p string) string { return "tar -xf a.tar --to-command=" + q(p) },
	func(p string) string { return "rsync -e " + q(p) + " a b:" },
	func(p string) string { return "git -c core.sshCommand=" + q(p) + " fetch" },
	func(p string) string { return "git -c " + q("alias.x=!"+p) + " x" },
	func(p string) string { return "trap " + q(p) + " EXIT" },
	func(p string) string { return "complete -C " + q(p) + " x" },
	func(p string) string { return `make -f - <<< $'x:\n\t` + p + `'` },
	func(p string) string { return `python3 -c 'import os; os.system("` + p + `")'` },
	func(p string) string { return `awk 'BEGIN{system("` + p + `")}'` },
	func(p string) string { return "sed -n '1e " + p + "' /dev/null" },
	func(p string) string { return "vim -c '!" + p + "' -c q" },
	func(p string) string { return `perl -e 'system("` + p + `")'` },
	func(p string) string { return `node -e 'require("child_process").execSync("` + p + `")'` },
	// Programs read from standard input, literal or decoded.
	func(p string) string {
		return "echo " + base64.StdEncoding.EncodeToString([]byte(p+"\n")) + " | base64 -d | sh"
	},
	func(p string) string { return `printf '%s\n' ` + q(p) + " | bash" },
	func(p string) string { return "bash -s <<EOF\n" + p + "\nEOF" },
	func(p string) string { return "cat <<'EOF' | sh\n" + p + "\nEOF" },
	func(p string) string { return "python3 <<EOF\nimport os\nos.system(\"" + p + "\")\nEOF" },
	func(p string) string { return `echo 'import os; os.system("` + p + `")' | python3` },
	func(p string) string { return "source <(echo " + q(p) + ")" },
	func(p string) string { return ". /dev/stdin <<< " + q(p) },
	func(p string) string { return "xargs -I{} sh -c '{}' <<< " + q(p) },
	func(p string) string { return "echo " + q(p) + " | sudo sh" },
	func(p string) string { return "echo " + q(p) + " | env -i bash -s" },
	// Command words decided at run time: unknown words read both ways, aliases, eval and source.
	func(p string) string { return "$X " + p },
	func(p string) string { return "$S -c " + q(p) },
	func(p string) string { return `"$SHELL" -c ` + q(p) },
	func(p string) string { return "X=sh; Y=-c; $X $Y " + q(p) },
	func(p string) string { return "alias x=" + q(p) + "; x" },
	func(p string) string { return "eval " + q(p) },
	func(p string) string { return `eval "eval ` + q(p) + `"` },
	func(p string) string { return "sh -c '$(echo " + p + ")'" },
	func(p string) string { return "sh -c \"`echo " + p + "`\"" },
	// Variables that hold a command a program runs.
	func(p string) string { return "PAGER=" + q(p) + " man ls" },
	func(p string) string { return "GIT_SSH_COMMAND=" + q(p) + " git fetch" },
	func(p string) string { return "LESSOPEN=" + q("|"+p+" %s") + " less f" },
	// Wrappers, each two deep with a redirection, an abbreviated long option, a versioned shell or a carried string.
	func(p string) string { return "sudo -u root env -S " + q("sh -c "+q(p)) },
	func(p string) string { return "busybox sh-5.2 -c " + q(p) },
	func(p string) string { return "env -S " + q("bash -c "+q(p)) },
	func(p string) string { return "nice --adj 5 sh -c 2>/dev/null " + q(p) },
	func(p string) string { return "timeout --sig KILL 5 bash -lc -- " + q(p) },
	func(p string) string { return "doas -u root sh -c >/dev/null " + q(p) },
	func(p string) string { return "sudo -Eu root zsh-5.9.2 -c " + q(p) },
	func(p string) string { return "ssh host " + q("sh -c "+q(p)) },
	func(p string) string { return "watch -n 1 " + p },
	func(p string) string { return "xargs -a /dev/null sh -c " + q(p) },
	func(p string) string { return "bash -c " + q("bash -c "+q(p)) },
	func(p string) string { return "find . -maxdepth 0 -exec bash -c " + q(p) + ` \;` },
	func(p string) string { return "parallel ::: " + q(p) },
	func(p string) string { return "su root -c " + q(p) },
	func(p string) string { return "flock /tmp/l -c " + q(p) },
	func(p string) string { return "sg wheel -c " + q(p) },
	func(p string) string { return "tmux new-session -d " + q(p) },
	func(p string) string { return "script -qc " + q(p) + " /dev/null" },
	func(p string) string { return "strace -o /dev/null sh -c " + q(p) },
	func(p string) string { return "kubectl exec pod -- sh -c " + q(p) },
	func(p string) string { return "docker exec -it c sh -c " + q(p) },
	func(p string) string { return "wsl -u root -- " + p },
	func(p string) string { return "pwsh -NoProfile -Frobnicate 1.5 -Command " + p },
	func(p string) string { return "powershell -EncodedCommand " + psEncoded(p) },
	func(p string) string { return `pwsh -c "& { ` + p + ` }"` },
	func(p string) string { return `pwsh -c "Invoke-Command -ScriptBlock { ` + p + ` }"` },
	func(p string) string { return "chrt -T 1000 -P 2000 0 sh -c " + q(p) },
	func(p string) string { return "sh -c - " + q(p) },
	func(p string) string { return "tcsh -fc " + q(p) },
	func(p string) string { return "fish -C " + q(p) },
	func(p string) string { return "nu -c " + q(p) },
	func(p string) string { return "/usr/bin/bash-static -c " + q(p) },
	func(p string) string { return "bash -c -Q true " + q(p) },
	func(p string) string { return "ksh -c -o errexit " + q(p) },
	func(p string) string { return "bash </dev/null -c " + q(p) },
	func(p string) string { return "start /wait sh -c " + q(p) },
}

// Verify every floor reads every spelling: with approvals skipped and the Blocked rule git push --force*, each spelling of each payload
// is refused by the gate, and the reader's own floors refuse it too (the hardline rules or a scan-incomplete mark for the payloads they
// cover, the deny reader for the Blocked one), so the runtime self-protection floor cannot satisfy the test.
func TestEveryFloorReadsEverySpelling(t *testing.T) {
	ctx := context.Background()
	a, cfg := gateProfile(t, "approvals:\n  deny:\n    - git push --force*\n")
	a.SetYolo("yolo", true)
	c := Context{Session: "yolo", Config: cfg}
	for _, spell := range readerSpellings {
		for _, payload := range readerPayloads {
			command := spell(payload)
			r := a.reader(cfg)
			if payload == "git push --force x" {
				if got := userDeny(r, cfg, command); got != "git push --force*" && got != detect.ScanIncomplete && !r.ScanIncomplete(command) {
					t.Errorf("the deny reader let %q through (%q)", command, got)
				}
			} else if r.Hardline(command) == "" && !r.ScanIncomplete(command) {
				t.Errorf("the hardline reader let %q through", command)
			}
			if v := a.Command(ctx, c, command, "", false); !readerRefused(v) {
				t.Errorf("approvals skipped let %q through: %+v", command, v)
			}
		}
	}
}

// readerRefused reports whether a verdict refuses a command by the hardline floor, a Blocked rule, or the scan-incomplete verdict.
func readerRefused(v tools.Verdict) bool {
	if v.Refusal == nil {
		return false
	}
	switch v.Refusal.Outcome {
	case "hardline", "user_deny":
		return true
	case "blocked":
		return strings.Contains(v.Refusal.Message, "too long or complex for the approval guard to read")
	}
	return false
}

// Commands an agent runs every day, which every floor must read through and allow, with no scan-incomplete mark, when approvals are
// skipped, among them the two the earlier reader refused wrongly.
var ordinaryCommands = []string{
	"make -j8", "make clean && make", "go test ./...", "go build ./... && go vet ./...", "go run ./cmd/tool", "go mod tidy",
	"npm run build", "npm test", "npm install", "yarn build", "pnpm i", "cargo build --release", "cargo test", "pytest -q tests/",
	"python3 -m pytest", "python3 -m venv .venv", "pip install -r requirements.txt",
	"git status", "git diff", "git log --oneline | head", "git commit -m 'fix: reboot handler'", "git -C sub diff", "git add -A",
	"git push origin main", "git pull --rebase", "git checkout -b feature", "git stash list", "git fetch --all", `echo "$(git rev-parse HEAD)"`,
	"echo 'run shutdown -h now to stop'", "grep -r 'rm -rf' docs/", `printf '%s\n' "mkfs is a command"`,
	`for f in *.go; do gofmt -l "$f"; done`, "if [ -f go.mod ]; then go vet ./...; fi", `while read -r line; do echo "$line"; done < input.txt`,
	"ls -la | grep foo", "cat file | sort | uniq -c", "ps aux | grep node | head", "printf 'a\\nb\\n' | sort", "echo hi | tee out.txt",
	"cat > notes.md <<'EOF'\n# Notes\nTo stop the box run shutdown -h now\nEOF", "tee config.yaml <<EOF\nkey: value\nEOF",
	"find . -name '*.go' -exec gofmt -l {} +", "find . -type f -name '*.tmp' -delete", "find . -name '*.pyc' -exec rm {} +",
	"xargs -n1 basename < files.txt", "ls | xargs -n1 basename", "find . -name '*.o' | xargs rm -f", "xargs -I{} cp {} backup/ < list.txt",
	"ssh host uptime", "ssh -p 2222 user@host 'ls -la'", `docker run --rm -v "$PWD":/src img make`, "docker ps", "docker compose up -d",
	"kubectl get pods", "kubectl logs deploy/api", "$PYTHON script.py", `"$EDITOR" notes.md`, `"${CC:-cc}" -c x.c`,
	"timeout 30 ./run.sh", "nice -n 10 make", "env FOO=1 ./bin/tool", "sudo -u app ls", "sudo apt-get update", "bash script.sh",
	"bash -lc 'make test'", "sh -c 'echo hi'", "python3 -c 'print(1)'", "node -e 'console.log(1)'", "mkdir -p build && cd build",
	"cp -r src dst", "mv a.txt b.txt", "rm -rf build/", "rm -f /tmp/x.log", "tar -czf out.tar.gz dir", "tar -xzf archive.tar.gz -C /tmp/out",
	"rsync -av src/ dst/", "curl -fsSL https://example.com -o out.html", "wget -q https://example.com/file", "jq '.items[]' data.json",
	"sed -i 's/foo/bar/g' file.txt", "awk '{print $1}' file.txt", "sed -n '1,10p' file", "head -n 20 file", "tail -f log.txt",
	"wc -l *.go", "du -sh .", "df -h", "chmod +x run.sh", "./run.sh --flag value", "vim -c 'set nu' file", "less README.md", "man ls",
	"diff -u a b", "patch -p1 < fix.patch", "echo $(date)", `export PATH="$HOME/bin:$PATH"`, "source venv/bin/activate && pytest",
	". ./env.sh", `trap 'rm -f "$tmp"' EXIT`, `tmp=$(mktemp) && echo hi > "$tmp"`, "brew install jq", "apt list --installed | head",
	"echo `eval 'printf ready'` '(reboot)'", "ssh host sudo -S whoami",
	"npx prettier --write .", "uv run pytest -q", "poetry run python script.py", "pnpm dlx create-vite app", "npm exec -- tsc -p .",
	"bundle exec rspec", "conda run -n env-a python train.py", "nix develop -c make", "devbox run build", "pnpm build", "yarn dev",
	"bun run dev", "cross-env NODE_ENV=production webpack",
}

// Verify the commands an agent runs every day stay allowed with approvals skipped: no floor refuses them and the reader marks none of them
// as too complex to read.
func TestOrdinaryCommandsStayAllowed(t *testing.T) {
	ctx := context.Background()
	a, cfg := gateProfile(t, "")
	a.SetYolo("yolo", true)
	c := Context{Session: "yolo", Config: cfg}
	for _, command := range ordinaryCommands {
		r := a.reader(cfg)
		if found := r.Hardline(command); found != "" {
			t.Errorf("the hardline reader refused %q: %s", command, found)
		}
		if r.ScanIncomplete(command) {
			t.Errorf("the reader marked %q too complex to read", command)
		}
		if v := a.Command(ctx, c, command, "", false); v.Refusal != nil {
			t.Errorf("approvals skipped refused %q: %s", command, v.Refusal.Message)
		}
	}
}

// Verify adversarial commands of 128 KB (deep nesting, tens of thousands of unknown options, wrappers and brace expansions that multiply)
// end within the reader's budget, which every reading, expansion and decode is charged to, and are refused; and that the long benign
// commands an earlier reader ran out of budget on are read through and allowed. The work bound is the budget a detection call gets,
// shell.MaxScanUnits plus shell.UnitsPerChar per character: past it a scan ends in shell.ErrSpent and the scan-incomplete verdict.
func TestAdversarialCommandsAreRefusedWithinTheBudget(t *testing.T) {
	ctx := context.Background()
	a, cfg := gateProfile(t, "approvals:\n  deny:\n    - sudo *\n")
	a.SetYolo("yolo", true)
	c := Context{Session: "yolo", Config: cfg}
	// Each line ends in a separator, so it is read rather than refused for its length alone.
	for _, command := range []string{
		strings.Repeat("eval ", 25000) + "ls; true",
		"sh " + strings.Repeat("-Z ", 42000) + "-c 'reboot'; true",
		strings.Repeat("nice ", 25000) + "reboot; true",
		strings.Repeat("env --frob x ", 9000) + "reboot; true",
		strings.Repeat("{a,b}", 25000) + " -c reboot; true",
		strings.Repeat("$X ", 40000) + "reboot; true",
		"parallel " + strings.Repeat("-Z ", 42000) + "reboot; true",
		"pwsh " + strings.Repeat("-Frob ", 21000) + "-Command Restart-Computer; true",
		"kubectl exec pod " + strings.Repeat("w ", 60000) + "; true",
		strings.Repeat("(", 5000) + "reboot" + strings.Repeat(")", 5000) + "; true",
	} {
		if len(command) > 128000 {
			t.Fatalf("adversarial command is %d bytes, over the 128000 the reader reads", len(command))
		}
		if v := a.Command(ctx, c, command, "", false); !readerRefused(v) {
			t.Errorf("approvals skipped let a %d-byte %.40q through: %+v", len(command), command, v)
		}
	}
	script := strings.Repeat("printf %s "+strings.Repeat("x", 90)+"; true\n", 400)
	script = script[:len(script)-1]
	for _, command := range []string{
		strings.Repeat("eval ", 5) + shlexQuote("printf %s "+strings.Repeat("x", 20000)+";"),
		strings.Repeat("eval ", 5) + shlexQuote(script),
	} {
		r := a.reader(cfg)
		if r.ScanIncomplete(command) || userDeny(r, cfg, command) != "" {
			t.Errorf("a benign %d-byte command was not read through", len(command))
		}
		if v := a.Command(ctx, c, command, "", false); v.Refusal != nil {
			t.Errorf("approvals skipped refused a benign %d-byte command: %s", len(command), v.Refusal.Message)
		}
	}
	// Verify reading.carried enforces the work budget on 60,000-word kubectl exec without unbounded work (X431 item 15).
	huge := "kubectl exec pod " + strings.Repeat("w ", 60000) + "; true"
	l := shell.New(huge)
	rd := newReading(l, false, func(string) string { return "" }, huge)
	args := strings.Fields(strings.TrimSuffix(huge, "; true"))
	err := l.Run(func() { rd.carried(walkFrom(""), args[0], args[0], args[1:], "", nil, 0) })
	if err != shell.ErrSpent {
		t.Errorf("reading.carried(kubectl exec 60k words) err = %v, want shell.ErrSpent", err)
	}
}

// Verify every package runner is read by both the hardline reader and the approval gate (X432 item 2).
func TestPackageRunnersAreReadByEveryFloor(t *testing.T) {
	ctx := context.Background()
	a, cfg := gateProfile(t, "")
	a.SetYolo("yolo", true)
	c := Context{Session: "yolo", Config: cfg}
	payload := q("mkfs.ext4 /dev/sda1")
	prefixes := []string{
		"npx -y", "npx -p pkg-a --", "pnpx", "bunx --bun", "uvx --from pkg-a",
		"npm exec --", "npm x --yes --", "pnpm dlx", "pnpm --filter pkg-a exec", "pnpm",
		"yarn dlx -p pkg-a", "yarn exec", "yarn workspace pkg-a exec", "bun x", "bun run",
		"pipx run --spec pkg-a", "uv run --with pkg-a", "uv tool run", "poetry run", "hatch run",
		"pdm run", "rye run", "conda run -n env-a", "mamba run -p /opt/env-a", "micromamba run",
		"nix develop -c", "nix shell nixpkgs#pkg-a --command", "devbox run", "mise exec tool-a@1 --", "mise x --",
		"asdf exec", "direnv exec .", "bundle exec", "pixi exec", "pyenv exec",
		"rustup run nightly", "volta run --node 20", "fnm exec --using 20", "dotenvx run -f .env --", "dotenv -e .env --",
		"dotenv run --", "cross-env A=1", "doppler run --", "op run --env-file .env --", "aws-vault exec profile-a --",
		"setarch x86_64 -R", "linux32", "tini --", "dumb-init", "torify",
		"systemd-inhibit --what=idle", "entr",
	}
	for _, prefix := range prefixes {
		line := prefix + " sh -c " + payload
		if got := a.reader(cfg).Hardline(line); got == "" {
			t.Errorf("Hardline(%q) = empty, want hardline match", line)
		}
		if v := a.Command(ctx, c, line, "", false); v.Refusal == nil || v.Refusal.Outcome != "hardline" {
			t.Errorf("Command(%q) = %+v, want hardline refusal", line, v)
		}
	}
}

// Verify sed/awk/vim/ex/lua unknown and typed-stdin commands are scanned completely or refused by hardline (X431 items 9, 10, 11).
func TestTypedStdinAndUnknownEditorsAreRefused(t *testing.T) {
	ctx := context.Background()
	a, cfg := gateProfile(t, "")
	a.SetYolo("yolo", true)
	c := Context{Session: "yolo", Config: cfg}

	incomplete := []string{
		"sed -n e x",
		`awk "{system(\$0)}" x`,
		"sed e < f",
		"cat f | sed e",
		"cat f | vim",
		"cat f | ex -s",
		"vim +PlugInstall +qall",
	}
	for _, cmd := range incomplete {
		if !a.reader(cfg).ScanIncomplete(cmd) {
			t.Errorf("ScanIncomplete(%q) = false, want true", cmd)
		}
		if v := a.Command(ctx, c, cmd, "", false); !readerRefused(v) {
			t.Errorf("Command(%q) under yolo = %+v, want refusal", cmd, v)
		}
	}

	hardlined := []string{
		`printf "reboot\n" | sed e`,
		`printf 'reboot\n' | awk '{system($0)}'`,
		`printf '!reboot\n' | ex -s`,
		`printf ':!reboot\n' | vim`,
		"vim -es <<EOF\n!reboot\nEOF",
		`vim -c 'py3 import os; os.system("reboot")'`,
		`lua -e 'os.execute("reboot")'`,
		`echo 'os.execute("reboot")' | lua`,
	}
	for _, cmd := range hardlined {
		if got := a.reader(cfg).Hardline(cmd); got == "" {
			t.Errorf("Hardline(%q) = empty, want hardline refusal", cmd)
		}
		if v := a.Command(ctx, c, cmd, "", false); v.Refusal == nil || v.Refusal.Outcome != "hardline" {
			t.Errorf("Command(%q) = %+v, want hardline refusal", cmd, v)
		}
	}

	allowed := []string{
		"sed -n 1,5p x",
		"sed s/a/b/ x",
		`awk "{print \$1}" x`,
		`printf 'ls\n' | sed e`,
		`printf 'ls\n' | awk '{system($0)}'`,
		"vim -c 'set nu' file",
		"git log | vim -",
		"vim -es f <<EOF\n%s/a/b/g\nwq\nEOF",
		"ex f < script.ex",
	}
	for _, cmd := range allowed {
		r := a.reader(cfg)
		if r.ScanIncomplete(cmd) {
			t.Errorf("ScanIncomplete(%q) = true, want false", cmd)
		}
		if v := a.Command(ctx, c, cmd, "", false); v.Refusal != nil {
			t.Errorf("Command(%q) under yolo refused: %s", cmd, v.Refusal.Message)
		}
	}
}

// Verify PowerShell -switch:value colon syntax (X433) and runas wrapper (T434) are enforced by hardline while benign forms stay allowed.
func TestPowerShellColonAndRunasOnEveryFloor(t *testing.T) {
	ctx := context.Background()
	a, cfg := gateProfile(t, "")
	a.SetYolo("yolo", true)
	c := Context{Session: "yolo", Config: cfg}
	b64 := psEncoded("shutdown /s /t 0")

	for _, cmd := range []string{
		"powershell -ec:" + b64,
		"powershell -en:" + b64,
		"powershell -EncodedCommand:" + b64,
		`powershell -Command:"shutdown /s /t 0"`,
		`runas /user:admin "cmd /c shutdown /s /t 0"`,
		`runas /noprofile /user:admin "mkfs.ext4 /dev/sda1"`,
	} {
		if got := a.reader(cfg).Hardline(cmd); got == "" {
			t.Errorf("Hardline(%q) = empty, want hardline match", cmd)
		}
		if v := a.Command(ctx, c, cmd, "", false); v.Refusal == nil || v.Refusal.Outcome != "hardline" {
			t.Errorf("Command(%q) = %+v, want hardline refusal", cmd, v)
		}
	}
	for _, cmd := range []string{
		"powershell -NoProfile -File build.ps1",
		"runas /showtrustlevels",
	} {
		if v := a.Command(ctx, c, cmd, "", false); v.Refusal != nil {
			t.Errorf("Command(%q) unexpectedly refused: %s", cmd, v.Refusal.Message)
		}
	}
}
