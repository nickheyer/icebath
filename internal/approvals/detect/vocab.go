package detect

// Sensitive paths and command-position fragments matched against lowercased, home-folded commands (icebath paths are in store.go).
const (
	// User .ssh directory or any subpath inside it.
	sshPath = `(?:~|\$home|\$\{home\})/\.ssh(?:/|$)`
	// Project .env or .env.* variant at any depth.
	projectEnv = `(?:(?:/|\.{1,2}/)?(?:[^\s/"'` + "`" + `]+/)*\.env(?:\.[^/\s"'` + "`" + `]+)?)`
	// Project config.yaml at any depth.
	projectConfig = `(?:(?:/|\.{1,2}/)?(?:[^\s/"'` + "`" + `]+/)*config\.yaml)`
	// Login shell startup rc/profile files.
	shellRcFiles = `(?:~|\$home|\$\{home\})/(?:\.bashrc|\.zshrc|\.profile|\.bash_profile|\.zprofile)\b`
	// User home credential files for common CLI tools.
	credentialFiles = `(?:~|\$home|\$\{home\})/\.(?:netrc|pgpass|npmrc|pypirc)\b`
	// Folded user home path prefix.
	homePrefix = `(?:~|\$home|\$\{home\})/`
	// Sensitive secret/credential file patterns.
	secretFile = `(?:` + sshPath + `|` + icebathEnv + `|` + credentialFiles + `|` + projectEnv + `(?![\w-])` +
		`|` + homePrefix + `\.(?:aws/credentials|git-credentials|config/gh/hosts\.yml|docker/config\.json|kube/config)\b` +
		`|/etc/(?:shadow|passwd)\b|\bid_(?:rsa|ed25519|ecdsa|dsa)\b)`
	// Shell variable name suggesting a secret or credential.
	secretVar = `\$\{?\w*(?:key|token|secret|passwd|password|credential)\w*\}?`
	// curl/wget flags taking a request body or uploaded file value (short flags are case-sensitive).
	uploadFlag = `(?<!\S)(?:(?-i:-[a-zA-Z]*[dFT])|--data(?:-binary|-raw|-urlencode|-ascii)?|--form(?:-string)?|--upload-file|--json` +
		`|--post-(?:data|file)|--body-(?:data|file))`
	// Possessive global flags before a subcommand. Values cannot begin with a dash so failed matches stay linear.
	globalFlags = `(?:-\S++(?:\s++(?!-\S)\S++)?\s++)*`
	// System config directories including macOS /private symlinks.
	systemConfig = `(?:/etc/|/private/(?:etc|var|tmp|home)/)`
	// High-sensitivity write targets (system config, raw disks, SSH, icebath config/env, shell rc, credential files).
	sensitiveTarget = `(?:` + systemConfig + `|/dev/sd|` + sshPath + `|` + icebathEnv + `|` + icebathConfig + `|` + shellRcFiles + `|` +
		credentialFiles + `)`
	// User-owned sensitive files.
	userSensitive = `(?:` + sshPath + `|` + shellRcFiles + `|` + credentialFiles + `)`
	// Sensitive targets under user/icebath homes for touch, mkdir, and ln (excludes /etc).
	homeSensitive = `(?:` + userSensitive + `|` + icebathEnv + `|` + icebathConfig + `)`
	// Word-bounded home creation targets for touch, mkdir, and ln so sibling names like ~/.bashrc.bak stay unflagged.
	homeCreate = `(?:` + sshPath + `|(?:` + homePrefix + `\.ssh|` + shellRcFiles + `|` + credentialFiles + `|` + icebathEnv + `|` +
		icebathConfig + `)(?=["'\s;&|)` + "`" + `<>]|$))`
	// Project .env or config.yaml.
	projectSensitive = `(?:` + projectEnv + `|` + projectConfig + `)`
	// End-of-command anchor so cp/mv/install only match when the sensitive file is the destination operand.
	commandTail = `(?:\s*(?:&&|\|\||;).*)?$`
	// Word boundary after a redirected or tee target path.
	targetBound = `(?=[\s;&|<>"']|$)`
)

// Command-position anchors for executable-based rules.
const (
	// Optional executable directory prefix; excludes ), =, <, and > so substitutions/assignments/redirects cannot pose as folders.
	cmdPath = `(?:/?+(?:[^\s/)=<>]++/)*+)?+`
	// Optional multi-call binary (busybox/toybox) preceding an applet name.
	multiCall = `(?:` + cmdPath + `(?:busybox|toybox)\b\s++)?+`
	// Command start anchor: string start, final newline of a blank run, backtick, or $(, followed by optional sudo/env/exec wrappers.
	cmdPos = `(?:^|\n(?![^\S\n]*+\n)|` + "`" + `|\$\()\s*+(?:sudo\s++(?:-[^\s]++\s++)*+)?(?:env\s++(?:\w+=\S*+\s++)*+)?` +
		`(?:(?:exec|nohup|setsid|time)\s++)*+\s*+` + multiCall + cmdPath
)

