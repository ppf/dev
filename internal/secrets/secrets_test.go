package secrets

import "testing"

func TestCheckURLSchemeCaseInsensitive(t *testing.T) {
	blocked := []struct {
		name string
		text string
	}{
		{"lowercase https", "https://user:s3cr3" + "tp4ss@example.com/path"},
		{"uppercase HTTPS", "HTTPS://user:s3cr3" + "tp4ss@example.com/path"},
		{"uppercase POSTGRES", "POSTGRES://admin:s3cr3" + "tp4ss@db.example.com:5432/app"},
		{"mixed-case Http", "Http://user:s3cr3" + "tp4ss@example.com/path"},
		{"mixed-case Postgres", "Postgres://admin:s3cr3" + "tp4ss@db.example.com/app"},
	}
	for _, tc := range blocked {
		label, found := Check(tc.text)
		if !found {
			t.Errorf("%s: Check(%q) = false, want true", tc.name, tc.text)
			continue
		}
		if label != "credentials embedded in URL" {
			t.Errorf("%s: label = %q, want %q", tc.name, label, "credentials embedded in URL")
		}
	}

	allowed := []struct {
		name string
		text string
	}{
		{"uppercase no creds", "HTTPS://example.com/path"},
		{"uppercase placeholder angle", "HTTPS://user:<password>@example.com/path"},
		{"uppercase placeholder env", "POSTGRES://admin:$DB_PASS@db.example.com:5432/app"},
		{"uppercase placeholder redacted", "POSTGRES://admin:redacted@db.example.com/app"},
	}
	for _, tc := range allowed {
		if label, found := Check(tc.text); found {
			t.Errorf("%s: Check(%q) = (%q, true), want false", tc.name, tc.text, label)
		}
	}
}
