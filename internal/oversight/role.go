package oversight

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
)

//go:embed prompts/*.md
var prompts embed.FS

// The roles of a round.
const (
	Auditor = "auditor"
	Rules   = "rules"
	Cleaner = "cleaner"
)

// Roles are all roles, in the report's order.
var Roles = []string{Auditor, Rules, Cleaner}

const schema = `{"type":"object","additionalProperties":false,"required":["covered","count","findings"],"properties":{` +
	`"covered":{"type":"string"},"count":{"type":"integer"},"findings":{"type":"array","items":{"type":"object","additionalProperties":false,` +
	`"required":["title","title_en","problem","proposal","kind","evidence","items","open_item","needs_user"],"properties":{` +
	`"title":{"type":"string"},"title_en":{"type":"string"},"problem":{"type":"string"},"proposal":{"type":"string"},` +
	`"kind":{"type":"string","enum":["card","choice","item"]},` +
	`"evidence":{"type":"array","items":{"type":"object","additionalProperties":false,"required":["source","quote"],"properties":{"source":{"type":"string"},"quote":{"type":"string"}}}},` +
	`"items":{"type":"array","items":{"type":"integer"}},"open_item":{"type":"integer"},"needs_user":{"type":"boolean"}}}}}}`

// keptEnv is all a role's process gets: no dev, tmux or Claude session marker, and no API key.
var keptEnv = []string{"HOME", "USER", "LOGNAME", "PATH", "TMPDIR", "LANG", "LC_ALL", "SHELL", "CLAUDE_CONFIG_DIR"}

// RoleArgs are claude's arguments for a role: no tools, settings, hooks, MCP servers, skills or saved session.
func RoleArgs(model, effort, system string) []string {
	args := []string{"-p", "--tools", "", "--restricted", "--safe-mode", "--strict-mcp-config", "--disable-slash-commands",
		"--no-chrome", "--no-session-persistence", "--permission-mode", "dontAsk", "--output-format", "json",
		"--model", model, "--json-schema", schema, "--system-prompt", system}
	if effort != "" {
		args = append(args, "--effort", effort)
	}
	return args
}

// Use is what one role's run took.
type Use struct {
	InputTokens, OutputTokens int
	CostUSD                   float64
}

// Task is a role with its sources.
type Task struct {
	Role    string
	Sources []Source
}

// Prompts are the task's system prompt and its input.
func (t Task) Prompts(project string) (system, input string, err error) {
	common, err := prompts.ReadFile("prompts/common.md")
	if err != nil {
		return "", "", err
	}
	role, err := prompts.ReadFile("prompts/" + t.Role + ".md")
	if err != nil {
		return "", "", err
	}
	var b strings.Builder
	for _, s := range t.Sources {
		fmt.Fprintf(&b, "=== SOURCE %s\n%s\n=== END\n\n", s.Label, s.Text)
	}
	return string(common) + "\nProject: " + project + "\n\n" + string(role), b.String(), nil
}

// Run asks the role's model once.
func (t Task) Run(ctx context.Context, claude, project, model, effort string) (_ Answer, _ Use, err error) {
	system, input, err := t.Prompts(project)
	if err != nil {
		return Answer{}, Use{}, err
	}
	dir, err := os.MkdirTemp("", "dev-oversight-")
	if err != nil {
		return Answer{}, Use{}, err
	}
	// Remove first: a role that left a file there is an error, and the file goes all the same
	defer func() {
		if rerr := os.Remove(dir); rerr != nil {
			err = errors.Join(err, fmt.Errorf("remove the role's folder: %w", rerr), os.RemoveAll(dir))
		}
	}()
	cmd := exec.CommandContext(ctx, claude, RoleArgs(model, effort, system)...)
	cmd.Dir, cmd.Stdin = dir, strings.NewReader(input)
	cmd.Env = roleEnv(os.LookupEnv)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, runErr := cmd.Output()
	a, use, err := parseAnswer(out)
	if runErr != nil {
		return Answer{}, use, fmt.Errorf("%w: %s", runErr, Cut(strings.TrimSpace(stderr.String()+" "+errText(err)), 300))
	}
	if err != nil {
		return Answer{}, use, err
	}
	return a, use, a.Check()
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func roleEnv(lookup func(string) (string, bool)) []string {
	var env []string
	for _, k := range keptEnv {
		if v, ok := lookup(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}

func parseAnswer(out []byte) (Answer, Use, error) {
	var r struct {
		IsError bool    `json:"is_error"`
		Subtype string  `json:"subtype"`
		Result  string  `json:"result"`
		Cost    float64 `json:"total_cost_usd"`
		Usage   struct {
			Input  int `json:"input_tokens"`
			Create int `json:"cache_creation_input_tokens"`
			Read   int `json:"cache_read_input_tokens"`
			Output int `json:"output_tokens"`
		} `json:"usage"`
		Structured *struct {
			Covered  string     `json:"covered"`
			Count    *int       `json:"count"`
			Findings *[]Finding `json:"findings"`
		} `json:"structured_output"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return Answer{}, Use{}, fmt.Errorf("no JSON answer: %w", err)
	}
	use := Use{r.Usage.Input + r.Usage.Create + r.Usage.Read, r.Usage.Output, r.Cost}
	switch {
	case r.IsError:
		return Answer{}, use, fmt.Errorf("claude: %s: %s", r.Subtype, Cut(r.Result, 200))
	case r.Structured == nil:
		return Answer{}, use, errors.New("no structured answer")
	case r.Structured.Count == nil || r.Structured.Findings == nil:
		return Answer{}, use, errors.New("the answer misses its count or findings")
	}
	return Answer{r.Structured.Covered, *r.Structured.Count, *r.Structured.Findings}, use, nil
}

// Round runs the tasks at once and returns the answers in their order with what they took, also when some failed: the
// error then names each failed role, as a round with a role missing has no result.
func Round(tasks []Task, run func(Task) (Answer, Use, error)) ([]RoleAnswer, []Use, error) {
	answers, uses, errs := make([]RoleAnswer, len(tasks)), make([]Use, len(tasks)), make([]error, len(tasks))
	var wg sync.WaitGroup
	for i, t := range tasks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			a, use, err := run(t)
			answers[i], uses[i] = RoleAnswer{t.Role, t.Sources, a}, use
			if err != nil {
				errs[i] = fmt.Errorf("%s: %w", t.Role, err)
			}
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, uses, err
	}
	return answers, uses, nil
}
