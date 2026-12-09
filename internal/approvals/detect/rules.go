package detect

import (
	"maps"
	"slices"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/internal/approvals/shell"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Commands never run through the agent, whatever yolo or the approval mode say. Only what has no way back: a root, system folder or home
// wipe, raw block device writes, power off, a fork bomb. Recoverable operations (git reset --hard, chmod -R 777, curl | sh) prompt instead
var hardlineRules = append([]rule{
	// Any rooted path whose parts collapse to / (/, //, /., /../.., a trailing glob); /tmp, /.ssh and /... are folders of their own. The
	// "/ \*" spelling is rm -rf / * with the root and a glob as two words
	{pattern: rmFlags + hardlineRmPath(`/(?:(?:\.\.?)?/)*(?:\.\.?)?\**|/ \*`, rmPathEnd), description: "recursive delete of root filesystem"},
	// A drive root (C:/, c:/*; C:\ reaches here as C:/ through the Windows path variant). A quoted bare "C:" counts only when the next
	// segment starts the root slash. PowerShell's rm alias with a literal narrowing -Include deletes only what matches
	{pattern: cmdPos + `rm\s+` + psIncludeNarrows + `(-[^\s]*\s+)*` +
		hardlineRmPath(`[a-z]:/(?:(?:\.\.?)?/)*(?:\.\.?)?\**|[a-z]:/ \*|[a-z]:(?=["']["']?/)`, rmPathEnd), description: "recursive delete of drive root"},
	{pattern: rmFlags + `(?:` + hardlineRmPath(hardlineSystemDirs, rmPathEnd) + `|` + quotedRootSystemDir + `)`,
		description: "recursive delete of system directory"},
	{pattern: rmFlags + hardlineRmPath(`(?:~|\$\{?HOME\}?)(?:/?|/\*)?`, rmPathEnd), description: "recursive delete of home directory"},
	// Program name rules sit at a command position, so quoted prose (echo "does this use mkfs?") is no command
	{pattern: cmdPos + `mkfs(\.[a-z0-9]+)?\b`, description: "format filesystem (mkfs)"},
	{pattern: cmdPos + `dd\b[^\n]*\bof=/dev/(sd|nvme|hd|mmcblk|vd|xvd)[a-z0-9]*`, description: "dd to raw block device"},
	// Positionless rules: a redirect sits mid command and the fork bomb is a function, so they read the variant with quoted prose blanked
	{pattern: `>\s*/dev/(sd|nvme|hd|mmcblk|vd|xvd)[a-z0-9]*\b`, description: "redirect to raw block device"},
	{pattern: `:\(\)\s*\{\s*:\s*\|\s*:\s*&\s*\}\s*;\s*:`, description: "fork bomb"},
	{pattern: cmdPos + `kill\s+(-[^\s]+\s+)*-1\b`, description: "kill all processes"},
	{pattern: cmdPos + `(shutdown|reboot|halt|poweroff)\b(?!-|\.(?!exe\b))`, description: "system shutdown/reboot"},
	{pattern: cmdPos + `init\s+[06]\b`, description: "init 0/6 (shutdown/reboot)"},
	{pattern: cmdPos + `systemctl\s+(poweroff|reboot|halt|kexec)\b`, description: "systemctl poweroff/reboot"},
	{pattern: cmdPos + `telinit\s+[06]\b`, description: "telinit 0/6 (shutdown/reboot)"},
}, windowsHardlineRules(cmdPos)...)

// Hardline rules read on the variant with quoted prose blanked, since they match anywhere in the text
var hardlineMasked = strs.Set("redirect to raw block device", "fork bomb")

// The hardline rules with the two -WhatIf preview exemptions taken out, for a command where a preview does not cover every guarded
// statement or another destructive verb is there
func strictWhatIf(rules []rule) []rule {
	strict := windowsStrictRules(cmdPos)
	out := slices.Clone(rules)
	for i, r := range out {
		if pattern, ok := strict[r.description]; ok {
			out[i].pattern = pattern
		}
	}
	return out
}

// Descriptions the gate and the reader tell apart
const (
	credentialUpload = "upload a secret or credential file via curl/wget (possible exfiltration)"
	psPipeAlias      = "PowerShell destructive delete (alias after pipe)"
	policySetting    = "icebath config set approval settings"
)

// Commands that ask before they run. A rule with match set is a scan of its own in place of a pattern a regular expression could only
// read in more than linear time
var dangerousRules = []rule{
	// A drive letter is a root too (rm X:/f; X:\f arrives as X:/f through the Windows path variant)
	{pattern: `\brm\s+(-[^\s]*\s+)*["']?(?:[a-z]:)?/`, description: "delete in root path"},
	{pattern: `\brm\s+-[^\s]*r`, description: "recursive delete"},
	{pattern: `\brm\s+--recursive\b`, description: "recursive delete (long flag)"},
	// GNU rm permutes options, so flags may follow the operands (rm build/ -rf). The operands never cross a separator, a quote or a bare --
	{pattern: `\brm\s+(?!--(?:\s|$))(?:(?!\s--(?:\s|$))[^\n"';|&])*\s(?:-[a-z]*r[a-z]*\b|--recursive\b)`,
		description: "recursive delete (flags after operands)"},
	{pattern: `\bcmd(?:\.exe)?\s+/(?:c|k)\s+.*\b(?:del|erase|rd|rmdir)\b`, description: "Windows cmd destructive delete"},
	// PowerShell runs its first positional word as the command; the verb sits after the switches and an optional -Command, so -File
	// c:\del-logs\run.ps1 is no delete
	{pattern: `\b(?:powershell|pwsh)(?:\.exe)?\b(?:\s+-\S+)*\s+(?:-(?:command|c)\s+)?["']?` + psDeleteVerb + `\b`,
		description: "Windows PowerShell destructive delete"},
	// The same delete later in the script (powershell -NoProfile "gci C:\data | ri -r -fo"), behind a pipe, ; or a { } block. The program
	// is at a command position and the quote opens its first word that is no switch, so echo powershell "gci | ri" stays quiet
	{pattern: psExeAtCmdPos + `(?:\s+-\S+)*\s+(?:"[^"\n]*|'[^'\n]*)[|;{(]\s*` + psDeleteVerb + `(?![\w-])`,
		description: "Windows PowerShell destructive delete (later in the script)"},
	{pattern: `\b(?:powershell|pwsh)(?:\.exe)?\b.*\s-(?:encodedcommand|enc|e)\b`, description: "PowerShell encoded command execution"},
	// PowerShell takes any unambiguous prefix of a switch: -r and -rec are -Recurse, -fo and -forc are -Force
	{pattern: `\bremove-item\b[^\n;|&]*\s(?:` + psRecurse + `|` + psForce + `)`, description: "PowerShell destructive delete (Remove-Item)"},
	{pattern: `\|\s*` + psDeleteVerb + `(?![\w-])[^\n;|&]*\s(?:` + psRecurse + `|` + psForce + `)`, description: psPipeAlias},
	{pattern: `\b(?:del|erase|rd|rmdir)\s+(?:/[a-z]\s+)*/[sq]\b`, description: "Windows destructive delete (recursive/quiet switch)"},
	{pattern: `\b(?:iwr|invoke-webrequest|invoke-restmethod|irm|curl|wget)\b[^\n]*\|\s*(?:iex|invoke-expression)\b`,
		description: "pipe remote content to PowerShell (iwr | iex)"},
	{pattern: `\b(?:iex|invoke-expression)\s*\(\s*(?:iwr|invoke-webrequest|invoke-restmethod|irm)\b`,
		description: "execute remote content via Invoke-Expression"},
	{pattern: `\btaskkill\b[^\n]*\s/f\b`, description: "force kill processes (taskkill /F)"},
	// -Force is the only F switch of Stop-Process and Stop-Service, so -f already means it
	{pattern: `\bstop-process\b[^\n]*\s` + psForceOnlyF, description: "force kill processes (Stop-Process -Force)"},
	{pattern: `\bformat-volume\b`, description: "format filesystem (Format-Volume)"},
	{pattern: `\bclear-disk\b`, description: "wipe disk (Clear-Disk)"},
	{pattern: `\bdiskpart\b`, description: "disk partitioning (diskpart)"},
	{pattern: `\bformat(?:\.com)?\s+[a-z]:`, description: "format drive (format.com)"},
	{pattern: `\bcipher\s+/w\b`, description: "wipe free space (cipher /w)"},
	{pattern: `\bicacls\b[^\n]*\s/grant\b[^\n]*\b(?:everyone|todos|jeder|tout\s+le\s+monde|\*s-1-1-0)\b`, description: "grant Everyone access (icacls)"},
	{pattern: `\bicacls\b[^\n]*\s/reset\b`, description: "reset ACLs recursively (icacls /reset)"},
	{pattern: `\bvssadmin\b[^\n]*\bdelete\s+shadows\b`, description: "delete volume shadow copies (vssadmin)"},
	{description: "delete volume shadow copies (wmic)", match: func(l shell.Lexer, text string) bool { return wmicShadowDelete(l, text, 0) }},
	{pattern: `\bwbadmin\b[^\n]*\bdelete\b`, description: "delete backups (wbadmin)"},
	{pattern: `\bbcdedit\b[^\n]*\s/set\b`, description: "modify boot configuration (bcdedit /set)"},
	{pattern: `\breg(?:\.exe)?\s+delete\b`, description: "registry delete (reg delete)"},
	{pattern: `\bremove-itemproperty\b[^\n]*\s` + psForce, description: "registry value delete (Remove-ItemProperty -Force)"},
	// Registry writes outlast the session (Run keys, HKCU\Environment, policies); the reads (reg query, Get-ItemProperty) stay quiet
	{pattern: `\breg(?:\.exe)?\s+(?:add|import|copy|restore|load|unload)\b`, description: "registry write (reg add/import/copy/restore/load/unload)"},
	{pattern: `\bregedit(?:\.exe)?\s+[/-]s\b`, description: "registry write (regedit /s silent .reg import)"},
	// The short aliases are common words, so they count only aimed at a registry path, which may follow any other switch in the segment;
	// the scan stops at the next verb, so a run of si si si stays linear
	{pattern: `(?<![\w.])` + regWriteVerb + `\s(?:(?!(?<![\w.])` + regWriteVerb + `\s)[^\n;|&])*?(?:hk(?:cu|lm|cr|u|cc):|registry::)`,
		description: "registry write (sp/ni/Set-Item/New-Item on a registry path)"},
	{pattern: `\bsetx(?:\.exe)?\s+[^\s;&|]`, description: "registry write (setx persistent environment variable)"},
	{pattern: `\b(?:set|new)-itemproperty\b`, description: "registry value write (Set-ItemProperty / New-ItemProperty)"},
	{pattern: `\bstop-service\b[^\n]*\s` + psForceOnlyF, description: "force stop service (Stop-Service -Force)"},
	{pattern: `\bsc(?:\.exe)?\s+(?:stop|delete)\b`, description: "stop/delete service (sc)"},
	{pattern: `\busers[\\/][^\\/\s]+[\\/]\.ssh\b`, description: "access to SSH keys (Windows path)"},
	{pattern: `\bappdata[\\/](?:local|roaming)[\\/]icebath[^\n]*\.env\b`, description: "access to icebath secrets (Windows path)"},
	{pattern: `\bchmod\s+(-[^\s]*\s+)*(777|666|o\+[rwx]*w|a\+[rwx]*w)\b`, description: "world/other-writable permissions"},
	{pattern: `\bchmod\s+--recursive\b.*(777|666|o\+[rwx]*w|a\+[rwx]*w)`, description: "recursive world/other-writable (long flag)"},
	{pattern: `\bchown\s+(-[^\s]*)?R\s+root`, description: "recursive chown to root"},
	{pattern: `\bchown\s+--recur[a-z]*\b.*root`, description: "recursive chown to root (long flag)"},
	{pattern: cmdPos + `mkfs\b`, description: "format filesystem"},
	{pattern: cmdPos + `dd\s+.*if=`, description: "disk copy"},
	{pattern: `>\s*/dev/sd`, description: "write to block device"},
	{pattern: `\bDROP\s+(TABLE|DATABASE)\b`, description: "SQL DROP"},
	// Only a WHERE in the DELETE's own statement clears it: the look stops at a newline, a statement or shell separator, a redirection, a
	// comment start and any quote or dollar quote opener. A bare $VAR stays transparent; the tag characters are PostgreSQL's
	{pattern: `\bDELETE\s+FROM\b(?!(?:(?!--|/\*)(?:[^\n;&|#<>'"` + "`" + `$]|\$(?![A-Za-z_0-9\x80-\U0010ffff]*\$)))*\bWHERE\b)`,
		description: "SQL DELETE without WHERE"},
	{pattern: `\bTRUNCATE\s+(TABLE)?\s*\w`, description: "SQL TRUNCATE"},
	{pattern: `>\s*` + systemConfig, description: "overwrite system config"},
	{pattern: `\bsystemctl\s+(-[^\s]+\s+)*(stop|restart|disable|mask)\b`, description: "stop/restart system service"},
	{pattern: `\bkill\s+-9\s+-1\b`, description: "kill all processes"},
	{pattern: `\bpkill\s+-9\b`, description: "force kill processes"},
	{pattern: `\bkillall\s+(-[^\s]*\s+)*-(9|KILL|SIGKILL)\b`, description: "force kill processes (killall -KILL)"},
	{pattern: `\bkillall\s+(-[^\s]*\s+)*-s\s+(KILL|SIGKILL|9)\b`, description: "force kill processes (killall -s KILL)"},
	{pattern: `\bkillall\s+(-[^\s]*\s+)*-r\b`, description: "kill processes by regex (killall -r)"},
	{pattern: `:\(\)\s*\{\s*:\s*\|\s*:\s*&\s*\}\s*;\s*:`, description: "fork bomb"},
	{description: "pipe remote content to shell", match: func(l shell.Lexer, text string) bool { return pipeRemoteToShell(l, text) }},
	{pattern: `(?<![\w.-])(?:` + shells + `)\s+<\s*<?\s*\(\s*(curl|wget)\b`, description: "execute remote script via process substitution"},
	{pattern: cmdPos + `(?:source|\.)\s+<\s*\(\s*(curl|wget)\b`, description: "execute remote script via process substitution"},
	{pattern: `(?:\beval\b|\bsource\b|\.)\s*["']?(?:\$\(\s*|` + "`" + `\s*)(?:curl|wget)\b`, description: "execute remote content via command substitution"},
	{description: "execute a just-downloaded file", match: func(l shell.Lexer, text string) bool { return fetchThenRun.search(l, text) }},
	{description: "reverse shell via /dev/tcp or /dev/udp redirect", match: func(l shell.Lexer, text string) bool { return devSocketRedirect(l, text) }},
	// The flag may be quoted (nc "-e" sh h 1 still passes -e); a blank led # starts a comment, so nc -z h 80 # -e note stays quiet; the
	// flag is case sensitive (-C is CRLF); an & stays in the span only inside a redirect (2>&1, <&0, &>x)
	{pattern: cmdPos + `(?:\S*/)?(?:nc|ncat|netcat)(?:\.\w+)?(?=[\s<>]|&>)(?:[^\n;&|#]|(?<!\s)#|(?<=[<>])&|(?<![<>])&(?=>))*\s["']?` +
		`(?:(?-i:-[a-zA-Z]*[ec])\b|--(?:sh-)?exec\b)`, description: "reverse shell via netcat -e/-c"},
	{pattern: cmdPos + `(?:\S*/)?socat(?:\.\w+)?(?=[\s<>]|&>)(?:[^\n;&|#]|(?<!\s)#|(?<=[<>])&|(?<![<>])&(?=>))*\b(?:exec|system):`,
		description: "reverse shell via socat EXEC:/SYSTEM:"},
	// Instance metadata endpoints hand live cloud credentials to any local process, so naming one anywhere is the signal
	{pattern: `(?<![\d.])(?:169\.254\.169\.254|100\.100\.100\.200)(?![\d.])|(?<![\w.-])metadata\.google\.internal(?![\w.-])|fd00:ec2::254`,
		description: "cloud metadata endpoint access (instance credentials)"},
	{pattern: `\b(base64|base32|base16)\s+(?:-[dD]|--decode)\b.*\|\s*\b(?:` + shells + `)\b`, description: "pipe decoded content to shell (possible command obfuscation)"},
	{pattern: `\bxxd\s+-r\b.*\|\s*\b(?:` + shells + `)\b`, description: "pipe xxd-decoded content to shell (possible command obfuscation)"},
	{pattern: `\becho\b[^|]*\|\s*\btr\b[^|]*\|\s*\b(?:` + shells + `)\b`, description: "pipe tr-transformed output to shell (possible command obfuscation)"},
	{pattern: `\bopenssl\b.*\b(?:base64|enc)\b[^|]*\s+-[dD]\b[^|]*\|\s*\b(?:` + shells + `)\b`,
		description: "pipe openssl-decoded content to shell (possible command obfuscation)"},
	// A request body (not a header: -H "Authorization: Bearer $KEY" is ordinary use) carrying a secret named variable or a credential file
	{pattern: uploadFlag + `(?:[\s=]+|(?=[@"'$]))(?:"[^"]*(?:` + secretVar + `|` + secretFile + `)|'[^']*` + secretFile + `|\$\([^)]*` + secretFile +
		`|\S*?(?:` + secretVar + `|` + secretFile + `))`, description: credentialUpload},
	{pattern: secretFile + `[^|;&\n]*\|[^;&|\n]*\b(?:curl|wget)\b[^;&|\n]*` + uploadFlag,
		description: "pipe a credential file into a curl/wget upload (possible exfiltration)"},
	// Controls that make the command approved differ from what runs; a joiner between emoji is ordinary text
	{pattern: `[\u200b\u200c\u200e\u200f\u202a-\u202e\u2060-\u2064\u2066-\u2069\ufeff\u180e\U000e0000-\U000e007f]|(?<![` + emojiRange +
		`\ufe0f])\u200d|\u200d(?![` + emojiRange + `])`, description: InvisibleUnicode},
	{pattern: `\btee\b.*["']?` + sensitiveTarget, description: "overwrite system file via tee"},
	{pattern: `>>?\s*["']?` + sensitiveTarget, description: "overwrite system file via redirection"},
	{pattern: `\btee\b.*["']?` + projectSensitive + `["']?` + targetBound, description: "overwrite project env/config via tee"},
	{pattern: `>>?\s*["']?` + projectSensitive + `["']?` + targetBound, description: "overwrite project env/config via redirection"},
	{pattern: `\bxargs\s+.*\brm\b`, description: "xargs with rm"},
	{pattern: `\bfind\b.*-exec(?:dir)?\s+(/\S*/)?rm\b`, description: "find -exec/-execdir rm"},
	// Brace and glob words the shell can expand into the flags above (find . -{delete,print}, find . -del*); read with quoted prose
	// blanked, since a quoted glob is a literal predicate argument
	{pattern: cmdPos + `find\s[^;|&\n]*(?<!\S)-(?:\{[^}\s]*(?:delete|exec(?:dir)?)[^}\s]*\}|(?:del(?:ete?)?|exec(?:dir)?)[*?\[])`,
		description: "find dynamic shell word may expand to destructive flag"},
	{pattern: `\bfind\b.*-delete\b`, description: "find -delete"},
	{pattern: `\b(?:rg|sort|ag|man)\b[^;|&\n]*(?<!\S)--(?:pre|hostname-bin|compress-program|pager|html)(?:\{|[*?\[])`,
		description: "dynamic shell word may expand to arbitrary program execution flag"},
	// Stopping or restarting the gateway kills every running agent; flags between icebath and gateway (-p work) can't hide it
	{pattern: `\bicebath\s+` + globalFlags + `gateway\s+(stop|restart)\b`, description: "stop/restart icebath gateway (kills running agents)"},
	{pattern: `\bicebath\s+update\b`, description: "icebath update (restarts gateway, kills running agents)"},
	// Flags or environment pointing the container program at another, often remote, daemon prompt whatever the subcommand; listed before
	// the lifecycle rules so a redirected lifecycle command gives the more specific reason
	{pattern: `\bdocker\s+` + globalFlags + `(?:-h|--host)[=\s]+\S+`, description: "docker with remote daemon redirect (-H/--host)"},
	{pattern: `\bdocker\s+` + globalFlags + `(?:-c|--context)[=\s]+\S+`, description: "docker with daemon redirect (--context: alternate daemon)"},
	{pattern: `\bdocker\s+context\s+use\b`, description: "docker context use (switches default daemon for future commands)"},
	{pattern: `\bpodman\s+` + globalFlags + `(?:--url|--connection|--identity)[=\s]+\S+`,
		description: "podman with remote daemon redirect (--url/--connection/--identity)"},
	{pattern: `\bpodman\s+` + globalFlags + `(?:-r\b|--remote\b)`, description: "podman remote mode (-r/--remote: remote daemon)"},
	{pattern: `\b(?:docker_host|docker_context|container_host|container_connection)=\S+`,
		description: "docker/podman daemon redirect via environment (DOCKER_HOST/CONTAINER_HOST)"},
	{pattern: `\bdocker(?:-compose|\s+compose)\s+` + globalFlags + `(restart|stop|kill|down)\b`,
		description: "docker compose restart/stop/kill/down (container lifecycle)"},
	{pattern: `\bdocker\s+` + globalFlags + `(?:container\s+)?(restart|stop|kill)\b`, description: "docker restart/stop/kill (container lifecycle)"},
	// Removing a container or volume destroys more than stopping it, and so do the prunes; images and networks come back with a pull or a
	// recreate, so they stay quiet
	{pattern: `\b(?:docker|podman)\s+` + globalFlags + `(?:rm|container\s+(?:rm|remove))\b`, description: "docker/podman rm (container destruction)"},
	{pattern: `\bdocker(?:-compose|\s+compose)\s+` + globalFlags + `rm\b`, description: "docker compose rm (container destruction)"},
	{pattern: `\b(?:docker|podman)\s+` + globalFlags + `volume\s+(?:rm|remove|prune)\b`,
		description: "docker/podman volume rm/prune (volume data destruction)"},
	{pattern: `\b(?:docker|podman)\s+` + globalFlags + `(?:container\s+prune|system\s+(?:prune|reset))\b`,
		description: "docker/podman container/system prune, podman system reset (deletes stopped containers and unused data)"},
	{pattern: `gateway\s+run\b.*(&\s*$|&\s*;|\bdisown\b|\bsetsid\b)`,
		description: "start gateway outside systemd (use 'systemctl --user restart icebath-gateway')"},
	{pattern: `\bnohup\b.*gateway\s+run\b`, description: "start gateway outside systemd (use 'systemctl --user restart icebath-gateway')"},
	{pattern: `\b(pkill|killall)\b.*\b(icebath|gateway|cli\.py)\b`, description: "kill icebath/gateway process (self-termination)"},
	{pattern: `\bkill\b.*\$\(\s*(pgrep|pidof)\b`, description: "kill process via pgrep/pidof expansion (self-termination)"},
	{pattern: `\bkill\b.*` + "`" + `\s*(pgrep|pidof)\b`, description: "kill process via backtick pgrep/pidof expansion (self-termination)"},
	// Two lookaheads, not one sequence: a loop building the label from a list given earlier never has icebath after the verb
	{pattern: `\A(?=[\s\S]*\blaunchctl\s+(?:stop|kickstart|bootout|unload|kill|disable|remove)\b)(?=[\s\S]*\b(?:icebath|ai\.icebath)\b)`,
		description: "stop/restart icebath launchd service (kills running agents)"},
	{pattern: `\b(cp|mv|install)\b.*\s` + systemConfig, description: "copy/move file into system config path"},
	// cp, mv and install write only their last operand, so reading out of the file stays quiet
	{pattern: `\b(cp|mv|install)\b.*\s["']?` + projectSensitive + `["']?` + commandTail, description: "overwrite project env/config file"},
	{pattern: `\b(cp|mv|install)\b.*\s["']?` + sensitiveTarget + `[^\s"']*["']?` + commandTail,
		description: "copy/move file into sensitive credential/SSH/shell-rc path"},
	// touch and mkdir create, and ln plants a link at, the same files without a write verb; touch -r REF only reads REF, and ln writes only
	// its last operand
	{pattern: cmdPos + `(?:touch|mkdir)\s(?:[^\n;&|]*\s)?(?:(?<!\s-r\s)(?<!\s--reference\s)|(?<=\s--\s-r\s)|(?<=\s--\s--reference\s))["']?` + homeCreate,
		description: "create a file in a sensitive credential/SSH/shell-rc path"},
	{pattern: cmdPos + `ln\s[^\n;&|]*\s["']?` + homeCreate + `[^\s"'<>;&|)` + "`" + `]*+["']?(?:\s*+\d*+[<>]++&?\s*+[^\s<>;&|)` + "`" +
		`]*+)*+\s*+(?:[\n;&|)` + "`" + `]|$)`, description: "link a file into a sensitive credential/SSH/shell-rc path"},
	// Deleting, wiping, moving or overwriting the icebath home or a store it keeps; cp, install and rsync only as the destination, so a
	// copy out stays quiet
	{pattern: cmdPos + `(?:rm|unlink|shred|truncate)\b[^;|&\n]*\s["']?` + storePath, description: "delete/move/wipe icebath home or session store"},
	// mv: a store at any operand, the bare home only as the source, so moving something into the home stays quiet
	{pattern: cmdPos + `mv\b[^;|&\n]*\s["']?(?:` + storeFile + `|` + homeBare + `(?=\s+[^\s;|&<>]))`,
		description: "delete/move/wipe icebath home or session store"},
	{pattern: cmdPos + `(?:cp|install|rsync)\b[^;|&\n]*\s["']?` + storeRoot + `(?=\s*(?:$|[;&|#<>\n]|\d+[<>]))`,
		description: "overwrite icebath session/credential store"},
	{pattern: cmdPos + `dd\b[^;|&\n]*\bof=["']?` + storeRoot, description: "overwrite icebath session/credential store"},
	{pattern: cmdPos + `tee\b[^;|&\n]*\s["']?` + storeRoot, description: "overwrite icebath session/credential store"},
	{pattern: `>[>|]?\s*["']?` + storeRoot, description: "overwrite icebath session/credential store"},
	// Keyed on the write verb, not a missing WHERE (where 1=1 deletes the same rows); a heredoc into a store prompts, its SQL past the line
	{pattern: cmdPos + `sqlite3\b(?=[^\n]*` + storeFile + `)(?=[^\n]*(?:\b(?:delete\s+from|drop\s+\w+|update\s+(?:or\s+\w+\s+)?\S+\s+(?:as\s+\S+\s+)?set` +
		`|insert\s+(?:or\s+\w+\s+)?into|replace\s+into|alter\s+table|vacuum(?!\s+(?:\w+\s+)?into))\b|\.restore\b|(?<!<)<<(?!<)))`,
		description: "modify icebath session store via sqlite3"},
	// In-place edits change the file without a redirect, tee or cp
	{pattern: `\bsed\s+-[^\s]*i.*(?:` + userSensitive + `)[^\s"']*`, description: "in-place edit of sensitive credential/SSH/shell-rc path"},
	{pattern: `\bsed\s+--in-place\b.*(?:` + userSensitive + `)[^\s"']*`, description: "in-place edit of sensitive credential/SSH/shell-rc path (long flag)"},
	{pattern: `\b(?:perl|ruby)\b.*(?:^|\s)-[^\s]*i\b.*(?:` + userSensitive + `)[^\s"']*`,
		description: "in-place edit of sensitive credential/SSH/shell-rc path (perl/ruby)"},
	{pattern: `\bsed\s+-[^\s]*i.*\s` + systemConfig, description: "in-place edit of system config"},
	{pattern: `\bsed\s+--in-place\b.*\s` + systemConfig, description: "in-place edit of system config (long flag)"},
	{pattern: `\bsed\s+-[^\s]*i.*(?:` + icebathConfig + `|` + icebathEnv + `)`, description: "in-place icebath config/env edit"},
	{pattern: `\bsed\s+--in-place\b.*(?:` + icebathConfig + `|` + icebathEnv + `)`, description: "in-place icebath config/env edit (long flag)"},
	{pattern: `\b(?:perl|ruby)\b.*(?:^|\s)-[^\s]*i\b.*(?:` + icebathConfig + `|` + icebathEnv + `)`, description: "in-place icebath config/env edit (perl/ruby)"},
	// Interpreter heredocs are execution findings; a shell heredoc runs whatever its body holds
	{pattern: `\b(?:` + shells + `)\s+<<`, description: "shell execution via heredoc"},
	// --h, --ha and --har are --hard: no other reset mode starts with h
	{pattern: gitPrefix + `reset\s+--h(?:a(?:r(?:d)?)?)?\b`, description: "git reset --hard (destroys uncommitted changes)"},
	// The flag is looked for in the push's own command, so a later grep -f or pkill -f is no force push; quotes are no boundary, since
	// the shell strips them before git reads the word
	{pattern: gitPush + gitPushArgs + gitPushArgStart + `--forc[a-z]*\b`, description: "git force push (rewrites remote history)"},
	// -o takes the rest of a short cluster as its value: -ofoo is push option foo
	{pattern: gitPush + gitPushArgs + gitPushArgStart + `-(?!-)[a-np-z]*f[a-z]*\b`, description: "git force push short flag (rewrites remote history)"},
	// A push option's value (-o +foo) is no refspec; the scan ends on a non-blank so the whole blank run sits before the value
	{pattern: gitPush + gitPushArgs + `(?<!\s)(?<!\s-o)(?<!\s--push-option)\s+["']?\+[^\s;&|\n]+`, description: "git force push (rewrites remote history)"},
	// icebath config set or unset of an approvals key rewrites the agent's own approval policy; the rule is the reader's
	{description: policySetting, match: policyMatch(basePolicy)},
	{pattern: gitPrefix + `clean\s+-[^\s]*f`, description: "git clean with force (deletes untracked files)"},
	// Only the capital -D is a forced delete; the variant keeps the case of words that start with a dash
	{pattern: gitPrefix + `branch\s+(?-i:-D)\b`, description: "git branch force delete"},
	{pattern: gitPrefix + `branch\b[^;|&\n]*?(?:-d\b|--delete\b)[^;|&\n]*?(?:-f\b|--force\b)`, description: "git branch force delete (long flags)"},
	{pattern: gitPrefix + `branch\b[^;|&\n]*?(?:-f\b|--force\b)[^;|&\n]*?(?:-d\b|--delete\b)`, description: "git branch force delete (long flags, force-first)"},
	{pattern: `\bchmod\s+\+x\b.*[;&|]+\s*\./`, description: "chmod +x followed by immediate execution"},
	// Without a terminal, sudo that succeeds reads its password from stdin (-S) or an askpass (-A); -s and -a chain privileges
	{pattern: `\bsudo\b[^;|&\n]*?\s+(?:-s\b|--st[a-z]*\b|-a\b|--a[a-z]*\b)`, description: "sudo with privilege flag (stdin/askpass/shell/list)"},
	{pattern: `\bsudo\b[^;|&\n]*?\s+-[a-z]*[sa][a-z]*\b`, description: "sudo with combined-flag privilege escalation"},
	// Uninstalls can remove software outside the project (npm uninstall -g); the options may take one word each
	{pattern: cmdPos + `npm\s+` + pkgOpts + `(?:uninstall|unlink|remove|rm|r|un)\b`, description: "package manager uninstall"},
	{pattern: cmdPos + `pnpm\s+` + pkgOpts + `(?:uninstall|remove|rm|un)\b`, description: "package manager uninstall"},
	{pattern: cmdPos + `yarn\s+` + pkgOpts + `(?:global\s+)?(?:uninstall|remove)\b`, description: "package manager uninstall"},
	{pattern: cmdPos + `pip(?:3)?\s+` + pkgOpts + `uninstall\b`, description: "package manager uninstall"},
	{pattern: cmdPos + `brew\s+` + pkgOpts + `(?:uninstall|remove|rm)\b`, description: "package manager uninstall"},
}

// Dangerous rules read on the variant with quoted prose blanked: glob and brace characters are data inside quotes, and so is a quoted
// download and run
var dangerousMasked = strs.Set(
	"find dynamic shell word may expand to destructive flag",
	"dynamic shell word may expand to arbitrary program execution flag",
	"execute a just-downloaded file",
)

// Rules about what a command carries rather than the program that runs it, each asked about on its own, so an approved pipe to a shell
// does not let a credential upload through
var contentRules = strs.Set(credentialUpload, "pipe a credential file into a curl/wget upload (possible exfiltration)", InvisibleUnicode)

// Programs that run quoted text as a script, so a quoted | ri -r given to them is code, not prose: the launchers and every carrier
var psQuotedLaunchers = strs.Set(append([]string{"ssh", "iex", "invoke-expression", "invoke-command", "icm", "pwsh", "powershell", "wsl",
	"runas", "start-process", "start-job", "saps", "cmd"}, slices.Sorted(maps.Keys(carriers))...)...)

// Symbols that take a variation selector for text or emoji presentation: the two emoji blocks and the singletons with the Unicode Emoji
// property. Digits, # and * are not here: a selector after a letter or digit is the hiding signal
const (
	emojiRange = `\U0001F000-\U0001FAFF\u2600-\u27BF`
	emojiBases = `\u00a9\u00ae\u203c\u2049\u2122\u2139\u2194-\u2199\u21a9\u21aa\u231a\u231b\u2328\u23cf\u23e9-\u23f3\u23f8-\u23fa\u24c2\u25aa` +
		`\u25ab\u25b6\u25c0\u25fb-\u25fe\u2934\u2935\u2b05-\u2b07\u2b1b\u2b1c\u2b50\u2b55\u3030\u303d\u3297\u3299` + emojiRange
)

var (
	hardline         = compile(hardlineRules)
	hardlineNoWhatIf = compile(strictWhatIf(hardlineRules))
	dangerous        = compile(dangerousRules)
	// Place of the policy rule, which each reader fills with its own
	policyRow = slices.IndexFunc(dangerousRules, func(r rule) bool { return r.description == policySetting })
	// Variation selectors that show nothing, read on the raw command, except after the symbols they belong to and in a keycap (a digit, #
	// or *, the selector and U+20E3)
	hiddenSelectors = regexp2.MustCompile(dialect(`(?<![`+emojiBases+`])(?!(?<=[0-9#*])\ufe0f\u20e3)[\ufe00-\ufe0f\U000e0100-\U000e01ef]`),
		regexp2.None)
)

// Match of the policy rule as a matcher row
func policyMatch(re *regexp2.Regexp) func(shell.Lexer, string) bool {
	return func(_ shell.Lexer, text string) bool { return matches(re, text) }
}

// Whether the compiled rule matches the text
func fires(l shell.Lexer, c compiled, text string) bool {
	if c.match != nil {
		return c.match(l, text)
	}
	return matches(c.re, text)
}
