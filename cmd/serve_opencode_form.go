package cmd

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/opencode"
	"github.com/ppf/dev/internal/serve"
)

// readOpenCodeForm is the form r's OpenCode worker waits on, the questions of its question tool, as its server has it
// now; ok=false for none. Read-only: it is answered in the worker's terminal. Its nonce is the form's own ID, its key
// names all the server said of it.
func (d *dialogs) readOpenCodeForm(r dialogPane, capture string) (v dialogView, ok bool, err error) {
	session, id, ok := strings.Cut(r.Form, " ")
	if !ok || r.OpenCode == "" {
		return v, false, nil
	}
	api := opencode.New(r.OpenCode)
	api.HTTP.Timeout = openCodePageWait
	f, ok, err := api.PendingForm(session, id)
	if err != nil {
		return v, false, fmt.Errorf("the worker's OpenCode server: %w", err)
	}
	if !ok || len(f.Fields) == 0 {
		return v, false, nil
	}
	keySum := sha256.Sum256(append([]byte(session+"\n"+id+"\n"), f.Raw...))
	v = dialogView{pane: r, capture: capture, shown: true, dlg: serve.LiveDialog{
		Session:  r.Session,
		Project:  r.Project,
		Agent:    "OpenCode",
		Tool:     agent.OpenCodeAsk,
		Nonce:    id,
		Key:      hex.EncodeToString(keySum[:8]),
		Cut:      len(f.Raw) > maxOpenCodeBody,
		ReadOnly: true,
		GotoCmd:  "dev goto " + r.Session,
	}}
	mark := func(s string) string {
		s, cut := clip(s, maxOpenCodeNote)
		s, found := herd.MarkUnseen(s)
		v.dlg.Cut, v.dlg.Unseen = v.dlg.Cut || cut, v.dlg.Unseen || found
		return s
	}
	for _, field := range f.Fields {
		q := serve.LiveQuestion{Question: mark(field.Description), Header: mark(field.Title), Multi: field.Type == "multiselect"}
		for _, o := range field.Options {
			q.Options = append(q.Options, serve.LiveQuestionOption{Label: mark(o.Label), Desc: mark(o.Description)})
		}
		v.dlg.Questions = append(v.dlg.Questions, q)
	}
	v.dlg.Title = v.dlg.Questions[0].Question
	if more := len(v.dlg.Questions) - 1; more > 0 {
		v.dlg.Title += fmt.Sprintf(" +%d", more)
	}
	return v, true, nil
}
