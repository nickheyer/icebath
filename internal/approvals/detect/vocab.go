package detect

// Paths the rules name, matched on lowered text in the ~, $home and ${home} spellings the user home fold leaves behind. The icebath
// home's own spellings, its config.yaml and .env and its stores, are in store.go
const (
	// The user's ssh folder or anything in it
	sshPath = `(?:~|\$home|\$\{home\})/\.ssh(?:/|$)`
	// A project's .env or one of its variants such as .env.local, at any depth
	projectEnv = `(?:(?:/|\.{1,2}/)?(?:[^\s/"'` + "`" + `]+/)*\.env(?:\.[^/\s"'` + "`" + `]+)?)`
	// A project's config.yaml, at any depth
	projectConfig = `(?:(?:/|\.{1,2}/)?(?:[^\s/"'` + "`" + `]+/)*config\.yaml)`
	// The login shell's startup files
	shellRcFiles = `(?:~|\$home|\$\{home\})/(?:\.bashrc|\.zshrc|\.profile|\.bash_profile|\.zprofile)\b`
	// Files in the user home that hold passwords and tokens for other programs
	credentialFiles = `(?:~|\$home|\$\{home\})/\.(?:netrc|pgpass|npmrc|pypirc)\b`
	// The user home as the start of a path
	homePrefix = `(?:~|\$home|\$\{home\})/`
	// A file whose content is a secret: ssh keys, the icebath .env, credential files, a project .env, cloud and tool credentials, the
	// system password files and private key names
	secretFile = `(?:` + sshPath + `|` + icebathEnv + `|` + credentialFiles + `|` + projectEnv + `(?![\w-])` +
		`|` + homePrefix + `\.(?:aws/credentials|git-credentials|config/gh/hosts\.yml|docker/config\.json|kube/config)\b` +
		`|/etc/(?:shadow|passwd)\b|\bid_(?:rsa|ed25519|ecdsa|dsa)\b)`
	// A shell variable whose name says it holds a secret
	secretVar = `\$\{?\w*(?:key|token|secret|passwd|password|credential)\w*\}?`
	// Flags of curl and wget whose argument becomes a request body or an uploaded file. The short ones are read with their case: curl -D
	// dumps headers and -f fails
	uploadFlag = `(?<!\S)(?:(?-i:-[a-zA-Z]*[dFT])|--data(?:-binary|-raw|-urlencode|-ascii)?|--form(?:-string)?|--upload-file|--json` +
		`|--post-(?:data|file)|--body-(?:data|file))`
	// Global flags before a subcommand, each with an optional value. Every flag has one parse, a dash and its possessive rest, and a
	// value cannot be a flag itself, so a long run that never reaches the subcommand fails in linear time
	globalFlags = `(?:-\S++(?:\s++(?!-\S)\S++)?\s++)*`
	// System configuration, with macOS's /private spellings of the folders /etc, /var, /tmp and /home link to
	systemConfig = `(?:/etc/|/private/(?:etc|var|tmp|home)/)`
	// Targets a write to which changes the system, logins or icebath's own settings
	sensitiveTarget = `(?:` + systemConfig + `|/dev/sd|` + sshPath + `|` + icebathEnv + `|` + icebathConfig + `|` + shellRcFiles + `|` +
		credentialFiles + `)`
	// The user's own sensitive files: ssh, shell startup and credential files
	userSensitive = `(?:` + sshPath + `|` + shellRcFiles + `|` + credentialFiles + `)`
	// Targets of touch, mkdir and ln in the user home and the icebath home. /etc is out of their reach, so mkdir -p /etc/apt/keyrings is
	// not taken for a credential write
	homeSensitive = `(?:` + userSensitive + `|` + icebathEnv + `|` + icebathConfig + `)`
	// The same targets for touch, mkdir and ln, where a named file must end the shell word: ln -s a ~/.bashrc.bak and touch
	// ~/.bashrc.d/x name a neighbour. Anything below ~/.ssh/ counts, and so does a bare ~/.ssh, the folder itself. A glued redirect
	// ends the word too
	homeCreate = `(?:` + sshPath + `|(?:` + homePrefix + `\.ssh|` + shellRcFiles + `|` + credentialFiles + `|` + icebathEnv + `|` +
		icebathConfig + `)(?=["'\s;&|)` + "`" + `<>]|$))`
	// A project's .env or config.yaml
	projectSensitive = `(?:` + projectEnv + `|` + projectConfig + `)`
	// Rest of a command after a cp, mv or install destination: the sensitive path counts only as the last argument, so cp config.yaml
	// backup.yaml reads it as the source
	commandTail = `(?:\s*(?:&&|\|\||;).*)?$`
	// End of a path a redirect or tee writes, whatever follows it. A glued # belongs to the file name, as in .env#backup
	targetBound = `(?=[\s;&|<>"']|$)`
)

