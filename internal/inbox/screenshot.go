package inbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
)

var resizedImage = regexp.MustCompile(`, original \d+x\d+, displayed at \d+x\d+\. Multiply coordinates by \d+\.\d+ to map to original image\.$`)

func (e *entry) addImagePaths(companion entry) {
	if companion.Type != "user" || !companion.TurnCompanion || !companion.IsMeta || companion.IsSidechain ||
		e.PromptID == "" || companion.PromptID != e.PromptID || companion.SessionID != e.SessionID {
		return
	}
	for line := range strings.SplitSeq(companion.text(), "\n") {
		if path, ok := strings.CutPrefix(line, "[Image: source: "); ok && strings.HasSuffix(path, "]") {
			e.imagePaths = append(e.imagePaths, resizedImage.ReplaceAllString(strings.TrimSuffix(path, "]"), ""))
		}
	}
}

// LatestScreenshot checks only the newest manager message and returns the paths Claude attached to it.
func LatestScreenshot(path, socket, conversation string) (Go, []string, error) {
	turn, _, err := readTurn(path, "--screenshot")
	if err != nil {
		return Go{}, nil, err
	}
	last := turn[len(turn)-1]
	text := last.text()
	refuse := func(reason string) (Go, []string, error) {
		return Go{}, nil, errors.New("--screenshot: " + reason + askAgain)
	}
	if why := typedRefusal(last, text); why != "" {
		return refuse(why)
	}
	if conversation == "" || last.SessionID != conversation {
		return refuse("the latest message is outside the manager's current conversation")
	}
	// A web text paste of a local image path becomes a picture block in Claude.
	if web, err := isAppUserSend(socket, conversation, text, last.imagePaths, false); err != nil {
		return Go{}, nil, err
	} else if web {
		return Go{}, nil, errors.New("--screenshot: this message came from the /manager web composer: ask with a --hand-on approval card and use --approval <id>")
	}
	if strings.TrimSpace(imageMarker.ReplaceAllString(text, "")) != "" {
		return refuse("the latest message contains text beside or instead of pictures")
	}
	markers := imageMarker.FindAllString(text, -1)
	if len(markers) == 0 || !imageBlocks(last.Message.Content, len(markers)) {
		return refuse("the latest message must contain real image blocks matching its image markers")
	}
	if len(last.imagePaths) != len(markers) {
		return refuse("the latest message does not have a source path for every picture")
	}
	for _, path := range last.imagePaths {
		if !filepath.IsAbs(path) || strings.ContainsFunc(path, unicode.IsControl) {
			return refuse("a picture source path is invalid")
		}
		if err := readablePicture(path); err != nil {
			return Go{}, nil, fmt.Errorf("--screenshot: opening picture %q: %w%s", path, err, askAgain)
		}
	}
	return Go{UUID: last.UUID, Text: text}, last.imagePaths, nil
}

func imageBlocks(content json.RawMessage, want int) bool {
	var blocks []struct {
		Type   string `json:"type"`
		Source struct {
			Type  string `json:"type"`
			Media string `json:"media_type"`
			Data  string `json:"data"`
		} `json:"source"`
	}
	if json.Unmarshal(content, &blocks) != nil {
		return false
	}
	count := 0
	for _, block := range blocks {
		switch {
		case block.Type == "text":
		case block.Type == "image" && block.Source.Type == "base64" &&
			strings.HasPrefix(block.Source.Media, "image/") && block.Source.Data != "":
			count++
		default:
			return false
		}
	}
	return count == want
}

func readablePicture(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("source is not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return f.Close()
}
