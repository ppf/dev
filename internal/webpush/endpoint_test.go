package webpush

import "testing"

func TestAudience(t *testing.T) {
	for endpoint, want := range map[string]string{
		"https://web.push.apple.com/QaBc-1_x": "https://web.push.apple.com",
		"https://WEB.push.apple.com/a":        "https://web.push.apple.com",
	} {
		if got, err := Audience(endpoint); err != nil || got != want {
			t.Errorf("%s: %q, %v, want %q", endpoint, got, err, want)
		}
	}
	for _, endpoint := range []string{
		"", "http://web.push.apple.com/a", "https://web.push.apple.com", "https://web.push.apple.com/",
		"https://push.apple.com/a", "https://evilpush.apple.com/a", "https://web.push.apple.com.evil.example/a",
		"https://web.push.apple.com:8443/a", "https://user@web.push.apple.com/a", "https://127.0.0.1/a",
		"https://web.push.apple.com/a#b", "://bad",
	} {
		if got, err := Audience(endpoint); err == nil {
			t.Errorf("%q: %q and no error", endpoint, got)
		}
	}
}
