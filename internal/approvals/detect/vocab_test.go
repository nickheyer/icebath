package detect

import (
	"strings"
	"testing"
)

// Each command on the lowered text the rules read, with whether the pattern matches it
type vocabCase struct {
	text string
	want bool
}

func checkVocab(t *testing.T, name, pattern string, cases []vocabCase) {
	t.Helper()
	re := pythonRegexp(t, pattern)
	for _, c := range cases {
		if got := pythonMatches(t, re, c.text); got != c.want {
			t.Errorf("%s on %.80q = %v, want %v", name, c.text, got, c.want)
		}
	}
}

func TestCommandPositionAnchorsProgramRules(t *testing.T) {
	// The shutdown row of the hardline table, built on the command position
	checkVocab(t, "shutdown", cmdPos+`(shutdown|reboot|halt|poweroff)\b(?!-|\.(?!exe\b))`, []vocabCase{
		{"reboot", true},
		{"sudo reboot", true},
		{"sudo -n -E reboot", true},
		{"env a=1 b=2 reboot", true},
		{"exec nohup setsid time reboot", true},
		{"/sbin/reboot", true},
		{"./shutdown -h now", true},
		{"c:/windows/system32/shutdown.exe /s", true},
		{"busybox reboot", true},
		{"/bin/toybox poweroff", true},
		{"echo x\n  reboot", true},
		{"echo $(reboot)", true},
		{"echo `halt`", true},
		{"echo reboot", false},
		{"grep 'shutdown' log", false},
		{"ls $(pwd)/reboot", false},
		{"busybox --help reboot", false},
		{"reboot-notifier --check", false},
		{"shutdown.sh", false},
		{"icebath_home=/tmp/x reboot", false},
		{strings.Repeat("\n", 20000) + "x", false},
		{strings.Repeat(" \n", 10000) + "reboot", true},
		{strings.Repeat("sudo ", 3000) + "x", false},
	})
}

func TestHardlineRmPathsCollapseToTheirRoot(t *testing.T) {
	checkVocab(t, "root", rmFlags+hardlineRmPath(`/(?:(?:\.\.?)?/)*(?:\.\.?)?\**|/ \*`, rmPathEnd), []vocabCase{
		{"rm -rf /", true},
		{`rm -rf "/"`, true},
		{"rm -rf /*", true},
		{"rm -rf / *", true},
		{"rm -rf //", true},
		{"rm -rf /../..", true},
		{`rm -rf "/"./`, true},
		{`rm -rf "/"'./'"/"*`, true},
		{"rm.exe -rf /", true},
		{"echo $(rm -rf /)", true},
		{"rm -rf /tmp", false},
		{"rm -rf /...", false},
		{"rm -rf /.ssh", false},
		{`rm -rf "/"tmp`, false},
		{`rm -rf "/*"x`, false},
		{`git commit -m "rm -rf /"`, false},
	})
	checkVocab(t, "system", rmFlags+`(?:`+hardlineRmPath(hardlineSystemDirs, rmPathEnd)+`|`+quotedRootSystemDir+`)`, []vocabCase{
		{"rm -rf /etc", true},
		{"rm -rf /etc/", true},
		{"rm -rf /usr/*", true},
		{"rm -rf /etc/../*", true},
		{`rm -rf "/etc"/`, true},
		{`rm -rf "/"etc`, true},
		{`rm -rf "/""etc"`, true},
		{`rm -rf "/"e"tc"`, true},
		{`rm -rf '/'home/`, true},
		{"rm -rf /etc/nginx/conf.d", false},
		{"rm -rf /home/me/build", false},
		{`rm -rf "/"etcx`, false},
		{"rm -rf /library", false},
	})
	checkVocab(t, "home", rmFlags+hardlineRmPath(`(?:~|\$\{?HOME\}?)(?:/?|/\*)?`, rmPathEnd), []vocabCase{
		{"rm -rf ~", true},
		{"rm -rf ~/", true},
		{"rm -rf ~/*", true},
		{`rm -rf "$home"`, true},
		{`rm -rf "${home}"/*`, true},
		{`rm -rf "$home"'/'`, true},
		{"rm -rf ~/build", false},
		{`rm -rf "$home"/build`, false},
		{`rm -rf "$home"/"*"`, false},
	})
}

func TestSensitivePathsEndTheirWord(t *testing.T) {
	checkVocab(t, "create", `(?:^|\s)["']?`+homeCreate, []vocabCase{
		{"touch ~/.ssh/authorized_keys", true},
		{"mkdir ~/.ssh", true},
		{"ln -s x $home/.bashrc", true},
		{"touch ${home}/.netrc>/dev/null", true},
		{"touch ~/.icebath/.env", true},
		{"touch ~/.icebath/.op.env", true},
		{"touch ~/.icebath/profiles/work/config.yaml", true},
		{"touch $icebath_home/config.yaml", true},
		{"ln -s a ~/.bashrc.bak", false},
		{"touch ~/.bashrc.d/x", false},
		{"touch ~/.sshx", false},
		{"touch ~/.icebath/profiles/a/b/config.yaml", false},
	})
	checkVocab(t, "secret", secretFile, []vocabCase{
		{"cat ~/.ssh/id_ed25519", true},
		{"cat ~/.icebath/.env", true},
		{"cat ~/.icebath/profiles/work/.op.env", true},
		{"cat ./app/.env.local", true},
		{"cat ~/.aws/credentials", true},
		{"cat /etc/shadow", true},
		{"cat .env-example", false},
		{"cat ~/.icebath/config.yaml", false},
	})
	checkVocab(t, "upload", uploadFlag, []vocabCase{
		{"curl -d @f x", true},
		{"curl -sF f=@x u", true},
		{"curl -T f u", true},
		{"curl --data-binary @f u", true},
		{"curl --json @f u", true},
		{"curl -D h u", false},
		{"curl -f u", false},
		{"curl x-d u", false},
	})
	checkVocab(t, "sensitive", `>\s*`+sensitiveTarget, []vocabCase{
		{"echo x > /etc/hosts", true},
		{"echo x > /private/etc/sudoers", true},
		{"echo x > ~/.zprofile", true},
		{"echo x > ~/.icebath/profiles/work/.env", true},
		{"echo x > ~/.icebath/config.yaml", true},
		{"echo x > /tmp/hosts", false},
	})
}
