package webpush

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Send posts an encrypted body to endpoint and gives the push service's status, and the reason it names for a refusal ("" if
// none). The caller checks endpoint first (Audience). The address is the device's secret, so no error quotes it.
func Send(ctx context.Context, client *http.Client, endpoint string, body []byte, authorization, topic string, ttl int) (int, string, error) {
	if ttl < 1 {
		return 0, "", errors.New("push: a TTL of a second at least")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, "", withoutURL(err)
	}
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("TTL", strconv.Itoa(ttl))
	req.Header.Set("Urgency", "high")
	req.Header.Set("Authorization", authorization)
	if topic != "" {
		req.Header.Set("Topic", topic)
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, "", withoutURL(err)
	}
	var refusal struct {
		Reason string `json:"reason"`
	}
	// Not JSON: no reason
	_ = json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&refusal)
	_ = res.Body.Close()
	return res.StatusCode, reason(refusal.Reason), nil
}

// reason keeps a word like BadJwtToken and drops any other text: it comes from another host and goes to a terminal.
func reason(s string) string {
	if len(s) > 64 || strings.ContainsFunc(s, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9')
	}) {
		return ""
	}
	return s
}

// withoutURL drops the address net/http puts in front of its errors.
func withoutURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return fmt.Errorf("push: %w", err)
}
