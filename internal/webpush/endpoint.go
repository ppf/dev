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
	u, err := parse(endpoint)
	if err != nil {
		return "", err
	}
	return "https://" + u.Host, nil
}

// Endpoint checks endpoint as Audience does and gives it with its host in lower case and no empty port: one address has one spelling, so
// two devices can't hold it. The path and query stay as they came.
func Endpoint(endpoint string) (string, error) {
	u, err := parse(endpoint)
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

func parse(endpoint string) (*url.URL, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, errors.New("webpush: the push address doesn't parse")
	}
	host := strings.ToLower(u.Hostname())
	if u.Scheme != "https" || u.User != nil || u.Port() != "" || !strings.HasSuffix(host, pushHosts) || len(u.Path) <= 1 || u.Fragment != "" {
		return nil, errors.New("webpush: not an address of Apple's push service")
	}
	u.Host = host
	return u, nil
}