// Where a command starts, for rules about the program a command runs rather than text anywhere in it
const (
	// A program spelled with its folders, as /sbin/reboot, ./rm or C:/.../shutdown.exe. A folder never crosses the ) closing a
	// substitution, an = or a redirect: ls $(pwd)/reboot is data, and ICEBATH_HOME=/tmp/x icebath and socat>/tmp/log name no folder
	cmdPath = `(?:/?+(?:[^\s/)=<>]++/)*+)?+`
	// A multi-call binary before its applet, whose own options choose no applet: busybox --help reboot runs no reboot
	multiCall = `(?:` + cmdPath + `(?:busybox|toybox)\b\s++)?+`
	// A command position: the start, a newline, a backtick or $(, then sudo with its flags, env with its assignments, exec, nohup,
	// setsid and time. The separators ; & | reach the rules as newlines, marked by the quote-aware pass, so quoted data such as
	// grep '(safe|rm -rf /)' is never read as a command. Every run is possessive and only the last newline of a blank-line run starts a
	// match, so a failed match never splits a run of blanks again. Wrappers such as nice and timeout are peeled before the rules read
	cmdPos = `(?:^|\n(?![^\S\n]*+\n)|` + "`" + `|\$\()\s*+(?:sudo\s++(?:-[^\s]++\s++)*+)?(?:env\s++(?:\w+=\S*+\s++)*+)?` +
		`(?:(?:exec|nohup|setsid|time)\s++)*+\s*+` + multiCall + cmdPath
)

// Paths an rm on the hardline floor deletes. A quoted path must end its shell word past the parts that collapse to the same root, which
// may be quoted too: "$HOME"/* is the home, "$HOME"/build a folder below it, and a quoted * is a name rather than a glob. Every repeat is
// possessive, each piece ending at a / or a quote, so the scan stays linear
const (
	// Parts that name the folder they follow: ./, ../ and /
	rmCollapseSeg = `(?:(?:\.\.?)?/)*+(?:\.\.?)?`
	// What may follow a quoted root and still name it: bare or quoted collapse parts, then a glob, up to the end of the word
	rmCollapseTail = `(?:(?:\.\.?)?/|\.\.?(?=["']/)|"` + rmCollapseSeg + `"|'` + rmCollapseSeg + `')*+(?:\.\.?)?\**+(?=\s|$|[)` + "`" +
		`;|&])`
	// The system folders whose recursive delete has no way back. A trailing slash names the same folder, and . or .. before the glob
	// climbs: /etc/../* is /*
	hardlineSystemDirs = `(?:/home|/root|/etc|/usr|/var|/bin|/sbin|/boot|/lib)(?:/++(?:\.\.?+/++)*+\*?)?+`
	// A quoted root glued to a system folder's name is one shell word: rm -rf "/"etc deletes /etc, and so do "/""etc" and "/"e"tc", the
	// quotes in the name taken out. One closing quote: the tail takes "" pairs
	quotedRootSystemDir = `["']/+["']["']*(?:h["']*o["']*m["']*e|r["']*o["']*o["']*t|e["']*t["']*c|u["']*s["']*r|v["']*a["']*r` +
		`|b["']*i["']*n|s["']*b["']*i["']*n|b["']*o["']*o["']*t|l["']*i["']*b)["']?` + rmCollapseTail
	// rm, Git Bash's rm.exe too, at a command position with its flags, so rm -rf / as data in git commit -m "..." never reaches the floor
	rmFlags = cmdPos + `rm(?:\.exe)?\s+(-[^\s]*\s+)*`
	// Lifts the drive-root rules when this PowerShell delete carries a literal -Include that narrows it, as *.tmp does. Not after cmd's
	// /s or GNU's --, where it is a file name, not inside quotes or a comment, not for *, *.*, a list or $x, and never past a ) that
	// closes rm's own $(...) or subshell: echo $(rm -rf C:/) -Include x gives the flag to echo
	psIncludeNarrows = `(?!(?!(?:[^\r\n;&|]*\s)?(?:/s\b|--(?:\s|$)))(?:[^\r\n;&|#"'` + "`" + `)]|"[^"\n]*"|'[^'\n]*')*[^\S\r\n]-inc[a-z]*` +
		`(?::|\s+)["']?(?=[^\s,;&|"'$` + "`" + `(){}@]*[^\s,;&|"'$` + "`" + `(){}@*?.])[^\s,;&|"'$` + "`" + `(){}@]+["']?(?!\s*,)` +
		`(?:[\s;&|)]|$))`
)

