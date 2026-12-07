package inbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ppf/dev/internal/config"
)

// Picture is one picture of a message, as the transcript holds it.
type Picture struct {
	ext  string
	data []byte
}

// pictureExts are the media types Claude Code attaches.
var pictureExts = map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif", "image/webp": ".webp"}

// LatestScreenshot is the user's latest message in the transcript at path when it holds only pictures, under LatestGo's
// checks of who sent it; unlike a go, never an earlier one of the turn.
func LatestScreenshot(path, socket, conversation string) (Go, []Picture, error) {
	turn, _, err := readTurn(path, "--screenshot")
	if err != nil {
		return Go{}, nil, err
	}
	last := turn[len(turn)-1]
	text := last.text()
	refuse := func(reason string) (Go, []Picture, error) {
		return Go{}, nil, errors.New("--screenshot: " + reason + askAgain)
	}
	if why := typedRefusal(last, text); why != "" {
		return refuse(why)
	}
	if conversation == "" || last.SessionID != conversation {
		return refuse("the latest message is outside the manager's current conversation")
	}
	if strings.TrimSpace(imageMarker.ReplaceAllString(text, "")) != "" {
		return refuse("the latest message contains text beside or instead of pictures")
	}
	pics, err := pictures(last.Message.Content)
	if err != nil {
		return refuse(err.Error())
	}
	// One sent from the Claude app holds only its pictures, no markers
	markers := len(imageMarker.FindAllString(text, -1))
	if len(pics) == 0 || markers != 0 && markers != len(pics) {
		return refuse("the latest message must contain real image blocks matching its image markers")
	}
	// The web composer's text goes through the terminal's input box, which writes markers
	if markers != 0 {
		web, err := sentPicture(socket, conversation)
		if err != nil {
			return Go{}, nil, err
		}
		if web {
			return Go{}, nil, errors.New("--screenshot: a picture came from the /manager web composer in this conversation, and dev can't tell this one from it: ask with a --hand-on approval card and use --approval <id>")
		}
	}
	return Go{UUID: last.UUID, Text: text}, pics, nil
}

func pictures(content json.RawMessage) ([]Picture, error) {
	// A plain string holds no picture
	if len(content) > 0 && content[0] == '"' {
		return nil, nil
	}
	var blocks []struct {
		Type   string `json:"type"`
		Source struct {
			Media string `json:"media_type"`
			Data  []byte `json:"data"`
		} `json:"source"`
	}
	if err := json.Unmarshal(content, &blocks); err != nil {
		return nil, fmt.Errorf("a picture of the latest message can't be read: %w", err)
	}
	var pics []Picture
	for _, b := range blocks {
		if b.Type == "text" {
			continue
		}
		ext := pictureExts[b.Source.Media]
		if b.Type != "image" || ext == "" || len(b.Source.Data) == 0 {
			return nil, fmt.Errorf("the latest message holds something dev can't hand on as a picture (%q, %q)", b.Type, b.Source.Media)
		}
		pics = append(pics, Picture{ext: ext, data: b.Source.Data})
	}
	return pics, nil
}

// SavePictures writes g's pictures to files the boss can open and returns their paths: a pasted picture has no file of
// its own, and macOS deletes a dragged screenshot's. Files older than keepThreads go.
func SavePictures(g Go, pics []Picture, now time.Time) ([]string, error) {
	state, err := config.StateDir()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(state, "screenshots")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	old, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, f := range old {
		if info, err := f.Info(); err == nil && now.Sub(info.ModTime()) > keepThreads {
			_ = os.Remove(filepath.Join(dir, f.Name()))
		}
	}
	var paths []string
	for i, p := range pics {
		path := filepath.Join(dir, fmt.Sprintf("%s-%d%s", TextSum(g.UUID), i+1, p.ext))
		if err := os.WriteFile(path, p.data, 0o600); err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	return paths, nil
}
