package redact

import "testing"

// A key names a secret only by a word of it: camel case humps and separators split words, a plural s is part of one, password words end a
// word wherever they start, and the tool names that glue the keyword on count whole
func TestSecretKeyReadsWords(t *testing.T) {
	for key, want := range map[string]bool{
		"API_KEY": true, "DB_PW": true, "clientSecret": true, "APIToken": true, "secretKey": true, "AUTH_TOKENS": true,
		"dbpassword": true, "rootpasswd": true, "PGPASSWORD": true, `"MYSQL_PWD"`: true, "sshpass": true, "s3.secret-key": true,
		"KEYBOARD": false, "secretary": false, "Secretary": false, "tokenizer": false, "author": false, "passwordless": false,
		"PWD": false, "credentialing": false, "monkey": false,
	} {
		if got := secretKey(key); got != want {
			t.Errorf("secretKey(%q) = %v, not %v", key, got, want)
		}
		if SecretKey(key) != secretKey(key) {
			t.Errorf("SecretKey(%q) differs from the package's own test", key)
		}
	}
}

// Whether an assignment masks follows the shared gate: lookups, markers and switches keep; with the keyword check the key must name a
// secret; a reference or path keeps under any key but a password one unless a segment is opaque; then the key or the value's shape decides
func TestSecretAssignmentGate(t *testing.T) {
	for _, c := range []struct {
		key, value  string
		check, want bool
	}{
		{"API_KEY", "os.getenv('API_KEY')", true, false},
		{"apiKey", "process.env.API_KEY", false, false},
		{"API_KEY", "***", true, false},
		{"API_KEY", "«redacted:ghp_...»", true, false},
		{"redact_secrets", "true", true, false},
		{"API_TOKEN", "None", true, false},
		{"SSH_AUTH_SOCK", "$HOME/.ssh/agent.sock", true, false},
		{"SSH_AUTH_SOCK", "$(gpgconf", true, false},
		{"DOCKER_AUTH_CONFIG", "/home/u/.docker", true, false},
		{"AWS_SECRET_ACCESS_KEY", "/wJalrXUtnFEMIK7MDENG/bPxRfiCYEXAMPLEKEY", true, true},
		{"DB_PASSWORD", "/etc/app/secret", true, true},
		{"DB_PASSWORD", "$HOME/pw", true, true},
		{"DB_PASSWORD", "hunter2", true, true},
		{"MAX_TOKENS", "100", true, false},
		{"KEYBOARD", "us-intl-Zq9xLmP2kk3", true, false},
		{"cache_key", "local", true, false},
		{"cache_key", "a8f5f167f44f4964e6c998dee827110c", true, true},
		{"signing_key", "abc", true, true},
		{"encryptKey", "true", false, false},
		{"master_key", "default", true, false},
		{"encryption_key", "<your key>", true, false},
		{"encryption_key", "<hunter2>", true, true},
		{"secret_key", "<your key>", true, true},
		{"PGPASSWORD", "x", true, true},
		{"token", "CPU", false, false},
		{"token", "Zq7x9LmP2kk3", false, true},
		{"BEARER", "abc", false, true},
		{"BEARER", "abc", true, false},
	} {
		if got := secretAssignment(c.key, c.value, c.check); got != c.want {
			t.Errorf("secretAssignment(%q, %q, %v) = %v, not %v", c.key, c.value, c.check, got, c.want)
		}
	}
}

// A value has the shape of a credential when it is a marker, long hex, a long opaque token, or long enough and mixing character classes
func TestOpaqueShapes(t *testing.T) {
	for value, want := range map[string]bool{
		"***": true, "«redacted:sk-...»": true, "a8f5f167f44f4964": true, "abcdefghijklmnopqrst": true, "Zq7x9LmP2kk3": true,
		"a8f5f167f44f496": true, "CPU": false, "abc123": false, "abcdefghijklmnopqrs": false, "all lower case words": false,
		"local": false,
	} {
		if got := opaque(value); got != want {
			t.Errorf("opaque(%q) = %v, not %v", value, got, want)
		}
	}
}

