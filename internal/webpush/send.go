package webpush

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
)

// Send posts an encrypted body to endpoint and gives the push service's status. The caller checks endpoint first (Audience).
// The address is the device's secret, so no error quotes it.
func Send(ctx context.Context, client *http.Client, endpoint string, body []byte, authorization, topic string, ttl int) (int, error) {
	if ttl < 1 {
		return 0, errors.New("push: a TTL of a second at least")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, withoutURL(err)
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
		return 0, withoutURL(err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
	_ = res.Body.Close()
	return res.StatusCode, nil
}

// withoutURL drops the address net/http puts in front of its errors.
func withoutURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return fmt.Errorf("push: %w", err)
}
