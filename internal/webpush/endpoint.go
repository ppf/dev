package webpush

import (
	"errors"
	"net/url"
	"strings"
)

// pushHosts ends the host of every address dev may send a message to.
const pushHosts = ".push.apple.com"

// Audience checks that endpoint is an address of Apple's push service, and gives its scheme and host, which VAPID signs.
// The address comes from a browser: without the check a paired page could make the Mac call any host.
func Audience(endpoint string) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", errors.New("webpush: the push address doesn't parse")
	}
	host := strings.ToLower(u.Hostname())
	if u.Scheme != "https" || u.User != nil || u.Port() != "" || !strings.HasSuffix(host, pushHosts) || len(u.Path) <= 1 || u.Fragment != "" {
		return "", errors.New("webpush: not an address of Apple's push service")
	}
	return "https://" + host, nil
}
