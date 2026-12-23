package detect

import (
	"maps"
	"slices"
	"sync"

	"github.com/dlclark/regexp2/v2"

	"github.com/lotekrelay/icebath/v2/internal/approvals/shell"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Hardline rules always block execution regardless of approval mode (irreversible filesystem/disk destruction, shutdown, fork bombs).
var hardlineRules = append([]rule{
	// Root paths collapsing to / (/, //, /., /../.., or trailing globs); / rm -rf / * splits root and glob across two words.
	{pattern: rmFlags + hardlineRmPath(`/(?:(?:\.\.?)?/)*(?:\.\.?)?\**|/ \*`, rmPathEnd), description: "recursive delete of root filesystem"},
	// Drive roots (C:/, c:/*, or quoted bare "C:" followed by root slash), narrowed by PowerShell rm with a literal -Include.
	{pattern: cmdPos + `rm\s+` + psIncludeNarrows + `(-[^\s]*\s+)*` +
		hardlineRmPath(`[a-z]:/(?:(?:\.\.?)?/)*(?:\.\.?)?\**|[a-z]:/ \*|[a-z]:(?=["']["']?/)`, rmPathEnd), description: "recursive delete of drive root"},
	{pattern: rmFlags + `(?:` + hardlineRmPath(hardlineSystemDirs, rmPathEnd) + `|` + quotedRootSystemDir + `)`,
		description: "recursive delete of system directory"},
	{pattern: rmFlags + hardlineRmPath(`(?:~|\$\{?HOME\}?)(?:/?|/\*)?`, rmPathEnd), description: "recursive delete of home directory"},
	// Program rules require command position so quoted prose is not flagged.
	{pattern: cmdPos + `mkfs(\.[a-z0-9]+)?\b`, description: "format filesystem (mkfs)"},
	{pattern: cmdPos + `dd\b[^\n]*\bof=/dev/(sd|nvme|hd|mmcblk|vd|xvd)[a-z0-9]*`, description: "dd to raw block device"},
	// Positionless rules evaluate on prose-masked text.
	{pattern: `>\s*/dev/(sd|nvme|hd|mmcblk|vd|xvd)[a-z0-9]*\b`, description: "redirect to raw block device"},
	{pattern: `:\(\)\s*\{\s*:\s*\|\s*:\s*&\s*\}\s*;\s*:`, description: "fork bomb"},
	{pattern: cmdPos + `kill\s+(-[^\s]+\s+)*-1\b`, description: "kill all processes"},
	{pattern: cmdPos + `(shutdown|reboot|halt|poweroff)\b(?!-|\.(?!exe\b))`, description: "system shutdown/reboot"},
	{pattern: cmdPos + `init\s+[06]\b`, description: "init 0/6 (shutdown/reboot)"},
	{pattern: cmdPos + `systemctl\s+(poweroff|reboot|halt|kexec)\b`, description: "systemctl poweroff/reboot"},
	{pattern: cmdPos + `telinit\s+[06]\b`, description: "telinit 0/6 (shutdown/reboot)"},
	// The settings files of the icebath folder and of every profile hold the approval rules, the server's address and password and every
	// other setting, so a command never writes, moves or deletes them. A person changes them with /settings or /approvals.
	{pattern: `>[>|]?\s*["']?` + icebathSettings, description: SettingsRedirect},
	{pattern: cmdPos + `(?:g?sed|perl|ruby|yq)\b[^;|&\n]*\s(?:-(?!-)[a-z]*i|--in-?place\b)[^;|&\n]*` + icebathSettings,
		description: SettingsWrite},
	{pattern: cmdPos + `(?:g?tee|g?truncate|g?rm|g?unlink|g?shred|g?mv|set-content|add-content|clear-content|out-file|remove-item|ri|del|` +
		`erase|move-item|mi|move|new-item|ni)\b[^;|&\n]*\s["']?` + icebathSettings, description: SettingsWrite},
	// A copy, install, sync or link writes only its last operand.
	{pattern: cmdPos + `(?:g?cp|g?install|rsync|g?ln|copy-item|cpi|copy)\b[^;|&\n]*\s["']?` + icebathSettings +
		`["']?(?=\s*(?:$|[;&|#<>\n)]|\d+[<>]))`, description: SettingsWrite},
	{pattern: cmdPos + `dd\b[^;|&\n]*\bof=["']?` + icebathSettings, description: SettingsWrite},
}, windowsHardlineRules(cmdPos)...)

// Descriptions of the hardline rules that keep the icebath settings files out of reach of a command.
const (
	// A program writes, moves or deletes a settings file of the icebath folder or of a profile.
	SettingsWrite = "write, move or delete an icebath settings file (config.yaml or a keys file)"
	// A redirection overwrites or appends to a settings file of the icebath folder or of a profile.
	SettingsRedirect = "overwrite an icebath settings file (config.yaml or a keys file) via redirection"
)

// Hardline rules evaluated with quoted prose blanked because they match without command-position anchoring.
var hardlineMasked = strs.Set("redirect to raw block device", "fork bomb", SettingsRedirect)

// strictWhatIf removes -WhatIf exemptions when -WhatIf does not preview every guarded statement in the command.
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

// Rule description constants referenced by matcher dispatch and Reader configuration.
const (
	credentialUpload = "upload a secret or credential file via curl/wget (possible exfiltration)"
	psPipeAlias      = "PowerShell destructive delete (alias after pipe)"
)

// Dangerous rules requiring approval before execution, with custom matchers where patterns cannot stay linear.
var dangerousRules = []rule{
	// Match both POSIX root / and Windows drive roots (e.g., X:/).
	{pattern: `\brm\s+(-[^\s]*\s+)*["']?(?:[a-z]:)?/`, description: "delete in root path"},
	{pattern: `\brm\s+-[^\s]*r`, description: "recursive delete"},
	{pattern: `\brm\s+--recursive\b`, description: "recursive delete (long flag)"},
	// GNU rm permits flags after operands within the same command segment before --.
	{pattern: `\brm\s+(?!--(?:\s|$))(?:(?!\s--(?:\s|$))[^\n"';|&])*\s(?:-[a-z]*r[a-z]*\b|--recursive\b)`,
		description: "recursive delete (flags after operands)"},
	{pattern: `\bcmd(?:\.exe)?\s+/(?:c|k)\s+.*\b(?:del|erase|rd|rmdir)\b`, description: "Windows cmd destructive delete"},
	// PowerShell executes its first positional token after switches and optional -Command (so -File c:\del-logs\run.ps1 is excluded).
	{pattern: `\b(?:powershell|pwsh)(?:\.exe)?\b(?:\s+-\S+)*\s+(?:-(?:command|c)\s+)?["']?` + psDeleteVerb + `\b`,
		description: "Windows PowerShell destructive delete"},
	// Match PowerShell delete verbs appearing after |, ;, {, or ( inside an inline script argument.
	{pattern: psExeAtCmdPos + `(?:\s+-\S+)*\s+(?:"[^"\n]*|'[^'\n]*)[|;{(]\s*` + psDeleteVerb + `(?![\w-])`,
		description: "Windows PowerShell destructive delete (later in the script)"},
	// An encoded command or encoded arguments, read by the PowerShell switch table: every prefix and alias PowerShell accepts for
	// them, with the value as the next word or attached by a colon, and no other switch that merely starts with the same letters.
	{description: "PowerShell encoded command execution", match: func(l shell.Lexer, text string) bool { return powershellEncoded(l, text, 0) }},
	// PowerShell accepts unambiguous switch prefixes (e.g., -r for -Recurse, -fo for -Force).
	{pattern: `\bremove-item\b[^\n;|&]*\s(?:` + psRecurse + `|` + psForce + `)`, description: "PowerShell destructive delete (Remove-Item)"},
	{pattern: `\|\s*` + psDeleteVerb + `(?![\w-])[^\n;|&]*\s(?:` + psRecurse + `|` + psForce + `)`, description: psPipeAlias},
	{pattern: `\b(?:del|erase|rd|rmdir)\s+(?:/[a-z]\s+)*/[sq]\b`, description: "Windows destructive delete (recursive/quiet switch)"},
	{pattern: `\b(?:iwr|invoke-webrequest|invoke-restmethod|irm|curl|wget)\b[^\n]*\|\s*(?:iex|invoke-expression)\b`,
		description: "pipe remote content to PowerShell (iwr | iex)"},
	{pattern: `\b(?:iex|invoke-expression)\s*\(\s*(?:iwr|invoke-webrequest|invoke-restmethod|irm)\b`,
		description: "execute remote content via Invoke-Expression"},
	{pattern: `\btaskkill\b[^\n]*\s/f\b`, description: "force kill processes (taskkill /F)"},
	// -Force is the only F switch on Stop-Process and Stop-Service, so -f unambiguously means -Force.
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
	// Flag persistent registry writes while ignoring read-only queries.
	{pattern: `\breg(?:\.exe)?\s+(?:add|import|copy|restore|load|unload)\b`, description: "registry write (reg add/import/copy/restore/load/unload)"},
	{pattern: `\bregedit(?:\.exe)?\s+[/-]s\b`, description: "registry write (regedit /s silent .reg import)"},
	// Short aliases only trigger when targeting a registry provider path, stopping at the next verb to stay linear.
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
	// Require WHERE within the same SQL DELETE statement (stopping at statement terminators, comments, or quotes).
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
	{description: "execute a just-downloaded file", match: func(l shell.Lexer, text string) bool { return fetchThenRun().search(l, text) }},
	{description: "reverse shell via /dev/tcp or /dev/udp redirect", match: func(l shell.Lexer, text string) bool { return devSocketRedirect(l, text) }},
	// Match -e/-c inside the netcat/socat segment, allowing quoted flags and redirections while stopping at # comments.
	{pattern: cmdPos + `(?:\S*/)?(?:nc|ncat|netcat)(?:\.\w+)?(?=[\s<>]|&>)(?:[^\n;&|#]|(?<!\s)#|(?<=[<>])&|(?<![<>])&(?=>))*\s["']?` +
		`(?:(?-i:-[a-zA-Z]*[ec])\b|--(?:sh-)?exec\b)`, description: "reverse shell via netcat -e/-c"},
	{pattern: cmdPos + `(?:\S*/)?socat(?:\.\w+)?(?=[\s<>]|&>)(?:[^\n;&|#]|(?<!\s)#|(?<=[<>])&|(?<![<>])&(?=>))*\b(?:exec|system):`,
		description: "reverse shell via socat EXEC:/SYSTEM:"},
	// Cloud instance metadata endpoints expose live host credentials.
	{pattern: `(?<![\d.])(?:169\.254\.169\.254|100\.100\.100\.200)(?![\d.])|(?<![\w.-])metadata\.google\.internal(?![\w.-])|fd00:ec2::254`,
		description: "cloud metadata endpoint access (instance credentials)"},
	{pattern: `\b(base64|base32|base16)\s+(?:-[dD]|--decode)\b.*\|\s*\b(?:` + shells + `)\b`, description: "pipe decoded content to shell (possible command obfuscation)"},
	{pattern: `\bxxd\s+-r\b.*\|\s*\b(?:` + shells + `)\b`, description: "pipe xxd-decoded content to shell (possible command obfuscation)"},
	{pattern: `\becho\b[^|]*\|\s*\btr\b[^|]*\|\s*\b(?:` + shells + `)\b`, description: "pipe tr-transformed output to shell (possible command obfuscation)"},
	{pattern: `\bopenssl\b.*\b(?:base64|enc)\b[^|]*\s+-[dD]\b[^|]*\|\s*\b(?:` + shells + `)\b`,
		description: "pipe openssl-decoded content to shell (possible command obfuscation)"},
	// Match request-body uploads carrying secret variables or credential files (excluding headers like -H "Authorization: ...").
	{pattern: uploadFlag + `(?:[\s=]+|(?=[@"'$]))(?:"[^"]*(?:` + secretVar + `|` + secretFile + `)|'[^']*` + secretFile + `|\$\([^)]*` + secretFile +
		`|\S*?(?:` + secretVar + `|` + secretFile + `))`, description: credentialUpload},
	{pattern: secretFile + `[^|;&\n]*\|[^;&|\n]*\b(?:curl|wget)\b[^;&|\n]*` + uploadFlag,
		description: "pipe a credential file into a curl/wget upload (possible exfiltration)"},
	// Invisible/bidi Unicode controls (excluding ZWJ inside emoji sequences).
	{pattern: `[\u200b\u200c\u200e\u200f\u202a-\u202e\u2060-\u2064\u2066-\u2069\ufeff\u180e\U000e0000-\U000e007f]|(?<![` + emojiRange +
		`\ufe0f])\u200d|\u200d(?![` + emojiRange + `])`, description: InvisibleUnicode},
	{pattern: `\btee\b.*["']?` + sensitiveTarget, description: "overwrite system file via tee"},
	{pattern: `>>?\s*["']?` + sensitiveTarget, description: "overwrite system file via redirection"},
	{pattern: `\btee\b.*["']?` + projectSensitive + `["']?` + targetBound, description: "overwrite project env/config via tee"},
	{pattern: `>>?\s*["']?` + projectSensitive + `["']?` + targetBound, description: "overwrite project env/config via redirection"},
	{pattern: `\bxargs\s+.*\brm\b`, description: "xargs with rm"},
	{pattern: `\bfind\b.*-exec(?:dir)?\s+(/\S*/)?rm\b`, description: "find -exec/-execdir rm"},
	// Brace and glob expansions that can expand to destructive find/tool flags (evaluated on prose-masked variants).
	{pattern: cmdPos + `find\s[^;|&\n]*(?<!\S)-(?:\{[^}\s]*(?:delete|exec(?:dir)?)[^}\s]*\}|(?:del(?:ete?)?|exec(?:dir)?)[*?\[])`,
		description: "find dynamic shell word may expand to destructive flag"},
	{pattern: `\bfind\b.*-delete\b`, description: "find -delete"},
	{pattern: `\b(?:rg|sort|ag|man)\b[^;|&\n]*(?<!\S)--(?:pre|hostname-bin|compress-program|pager|html)(?:\{|[*?\[])`,
		description: "dynamic shell word may expand to arbitrary program execution flag"},
	// Check daemon-redirect flags/env vars before container lifecycle rules so redirects report the more specific reason.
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
	// Flag destructive container/volume removals and prunes (image/network operations are excluded).
	{pattern: `\b(?:docker|podman)\s+` + globalFlags + `(?:rm|container\s+(?:rm|remove))\b`, description: "docker/podman rm (container destruction)"},
	{pattern: `\bdocker(?:-compose|\s+compose)\s+` + globalFlags + `rm\b`, description: "docker compose rm (container destruction)"},
	{pattern: `\b(?:docker|podman)\s+` + globalFlags + `volume\s+(?:rm|remove|prune)\b`,
		description: "docker/podman volume rm/prune (volume data destruction)"},
	{pattern: `\b(?:docker|podman)\s+` + globalFlags + `(?:container\s+prune|system\s+(?:prune|reset))\b`,
		description: "docker/podman container/system prune, podman system reset (deletes stopped containers and unused data)"},
	// The icebath program by name or as the last part of a path, never a folder named icebath (pkill -f /srv/icebath/worker.py).
	{pattern: `\b(pkill|killall)\b[^\n;|&]*` + icebathWord, description: "kill icebath processes by name (self-termination)"},
	{pattern: `\bkill\b.*\$\(\s*(pgrep|pidof)\b`, description: "kill process via pgrep/pidof expansion (self-termination)"},
	{pattern: `\bkill\b.*` + "`" + `\s*(pgrep|pidof)\b`, description: "kill process via backtick pgrep/pidof expansion (self-termination)"},
	// Use two lookaheads so loops constructing labels earlier in the command still match. Every launchd label of an icebath server starts
	// with app.icebath.server; a plist that only lies in a folder named icebath is no icebath service.
	{pattern: `\A(?=[\s\S]*\blaunchctl\s+(?:stop|kickstart|bootout|unload|kill|disable|remove)\b)(?=[\s\S]*` + serviceName + `)`,
		description: "stop/restart icebath launchd service (stops the server running this session)"},
	{pattern: `\b(cp|mv|install)\b.*\s` + systemConfig, description: "copy/move file into system config path"},
	// cp, mv, and install write only to their final operand.
	{pattern: `\b(cp|mv|install)\b.*\s["']?` + projectSensitive + `["']?` + commandTail, description: "overwrite project env/config file"},
	{pattern: `\b(cp|mv|install)\b.*\s["']?` + sensitiveTarget + `[^\s"']*["']?` + commandTail,
		description: "copy/move file into sensitive credential/SSH/shell-rc path"},
	// touch, mkdir, and ln create files/links at target paths, excluding touch -r reference operands and checking only ln's final operand.
	{pattern: cmdPos + `(?:touch|mkdir)\s(?:[^\n;&|]*\s)?(?:(?<!\s-r\s)(?<!\s--reference\s)|(?<=\s--\s-r\s)|(?<=\s--\s--reference\s))["']?` + homeCreate,
		description: "create a file in a sensitive credential/SSH/shell-rc path"},
	{pattern: cmdPos + `ln\s[^\n;&|]*\s["']?` + homeCreate + `[^\s"'<>;&|)` + "`" + `]*+["']?(?:\s*+\d*+[<>]++&?\s*+[^\s<>;&|)` + "`" +
		`]*+)*+\s*+(?:[\n;&|)` + "`" + `]|$)`, description: "link a file into a sensitive credential/SSH/shell-rc path"},
	// Protect icebath home directories and stores; cp/install/rsync only trigger when targeting a store as the destination.
	{pattern: cmdPos + `(?:rm|unlink|shred|truncate)\b[^;|&\n]*\s["']?` + storePath, description: "delete/move/wipe icebath home or session store"},
	// Match mv on any store operand, or bare home directory as source.
	{pattern: cmdPos + `mv\b[^;|&\n]*\s["']?(?:` + storeFile + `|` + homeBare + `(?=\s+[^\s;|&<>]))`,
		description: "delete/move/wipe icebath home or session store"},
	{pattern: cmdPos + `(?:cp|install|rsync)\b[^;|&\n]*\s["']?` + storeRoot + `(?=\s*(?:$|[;&|#<>\n]|\d+[<>]))`,
		description: "overwrite icebath session/credential store"},
	{pattern: cmdPos + `dd\b[^;|&\n]*\bof=["']?` + storeRoot, description: "overwrite icebath session/credential store"},
	{pattern: cmdPos + `tee\b[^;|&\n]*\s["']?` + storeRoot, description: "overwrite icebath session/credential store"},
	{pattern: `>[>|]?\s*["']?` + storeRoot, description: "overwrite icebath session/credential store"},
	// Overridden per Reader with the credential locations it was given.
	{description: credentialDelete, match: credentialMatch(credentialDeleting(config.Secrets{}))},
	{description: credentialOverwrite, match: credentialMatch(credentialOverwriting(config.Secrets{}))},
	// Match sqlite3 write statements, .restore, and heredocs targeting a protected store.
	{pattern: cmdPos + `sqlite3\b(?=[^\n]*` + storeFile + `)(?=[^\n]*(?:\b(?:delete\s+from|drop\s+\w+|update\s+(?:or\s+\w+\s+)?\S+\s+(?:as\s+\S+\s+)?set` +
		`|insert\s+(?:or\s+\w+\s+)?into|replace\s+into|alter\s+table|vacuum(?!\s+(?:\w+\s+)?into))\b|\.restore\b|(?<!<)<<(?!<)))`,
		description: "modify icebath session store via sqlite3"},
	// In-place file modification flags.
	{pattern: `\bsed\s+-[^\s]*i.*(?:` + userSensitive + `)[^\s"']*`, description: "in-place edit of sensitive credential/SSH/shell-rc path"},
	{pattern: `\bsed\s+--in-place\b.*(?:` + userSensitive + `)[^\s"']*`, description: "in-place edit of sensitive credential/SSH/shell-rc path (long flag)"},
	{pattern: `\b(?:perl|ruby)\b.*(?:^|\s)-[^\s]*i\b.*(?:` + userSensitive + `)[^\s"']*`,
		description: "in-place edit of sensitive credential/SSH/shell-rc path (perl/ruby)"},
	{pattern: `\bsed\s+-[^\s]*i.*\s` + systemConfig, description: "in-place edit of system config"},
	{pattern: `\bsed\s+--in-place\b.*\s` + systemConfig, description: "in-place edit of system config (long flag)"},
	// Interpreter heredocs are tracked by execFindings, while shell heredocs execute arbitrary script bodies.
	{pattern: `\b(?:` + shells + `)\s+<<`, description: "shell execution via heredoc"},
	// --h, --ha, and --har abbreviate --hard (no other git reset mode starts with h).
	{pattern: gitPrefix + `reset\s+--h(?:a(?:r(?:d)?)?)?\b`, description: "git reset --hard (destroys uncommitted changes)"},
	// Scope force-flag checks to the git push segment so subsequent commands (e.g., grep -f) do not trigger.
	{pattern: gitPush + gitPushArgs + gitPushArgStart + `--forc[a-z]*\b`, description: "git force push (rewrites remote history)"},
	// -o consumes the rest of a short cluster (e.g., -ofoo is push option "foo").
	{pattern: gitPush + gitPushArgs + gitPushArgStart + `-(?!-)[a-np-z]*f[a-z]*\b`, description: "git force push short flag (rewrites remote history)"},
	// Exclude push option values like -o +foo from matching +refspec force pushes.
	{pattern: gitPush + gitPushArgs + `(?<!\s)(?<!\s-o)(?<!\s--push-option)\s+["']?\+[^\s;&|\n]+`, description: "git force push (rewrites remote history)"},
	{pattern: gitPrefix + `clean\s+-[^\s]*f`, description: "git clean with force (deletes untracked files)"},
	// Match uppercase -D only (variants preserve flag case).
	{pattern: gitPrefix + `branch\s+(?-i:-D)\b`, description: "git branch force delete"},
	{pattern: gitPrefix + `branch\b[^;|&\n]*?(?:-d\b|--delete\b)[^;|&\n]*?(?:-f\b|--force\b)`, description: "git branch force delete (long flags)"},
	{pattern: gitPrefix + `branch\b[^;|&\n]*?(?:-f\b|--force\b)[^;|&\n]*?(?:-d\b|--delete\b)`, description: "git branch force delete (long flags, force-first)"},
	{pattern: `\bchmod\s+\+x\b.*[;&|]+\s*\./`, description: "chmod +x followed by immediate execution"},
	// Non-interactive sudo privilege/stdin/askpass flags.
	{pattern: `\bsudo\b[^;|&\n]*?\s+(?:-s\b|--st[a-z]*\b|-a\b|--a[a-z]*\b)`, description: "sudo with privilege flag (stdin/askpass/shell/list)"},
	{pattern: `\bsudo\b[^;|&\n]*?\s+-[a-z]*[sa][a-z]*\b`, description: "sudo with combined-flag privilege escalation"},
	// Package manager uninstall commands.
	{pattern: cmdPos + `npm\s+` + pkgOpts + `(?:uninstall|unlink|remove|rm|r|un)\b`, description: "package manager uninstall"},
	{pattern: cmdPos + `pnpm\s+` + pkgOpts + `(?:uninstall|remove|rm|un)\b`, description: "package manager uninstall"},
	{pattern: cmdPos + `yarn\s+` + pkgOpts + `(?:global\s+)?(?:uninstall|remove)\b`, description: "package manager uninstall"},
	{pattern: cmdPos + `pip(?:3)?\s+` + pkgOpts + `uninstall\b`, description: "package manager uninstall"},
	{pattern: cmdPos + `brew\s+` + pkgOpts + `(?:uninstall|remove|rm)\b`, description: "package manager uninstall"},
}

// Dangerous rules evaluated with quoted prose blanked (glob/brace expansion and download-then-run).
var dangerousMasked = strs.Set(
	"find dynamic shell word may expand to destructive flag",
	"dynamic shell word may expand to arbitrary program execution flag",
	"execute a just-downloaded file",
)

// Content rules evaluated independently so approving an outer pipe-to-shell does not allow credential uploads or hidden controls.
var contentRules = strs.Set(credentialUpload, "pipe a credential file into a curl/wget upload (possible exfiltration)", InvisibleUnicode)

// PowerShell and Windows launchers and eval/source carriers execute quoted arguments as scripts rather than passive text.
// Shells recognized by shell.ShellName and wrappers that pass strings to a shell (ssh, wsl, su -c, watch) do the same (see quotedLauncher).
var psQuotedLaunchers = strs.Set(append([]string{"iex", "invoke-expression", "invoke-command", "icm", "pwsh", "powershell", "runas",
	"start-process", "start-job", "saps", "cmd"}, slices.Sorted(maps.Keys(carriers))...)...)

// Emoji codepoints that legitimately accept variation selectors (selectors after other characters signal obfuscation).
const (
	emojiRange = `\U0001F000-\U0001FAFF\u2600-\u27BF`
	emojiBases = `\u00a9\u00ae\u203c\u2049\u2122\u2139\u2194-\u2199\u21a9\u21aa\u231a\u231b\u2328\u23cf\u23e9-\u23f3\u23f8-\u23fa\u24c2\u25aa` +
		`\u25ab\u25b6\u25c0\u25fb-\u25fe\u2934\u2935\u2b05-\u2b07\u2b1b\u2b1c\u2b50\u2b55\u3030\u303d\u3297\u3299` + emojiRange
)

// Rule tables compiled the first time a command is read against them.
var (
	hardline         = sync.OnceValue(func() []compiled { return compile(hardlineRules) })
	hardlineNoWhatIf = sync.OnceValue(func() []compiled { return compile(strictWhatIf(hardlineRules)) })
	dangerous        = sync.OnceValue(func() []compiled { return compile(dangerousRules) })
)

var (
	// Indexes of the credential rule rows replaced per Reader instance.
	deleteRow    = slices.IndexFunc(dangerousRules, func(r rule) bool { return r.description == credentialDelete })
	overwriteRow = slices.IndexFunc(dangerousRules, func(r rule) bool { return r.description == credentialOverwrite })
	// Variation selectors outside valid emoji or keycap sequences.
	hiddenSelectors = python(`(?<![`+emojiBases+`])(?!(?<=[0-9#*])\ufe0f\u20e3)[\ufe00-\ufe0f\U000e0100-\U000e01ef]`, regexp2.None)
)

// fires reports whether compiled rule c matches text.
func fires(l shell.Lexer, c compiled, text string) bool {
	if c.match != nil {
		return c.match(l, text)
	}
	return matches(c.re, text)
}