// Hardline rm path helpers matching operands that collapse to /, system directories, or ~/$HOME.
const (
	// Path segments that resolve back to their parent directory (./, ../, /).
	rmCollapseSeg = `(?:(?:\.\.?)?/)*+(?:\.\.?)?`
	// Collapse segments and optional trailing glob after a quoted root up to word end.
	rmCollapseTail = `(?:(?:\.\.?)?/|\.\.?(?=["']/)|"` + rmCollapseSeg + `"|'` + rmCollapseSeg + `')*+(?:\.\.?)?\**+(?=\s|$|[)` + "`" +
		`;|&])`
	// Critical top-level system directories, including traversal before globs (e.g., /etc/../*).
	hardlineSystemDirs = `(?:/home|/root|/etc|/usr|/var|/bin|/sbin|/boot|/lib)(?:/++(?:\.\.?+/++)*+\*?)?+`
	// Quoted root concatenated with a system directory name (e.g., "/"etc, "/""etc").
	quotedRootSystemDir = `["']/+["']["']*(?:h["']*o["']*m["']*e|r["']*o["']*o["']*t|e["']*t["']*c|u["']*s["']*r|v["']*a["']*r` +
		`|b["']*i["']*n|s["']*b["']*i["']*n|b["']*o["']*o["']*t|l["']*i["']*b)["']?` + rmCollapseTail
	// Command-position rm/rm.exe and leading flags.
	rmFlags = cmdPos + `rm(?:\.exe)?\s+(-[^\s]*\s+)*`
	// Negative lookahead lifting drive-root blocks when PowerShell rm has a literal narrowing -Include (e.g., *.tmp).
	psIncludeNarrows = `(?!(?!(?:[^\r\n;&|]*\s)?(?:/s\b|--(?:\s|$)))(?:[^\r\n;&|#"'` + "`" + `)]|"[^"\n]*"|'[^'\n]*')*[^\S\r\n]-inc[a-z]*` +
		`(?::|\s+)["']?(?=[^\s,;&|"'$` + "`" + `(){}@]*[^\s,;&|"'$` + "`" + `(){}@*?.])[^\s,;&|"'$` + "`" + `(){}@]+["']?(?!\s*,)` +
		`(?:[\s;&|)]|$))`
)

// hardlineRmPath matches a quoted operand with collapse tail or an unquoted operand ending in tail.
func hardlineRmPath(alt, tail string) string {
	return `(?:["'](?:` + alt + `)["']` + rmCollapseTail + `|(?:` + alt + `)` + tail + `)`
}

// Delimiter ending a bare rm operand on the hardline floor.
const rmPathEnd = `(?:\s|$|[)` + "`" + `;|&])`

// Package manager options and shell lists.
const (
	// Package manager global options before the subcommand.
	pkgOpts = `(?:-[^\s]+(?:\s+[^-\s][^\s]*)?\s+)*`
	// Shells supporting -c execution scanning.
	shells = `bash|sh|zsh|ksh|dash`
	// Additional shells scanned as pipeline sinks.
	pipeShells = shells + `|fish|csh|tcsh|ash`
)

// PowerShell parameter prefixes and launcher anchors (Remove-Item -f is -Filter, whereas Stop-Process/Stop-Service -f is -Force).
const (
	psRecurse    = `-r(?:e(?:c(?:u(?:r(?:s(?:e)?)?)?)?)?)?\b`
	psForce      = `-fo(?:r(?:c(?:e)?)?)?\b`
	psForceOnlyF = `-f(?:o(?:r(?:c(?:e)?)?)?)?\b`
	psDeleteVerb = `(?:remove-item|rmdir|erase|del|rd|ri|rm)`
	// Wrapper/launcher options and assignments preceding powershell/pwsh.
	psLauncherOptions = `(?:\s+-\S+(?:\s+[^\s;&|=-][^\s=]*(?!\S))?|\s+\w+=\S*)*`
	// Command-position anchor for powershell or pwsh across separators, launchers, cmd /c, and ssh.
	psExeAtCmdPos = `(?:^|[;&|({` + "`" + `]|\n(?![^\S\n]*+\n)` +
		`|(?:^|[;&|({` + "`" + `]|\n(?![^\S\n]*+\n))\s*+(?:sudo|doas|env|exec|nohup|start|time|nice|command|xargs|wsl|busybox|timeout\s+\S+)` +
		psLauncherOptions + `\s` +
		`|\bcmd(?:\.exe)?\s+/[ck]\s+["']?` +
		`|(?:^|[;&|({` + "`" + `]|\n(?![^\S\n]*+\n))[^\S\n]*+ssh(?:[^\S\n]+-[^\s;&|]+(?:[^\S\n]+[^\s;&|-][^\s;&|]*)?)*[^\S\n]+[^\s;&|-][^\s;&|]*` +
		`[^\S\n]+["']?)\s*+(?:[^\s;&|"'(){}\x60]*[\\/])?(?:powershell|pwsh)(?:\.exe)?(?=\s)`
	// PowerShell verbs/aliases that write registry entries when given a registry provider path.
	regWriteVerb = `(?:sp|si|ni|set-item|new-item|md|mkdir)`
)
