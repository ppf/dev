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
		{"api_key colon", "api_key: abcd1234efgh", "key=value credential"},
		{"json api_key", `{"api_key": "real_secret_value_99"}`, "key=value credential"},
		{"bearer header", "Authorization: Bearer abcdef123456secret", "Bearer authorization header"},
		{"private key", "-----BEGIN RSA PRIVATE KEY-----\nMIIE...", "private key block"},
		{"aws key", "AKIAIOSFODNN7REALKEY", "AWS access key ID"},
		{"url creds", "https://user:s3cr3tp4ss@db.example.com/app", "credentials embedded in URL"},
		{"github token", "ghp_0123456789abcdefghij0123456789abcd", "GitHub token"},
		{"github pat", "github_pat_0123456789_abcdefghij0123456789", "GitHub fine-grained token"},
		{"slack token", "xoxb-1234567890-abcdef", "Slack token"},
		{"openai sk-proj key", "sk-proj-0123456789abcdefghij0123", "API secret key (sk-)"},
		{"anthropic sk-ant key", "sk-ant-api03-0123456789abcdefghij0123", "API secret key (sk-)"},
		{"google api key", "AIzaSyD0123456789abcdefghijklmnopqrstuv", "Google API key"},
		{"jwt token", "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTYifQ.signature12345", "JWT token"},
		{"single-quoted env", "DB_PASSWORD='s3cretvalue'", "key=value credential"},
		{"backtick value", "token: `ghx-real-value`", "key=value credential"},
		{"php array entry", "'password' => 'hunter22x'", "key=value credential"},
		{"password with embedded dollar", "password=hunter2$abc", "key=value credential"},
		{"password with embedded example", "password=myExamplePw9", "key=value credential"},
		// Key name mentioning example/placeholder must NOT exempt a real credential value!
		{"key with real value not exempted by key name", "example_token=realSecretValue999", "key=value credential"},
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
		{"env placeholder", "api_key=${MY_API_KEY}"},
		{"json env placeholder", `{"api_key": "${MY_API_KEY}"}`},
		{"angle placeholder", "password: <from 1Password vault Dev>"},
		{"redacted", "token: redacted"},
		{"stars", "secret=********"},
		{"aws doc example", "AKIAIOSFODNN7EXAMPLE"},
		{"location note", "Use GITHUB_TOKEN from ~/.config/gh/hosts.yml"},
		{"kebab filename sk substring", "See [[ask-with-askuserquestion]] and task-9832-pytania-do-ustalenia.md"},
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
