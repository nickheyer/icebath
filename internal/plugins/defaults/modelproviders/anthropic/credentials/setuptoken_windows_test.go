//go:build windows

package credentials

// claudeName is the file name of the fake claude program, a batch script.
const claudeName = "claude.cmd"

// claudeScripts are the scripts of the fake claude program, by what it does.
var claudeScripts = map[scenario]string{
	signs: "@echo off\r\n" +
		"echo Browser did not open? Use the link below to sign in:\r\n" +
		"echo.\r\n" +
		"echo https://claude.example.test/oauth/authorize?code=true^&state=first-half\r\n" +
		"echo -second-half^&scope=user\r\n" +
		"echo.\r\n" +
		"set /p code=Paste code here if prompted ^> \r\n" +
		"if \"%code%\"==\"the-code#the-state\" goto signed\r\n" +
		"echo That code did not work.\r\n" +
		"exit /b 1\r\n" +
		":signed\r\n" +
		"echo Your OAuth token, valid for one year:\r\n" +
		"echo.\r\n" +
		"echo sk-ant-oat01-fake_Token-123\r\n" +
		"echo.\r\n" +
		"echo Store this token securely.\r\n" +
		"exit /b 0\r\n",
	quiet: "@echo off\r\n" +
		"echo Nothing to set up here.\r\n" +
		"exit /b 0\r\n",
	waits: "@echo off\r\n" +
		"echo Use the link below to sign in:\r\n" +
		"echo https://claude.example.test/oauth/authorize?state=waiting\r\n" +
		"echo.\r\n" +
		"set /p code=\r\n" +
		"echo Got %code%\r\n",
	saves: "@echo off\r\n" +
		"echo {\"claudeAiOauth\":{\"accessToken\":\"sk-ant-oat01-from-file\",\"refreshToken\":\"refresh-r\",\"expiresAt\":9999999999999}}> " +
		"\"%CLAUDE_CONFIG_DIR%\\.credentials.json\"\r\n" +
		"echo Signed in to Claude Code.\r\n" +
		"exit /b 0\r\n",
}
