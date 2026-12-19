package cmd

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/ppf/dev/internal/control"
	"github.com/ppf/dev/internal/herd"
	"github.com/ppf/dev/internal/opencode"
	"github.com/ppf/dev/internal/serve"
)

// maxOpenCodeBody is the most of an OpenCode prompt a card takes, in bytes: a longer one is cut and answered in the
// terminal. maxOpenCodeNote is the most of the tool call a folder is asked for, which the answer doesn't allow.
const (
	maxOpenCodeBody = 200_000
	maxOpenCodeNote = 2_000
)

// openCodePageWait bounds each call to a worker's server for the page: a hung one mustn't hold up the other cards.
const openCodePageWait = 5 * time.Second

// openCodeAsk is the permission request an OpenCode worker's pane waits on, on its server.
type openCodeAsk struct {
	api     *opencode.Client
	session string
	id      string
}

// readOpenCode is the permission request r's OpenCode worker waits on, as its server has it now, not as the screen or
// the pane's cut question say; ok=false for none. Its nonce is the request's own ID, which the answer names too.
func (d *dialogs) readOpenCode(r dialogPane, capture string) (v dialogView, ok bool, err error) {
	session, id, ok := strings.Cut(r.Ask, " ")
	if !ok || r.OpenCode == "" {
		return v, false, nil
	}
	api := opencode.New(r.OpenCode)
	api.HTTP.Timeout = openCodePageWait
	p, ok, err := api.PendingRequest(session, id)
	if err != nil {
		return v, false, fmt.Errorf("the worker's OpenCode server: %w", err)
	}
	if !ok {
		return v, false, nil
	}
	card, err := openCodePrompt(api, p)
	if err != nil { // a command then has no buttons, a folder no note
		log.Printf("dev serve: %s: the tool call of its permission request: %v", r.Session, err)
	}
	shown, err := json.Marshal([]any{session, id, p.Action, p.Resources, card.title, card.head, card.body, card.note})
	if err != nil {
		return v, false, err
	}
	keySum := sha256.Sum256(shown)
	bodySum := sha256.Sum256([]byte(card.body))
	answered := r.Answered == id
	v = dialogView{pane: r, capture: capture, shown: true, ask: &openCodeAsk{api: api, session: session, id: id}, dlg: serve.LiveDialog{
		Session:       r.Session,
		Project:       r.Project,
		Agent:         "OpenCode",
		Tool:          p.Action,
		Nonce:         id,
		Key:           hex.EncodeToString(keySum[:8]),
		Title:         card.title,
		Head:          card.head,
		Body:          card.body,
		Note:          card.note,
		CommandSHA256: hex.EncodeToString(bodySum[:]),
		Cut:           !card.whole,
		Answered:      answered,
		ReadOnly:      answered || !card.whole,
		Unseen:        card.unseen,
		GotoCmd:       "dev goto " + r.Session,
	}}
	for i, label := range control.OpenCodeOptions {
		v.dlg.Options = append(v.dlg.Options, serve.LiveDialogOption{Num: i + 1, Label: label})
	}
	return v, true, nil
}

// openCodePrompt is the card of request p as the page shows it: with the tool call asking, read from api, cut to the
// card's size, characters a reader can't see written out. With a tool call that can't be read a command's card isn't whole, and
// another's lacks only what it says of the call.
func openCodePrompt(api *opencode.Client, p opencode.Permission) (openCodeText, error) {
	call, found, err := api.Asking(p)
	c := openCodeCard(p, call, found && err == nil)
	body, cut := clip(c.body, maxOpenCodeBody)
	c.whole = c.whole && !cut
	rawTitle, rawHead, rawBody, rawNote := c.title, c.head, body, c.note
	if p.Action == "shell" { // an edit's patch has a blank at the end of each empty line
		body, c.head = markCommand(body), markCommand(c.head)
	}
	c.title, c.head, c.body, c.note = markUnseen(c.title), markUnseen(c.head), markUnseen(body), markUnseen(c.note)
	c.unseen = c.title != rawTitle || c.head != rawHead || c.body != rawBody || c.note != rawNote
	return c, err
}

