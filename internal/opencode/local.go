package opencode

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/ppf/dev/internal/config"
)

type Local struct {
	BaseURL string `toml:"base_url"`
	Model   string
	Context int
	Output  int
}

func LoadLocal(model string) (*Local, error) {
	id, local := strings.CutPrefix(model, "local/")
	if !local {
		return nil, nil
	}
	path, err := config.DefaultPath()
	if err != nil {
		return nil, err
	}
	var f struct {
		Local Local `toml:"opencode_local"`
	}
	if _, err := toml.DecodeFile(path, &f); err != nil {
		return nil, err
	}
	l := f.Local
	if id == "" || id != l.Model || l.Context <= 0 || l.Output <= 0 || l.Output > l.Context {
		return nil, fmt.Errorf("opencode: check [opencode_local] model, context and output for %q", model)
	}
	l.BaseURL = strings.TrimRight(l.BaseURL, "/")
	u, err := url.Parse(l.BaseURL)
	if err != nil || u.Scheme != "http" || !net.ParseIP(u.Hostname()).IsLoopback() || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("opencode: [opencode_local] base_url must be an HTTP loopback IP URL including /v1")
	}
	return &l, nil
}

func CheckLocal(ctx context.Context, model string) error {
	l, err := LoadLocal(model)
	if err != nil || l == nil {
		return err
	}
	return l.Probe(ctx)
}

func (l *Local) Probe(ctx context.Context) error {
	client := http.Client{Timeout: 3 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, l.BaseURL+"/models", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("opencode: local model server unavailable: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("opencode: local models endpoint returned %s", resp.Status)
	}
	var list struct{ Data []struct{ ID string } }
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		return fmt.Errorf("opencode: invalid local model list: %w", err)
	}
	for _, m := range list.Data {
		if m.ID == l.Model {
			return nil
		}
	}
	return fmt.Errorf("opencode: local server does not list model %q", l.Model)
}

func (l *Local) environment() ([]string, error) {
	type object = map[string]any
	model := "local/" + l.Model
	content, err := json.Marshal(object{
		"instructions": []string{"CLAUDE.md"}, "autoupdate": false, "share": "disabled",
		"model": model, "small_model": model, "agent": object{"title": object{"model": model}},
		"providers": object{"local": object{
			"name": "Local", "package": "@opencode/ai/providers/openai-compatible",
			"settings": object{"baseURL": l.BaseURL, "apiKey": "unused", "timeout": false, "headerTimeout": false, "chunkTimeout": false},
			"models": object{l.Model: object{
				"name": l.Model, "capabilities": object{"tools": true, "input": []string{"text", "image"}, "output": []string{"text"}, "temperature": true, "reasoning": object{"supported": true}},
				"compatibility": object{"reasoningField": "reasoning_content", "maxTokensField": "max_tokens"},
				"limit":         object{"context": l.Context, "output": l.Output},
			}},
		}},
	})
	if err != nil {
		return nil, err
	}
	return []string{"OPENCODE_DISABLE_MODELS_FETCH=1", "OPENCODE_DISABLE_AUTOUPDATE=1", "OPENCODE_CONFIG_CONTENT=" + string(content)}, nil
}
