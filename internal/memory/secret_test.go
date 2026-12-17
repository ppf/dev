package memory

import (
	"strings"
	"testing"
)

func TestCheckSecrets(t *testing.T) {
	blocked := []struct {
		name, text, wantLabel string
	}{
		{"key=value password", "password = mySuperSecretValue123", "key=value credential"},
		{"Polish password", "hasło: synthetic-value1", "key=value credential"},
		{"ASCII Polish password", "haslo=synthetic-value", "key=value credential"},
		{"pwd assignment", "pwd=synthetic-value", "key=value credential"},
		{"env-style pass", "DB_PASS=synthetic", "key=value credential"},
		{"json pass", `{"pass": "synthetic1"}`, "key=value credential"},
		{"json pass without digits", `{"pass": "synthetic"}`, "key=value credential"},
		{"yaml env-style pass", "DB_PASS: synthetic", "key=value credential"},
		{"spaced pwd assignment", "pwd = 'synthetic'", "key=value credential"},
		{"bold Polish password", "**hasło:** synthetic1", "key=value credential"},
		{"code-styled Polish password", "`hasło`: synthetic1", "key=value credential"},
		{"numeric Polish password", "hasło: 8391027465", "key=value credential"},
		{"password like a file name", "pass: synthetic1.abc", "key=value credential"},
		{"password like a date", "pass: 2024-01-01synthetic", "key=value credential"},
		{"password after a slash", "pass=/synthetic1", "key=value credential"},
		{"password like a ticket", "pass: synthetic-1234", "key=value credential"},
		{"ruby-style pass", `"pass" => "synthetic"`, "key=value credential"},
		{"numeric password ending a sentence", "hasło: 8391027465.", "key=value credential"},
		{"bold numeric password", "**hasło: 8391027465**", "key=value credential"},
		{"code-styled env-style pass", "`DB_PASS`: synthetic", "key=value credential"},
		{"code-styled pass assignment", "`pass` = `synthetic`", "key=value credential"},
		{"bold Polish assignment", "**hasło** = synthetic", "key=value credential"},
		{"password like 1Password", "pass=1Password123", "key=value credential"},
		{"pass in a list", "- pass: synthetic1", "key=value credential"},
		{"pass after a login", "login: me, pass: synthetic1", "key=value credential"},
		{"pass setting", "pass: synthetic-value1", "key=value credential"},
		{"api_key colon", "api_key: abcd12" + "34efgh", "key=value credential"},
		{"json api_key", `{"api_key": "real_secre` + `t_value_99"}`, "key=value credential"},
		{"bearer header", "Authorization: Bearer abcdef123" + "456secret", "Bearer authorization header"},
		{"private key", "-----BEGIN RSA " + "PRIVATE KEY-----\nMIIE...", "private key block"},
		{"aws key", "AKIAIOSFOD" + "NN7REALKEY", "AWS access key ID"},
		{"url creds", "https://user:s3cr3" + "tp4ss@db.example.com/app", "credentials embedded in URL"},
		{"uppercase https url creds", "HTTPS://user:s3cr3" + "tp4ss@db.example.com/app", "credentials embedded in URL"},
		{"uppercase postgres url creds", "POSTGRES://admin:s3cr3" + "tp4ss@db.example.com:5432/app", "credentials embedded in URL"},
		{"mixed-case url creds", "Http://user:s3cr3" + "tp4ss@db.example.com/app", "credentials embedded in URL"},
		{"github token", "ghp_0123456789abcde" + "fghij0123456789abcd", "GitHub token"},
		{"github pat", "github_pat_0123456789" + "_abcdefghij0123456789", "GitHub fine-grained token"},
		{"slack token", "xoxb-123456" + "7890-abcdef", "Slack token"},
		{"openai sk-proj key", "sk-proj-01234567" + "89abcdefghij0123", "API secret key (sk-)"},
		{"anthropic sk-ant key", "sk-ant-api03-01234" + "56789abcdefghij0123", "API secret key (sk-)"},
		{"google api key", "AIzaSyD0123456789ab" + "cdefghijklmnopqrstuv", "Google API key"},
		{"jwt token", "eyJhbGciOiJIUzI1NiJ9.eyJzdWIi" + "OiIxMjM0NTYifQ.signature12345", "JWT token"},
		{"single-quoted env", "DB_PASSWORD='s3cretvalue'", "key=value credential"},
		{"backtick value", "token: `ghx-real-value`", "key=value credential"},
		{"php array entry", "'password' => 'hunter22x'", "key=value credential"},
		{"password with embedded dollar", "password=hunter2$abc", "key=value credential"},
		{"password with embedded example", "password=myExamplePw9", "key=value credential"},
		// Key name mentioning example/placeholder must NOT exempt a real credential value!
		{"key with real value not exempted by key name", "example_token=realSecre" + "tValue999", "key=value credential"},
	}
	for _, tc := range blocked {
		err := CheckSecrets(tc.text)
		if err == nil {
			t.Errorf("%s: expected error, got nil", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.wantLabel) {
			t.Errorf("%s: err = %q, want label %q", tc.name, err.Error(), tc.wantLabel)
		}
	}

	allowed := []struct {
		name, text string
	}{
		{"empty", ""},
		{"pass in prose", "Make sure the changes pass the integration test."},
		{"bypass in prose", "bypass: proxy2host, bypass=redirect"},
		{"compass in prose", "compass=northeast"},
		{"pass before a colon in prose", "Tests pass: everything green; PASS: trzeba sprawdzić"},
		{"pass before a date or file", "first pass: `2026-11-24-contract.md`, second pass: quota2.go"},
		{"pass before a version or date", "pass: v0.120.0, pass: 2026-11-24T10:00Z"},
		{"pass before a reference", "first pass: PR#384, pass: ECOMPLUGIN-82, pass: https://github.com/ppf/dev/pull/384"},
		{"pass after a word", "First pass: OAuth2 support. Tests pass: 65b388e7, first-pass: round2fix"},
		{"pwd call", "pwd=os.getcwd()"},
		{"placeholder ending a sentence", "Set DB_PASS=$DB_PASS."},
		{"go test output", "--- PASS: TestSHA256 (0.01s)"},
		{"pass count", "pass=125/125, pass: 125/125"},
		{"password location", "Hasło: 1Password. Hasło: op://Dev/db1/password"},
		{"pwd variable path", "pwd=$HOME/project1"},
		{"Polish password location", "Hasło: przechowywane w 1Password"},
		{"pwd path", "pwd=/Users/me/project1"},
		{"pwd command", "pwd=$(pwd)/out1"},
		{"short key placeholder", "pass: ${DB_PASS2}"},
		{"env placeholder", "api_key=${MY_API_KEY}"},
		{"json env placeholder", `{"api_key": "${MY_API_KEY}"}`},
		{"angle placeholder", "password: <from 1Password vault Dev>"},
		{"redacted", "token: redacted"},
		{"stars", "secret=********"},
		{"aws doc example", "AKIAIOSFOD" + "NN7EXAMPLE"},
		{"location note", "Use GITHUB_TOKEN from ~/.config/gh/hosts.yml"},
		{"kebab filename sk substring", "See [[ask-with-ask" + "userquestion]] and task-9832-pytani" + "a-do-ustalenia.md"},
		{"php scope operator", "Token::setExtranetUser and Password::createPhraseWithNumbers()"},
		{"atlassian header sentinel", `jira-write -H "X-Atlassian-Token: no-check"`},
		{"regex example", `preg_replace('/(password=)(.+?)\b/', '$1***REDACTED***', $cmd)`},
		{"backtick flag", "leaked `--db-password=`/`--admin-password=` in stderr"},
		{"newline after colon", "Token:\nStored in vault"},
		{"single-quoted placeholder", "password: 'redacted'"},
	}
	for _, tc := range allowed {
		if err := CheckSecrets(tc.text); err != nil {
			t.Errorf("%s: unexpected error: %v", tc.name, err)
		}
	}
}