// markUnseen is s with what a reader can't see written out (herd.MarkUnseen), a no-break space too: in a command or
// path it isn't the space it looks like.
func markUnseen(s string) string {
	s, _ = herd.MarkUnseen(s)
	return strings.ReplaceAll(s, "\u00a0", "[U+00A0]")
}

var lineEndBlanks = regexp.MustCompile(`(?m)[ \t]+$`)

// markCommand is markUnseen for a command, or the folder it runs in, with the spaces and tabs at a line's end written
// out too: after a backslash one keeps the next line from going on with it.
func markCommand(s string) string {
	return lineEndBlanks.ReplaceAllStringFunc(markUnseen(s), func(blanks string) string {
		return strings.NewReplacer(" ", "[U+0020]", "\t", "[U+0009]").Replace(blanks)
	})
}

// clip is s cut to its first limit bytes, less a character split there, with "…" after; cut reports that it was longer.
func clip(s string, limit int) (clipped string, cut bool) {
	if len(s) <= limit {
		return s, false
	}
	return strings.ToValidUTF8(s[:limit], "") + "…", true
}

// openCodeText is what a card says of an OpenCode request; whole is false when dev doesn't have all the user would
// allow.
type openCodeText struct {
	title, head, body, note string
	whole                   bool
	unseen                  bool
}

// openCodeCard is the card of request p, asked by tool call (found: the server named it). A shell request shows the
// call's whole command, as p's resources are only its parts; an edit its change.
func openCodeCard(p opencode.Permission, call opencode.ToolCall, found bool) openCodeText {
	resources := strings.Join(p.Resources, "\n")
	c := openCodeText{title: "Allow " + p.Action + "?", body: resources, whole: resources != ""}
	switch p.Action {
	case "shell":
		c.title = "Run this command?"
		c.whole = found && call.Input.Command != ""
		if c.whole {
			c.body = call.Input.Command
		}
		if found && call.Input.Workdir != "" {
			c.head = "In " + call.Input.Workdir
		}
	case "edit":
		c.title, c.head = "Make this edit?", strings.Join(p.Resources, ", ")
		var patches, files []string
		c.whole = len(p.Metadata.Files) > 0
		for _, f := range p.Metadata.Files {
			patches, files = append(patches, strings.TrimRight(f.Patch, "\n")), append(files, f.File)
			c.whole = c.whole && f.Patch != ""
		}
		c.body = strings.Join(patches, "\n")
		// Every file asked for has its change
		c.whole = c.whole && !slices.ContainsFunc(p.Resources, func(r string) bool { return !slices.Contains(files, r) })
	case "external_directory":
		c.title = "Allow this folder outside the project?"
		if found {
			what, _ := clip(cmp.Or(call.Input.Command, call.Input.Path), maxOpenCodeNote)
			c.note = "Asked for " + strings.TrimSpace(call.Name+" "+what)
		}
	}
	return c
}

// answerOpenCode sends req's option to v's request through its worker's server, by the request's ID: allow once or
// reject, never OpenCode's "always". The pane is marked first, so no second answer goes out.
func (d *dialogs) answerOpenCode(v dialogView, req serve.DialogReply) (res serve.DialogReplyResult, err error) {
	pane := v.pane.Pane
	if _, err := d.c.Run("set-option", "-p", "-t", pane, optAnswered, v.dlg.Nonce); err != nil {
		return res, nothingSent("can't mark the prompt answered", err)
	}
	if err := v.ask.api.Reply(v.ask.session, v.ask.id, control.OpenCodeReplies[req.Option-1]); err != nil {
		if !opencode.Unsent(err) || opencode.Status(err) >= http.StatusInternalServerError {
			// It may have reached the server: the mark stays, and the log says sent
			res.Result = serve.ReplySent
			return res, err
		}
		if _, uerr := d.c.Run("set-option", "-pu", "-t", pane, optAnswered); uerr != nil {
			err = errors.Join(err, uerr)
		}
		return res, nothingSent("the worker's OpenCode server didn't take the answer", err)
	}
	res.Result = serve.ReplySent
	return res, nil
}
