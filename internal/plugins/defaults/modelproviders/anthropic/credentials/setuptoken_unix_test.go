//go:build !windows

package credentials

// claudeName is the file name of the fake claude program, a shell script.
const claudeName = "claude"

// claudeScripts are the scripts of the fake claude program, by what it does.
var claudeScripts = map[scenario]string{
	signs: `#!/bin/sh
echo "Browser did not open? Use the link below to sign in:"
echo ""
echo "https://claude.example.test/oauth/authorize?code=true&state=first-half"
echo "-second-half&scope=user"
echo ""
printf 'Paste code here if prompted > '
read -r code
if [ "$code" = "the-code#the-state" ]; then
	echo "Your OAuth token, valid for one year:"
	echo ""
	echo "sk-ant-oat01-fake_Token-123"
	echo ""
	echo "Store this token securely."
	exit 0
fi
echo "That code did not work."
exit 1
`,
	quiet: `#!/bin/sh
echo "Nothing to set up here."
exit 0
`,
	waits: `#!/bin/sh
echo "Use the link below to sign in:"
echo "https://claude.example.test/oauth/authorize?state=waiting"
echo ""
read -r code
echo "Got $code"
`,
	saves: `#!/bin/sh
printf '%s' '{"claudeAiOauth":{"accessToken":"sk-ant-oat01-from-file","refreshToken":"refresh-r","expiresAt":9999999999999}}' > "$CLAUDE_CONFIG_DIR/.credentials.json"
echo "Signed in to Claude Code."
exit 0
`,
}