// Path an rm on the hardline floor deletes: one of the alternatives quoted whole, up to the end of its shell word past collapse parts,
// or bare and followed by tail, which ends the operand
func hardlineRmPath(alt, tail string) string {
	return `(?:["'](?:` + alt + `)["']` + rmCollapseTail + `|(?:` + alt + `)` + tail + `)`
}

// End of a bare operand of an rm on the hardline floor: a blank, the end, or the ) ` ; | & that close or chain it, so $(rm -rf /) is read
const rmPathEnd = `(?:\s|$|[)` + "`" + `;|&])`

// Words of package managers and shells
const (
	// Global options of a package manager, each with at most one value that is not a flag
	pkgOpts = `(?:-[^\s]+(?:\s+[^-\s][^\s]*)?\s+)*`
	// Shells that run a script or -c code, one list for every pipe, decode, process substitution and heredoc rule
	shells = `bash|sh|zsh|ksh|dash`
	// Shells that read a script piped to them: fish, csh, tcsh and ash too, which take no part in the -c payload scan
	pipeShells = shells + `|fish|csh|tcsh|ash`
)

// PowerShell takes any prefix of a parameter that names it alone: -r is -Recurse and -fo is -Force. On Remove-Item and
// Remove-ItemProperty a bare -f is also -Filter and refuses to run; on Stop-Process and Stop-Service -Force is the only F parameter
const (
	psRecurse    = `-r(?:e(?:c(?:u(?:r(?:s(?:e)?)?)?)?)?)?\b`
	psForce      = `-fo(?:r(?:c(?:e)?)?)?\b`
	psForceOnlyF = `-f(?:o(?:r(?:c(?:e)?)?)?)?\b`
	psDeleteVerb = `(?:remove-item|rmdir|erase|del|rd|ri|rm)`
	// Options of a launcher in front of powershell, each with at most one value, and assignments
	psLauncherOptions = `(?:\s+-\S+(?:\s+[^\s;&|=-][^\s=]*(?!\S))?|\s+\w+=\S*)*`
	// powershell or pwsh as the program a command runs: at the start, after a separator or an opener, behind a launcher (sudo -u bob,
	// env FOO=1, timeout 5, xargs, wsl, busybox), after cmd /c, or as the remote command of ssh, which with cmd /c may quote it. A folder
	// may come before the name. The folder excludes (){} and backticks and the blanks before the program are possessive, and only the
	// last newline of a blank-line run starts a match, so no run is scanned again from each of its positions
	psExeAtCmdPos = `(?:^|[;&|({` + "`" + `]|\n(?![^\S\n]*+\n)` +
		`|(?:^|[;&|({` + "`" + `]|\n(?![^\S\n]*+\n))\s*+(?:sudo|doas|env|exec|nohup|start|time|nice|command|xargs|wsl|busybox|timeout\s+\S+)` +
		psLauncherOptions + `\s` +
		`|\bcmd(?:\.exe)?\s+/[ck]\s+["']?` +
		`|(?:^|[;&|({` + "`" + `]|\n(?![^\S\n]*+\n))[^\S\n]*+ssh(?:[^\S\n]+-[^\s;&|]+(?:[^\S\n]+[^\s;&|-][^\s;&|]*)?)*[^\S\n]+[^\s;&|-][^\s;&|]*` +
		`[^\S\n]+["']?)\s*+(?:[^\s;&|"'(){}\x60]*[\\/])?(?:powershell|pwsh)(?:\.exe)?(?=\s)`
	// PowerShell verbs and aliases that write a registry key when given a provider path
	regWriteVerb = `(?:sp|si|ni|set-item|new-item|md|mkdir)`
)