// A field of a mapping holds a credential by a known name, an upper case environment name, a credential word ending any name, or a
// qualifier before a closing key word; names that only start with such a word or name another kind of key keep
func TestSecretFieldNames(t *testing.T) {
	for key, want := range map[string]bool{
		"api_key": true, "Authorization": true, "BRAVE_API_KEY": true, "UserPassword": true, "sessionToken": true, "clientApiKey": true,
		"aws_secret_access_key": true, "SECRET_KEY": true, "privateKey": true, "signing_key": true, "hmac_key": true,
		"access_key": true, "ſecret": true,
		"token_count": false, "TOKEN_COUNT": false, "PASSWORD_POLICY": false, "SECRET_NAME": false, "key": false, "public_key": false,
		"hotkey": false, "key_id": false, "model": false,
	} {
		if got := SecretField(key); got != want {
			t.Errorf("SecretField(%q) = %v, not %v", key, got, want)
		}
	}
	if got := keyWords("awsSecretAccessKey"); len(got) != 4 || got[1] != "secret" || got[3] != "key" {
		t.Errorf("keyWords split a camel case name as %q", got)
	}
}

// A value that only names where its credential lives is a reference, quoted or not; a literal, a substitution whose arguments are the
// value, a default after the name and key material inside an expression are not
func TestReferenceValues(t *testing.T) {
	for _, value := range []string{
		"$API_KEY", "${API_KEY}", "${env:API_KEY}", "${opts.key}", `\${KEY}`, "$env:API_KEY", "{token}", "%s", "%(token)s",
		"%API_KEY%", "process.env.API_KEY", "import.meta.env.VITE_KEY", "$(cat key.txt)", "$(gh auth token)",
		"$(op read op://vault/item/field)", "$(vault kv get -field=token secret/svc)", "$(cat $HOME/key)",
		"{{ secrets.API_KEY }}", "{{ secrets['API_KEY'] }}", "{{ .Values.apiKey | b64enc }}", "{{", "<token>", "<api-key>",
		`"${API_KEY}"`, " $TOKEN ", "${API_KEY})", "${KEY}`",
	} {
		if !Reference(value) {
			t.Errorf("Reference(%q) is false", value)
		}
	}
	for _, value := range []string{
		"Zq7x9LmP2kk3", "${X}Zq7x9LmP2kk3", "$(echo Zq7x9LmP2kk3)", "${API_KEY:-Zq7x9LmP2kk3}", "$(printf AbCdEfGh12345678)",
		"$opaqueValueZq7x9", "$(cat <<<ab-cd-ef)", "$(vault login ab-cd-ef)", "$(gh auth login --with-token abc)",
		"$(vault read auth/token/lookup token=abc)", "{{ 'ab-cd-ef' }}", "{{ abcdefgh12345678 }}", "$(cat abcdefghijklmnopqrstu)",
		"`${KEY}`",
	} {
		if Reference(value) {
			t.Errorf("Reference(%q) is true", value)
		}
	}
}

// A key word written with a dotless or a dotted i, as a Turkish upper casing writes CREDENTIAL, is that word, as Python's case folding
// reads it, and a sample in angle brackets holding one is still a sample
func TestSecretKeyTurkishI(t *testing.T) {
	dotless, dotted := string(rune(0x131)), string(rune(0x130))
	for _, key := range []string{"CREDENT" + dotted + "AL", "db_credent" + dotless + "al"} {
		if !secretKey(key) || !strongKeyword.MatchString(key) {
			t.Errorf("the key %q is no secret key", key)
		}
	}
	if !configSample.MatchString("<your-ap" + dotless + "-key>") {
		t.Errorf("a sample in angle brackets with a dotless i is no sample")
	}
}
