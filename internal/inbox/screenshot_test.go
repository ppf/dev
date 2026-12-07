package inbox

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLatestScreenshot(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	const socket, session = "/tmp/dev-test/screenshot", "manager-chat"
	data, err := os.ReadFile("testdata/picture-only.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "invented chat.png")
	if err := os.WriteFile(path, []byte("readable fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	picture := strings.TrimSpace(strings.ReplaceAll(string(data), "PICTURE_PATH", path))
	row, companion, _ := strings.Cut(picture, "\n")
	const imageStart = `,{"type":"image"`
	textBlock, rest, ok := strings.Cut(row, imageStart)
	if !ok {
		t.Fatal("fixture is missing its image block")
	}
	imageBlock := imageStart + strings.TrimSuffix(rest, "]}}")
	multi := strings.Replace(textBlock, "[Image #1]", "[Image #1] [Image #2]", 1) + imageBlock + imageBlock + "]}}" +
		"\n" + companion + "\n" + strings.Replace(companion, `"picture-path"`, `"other-picture-path"`, 1)
	if _, paths, err := LatestScreenshot(transcript(t, multi), socket, session); err != nil || len(paths) != 2 || paths[0] != path || paths[1] != path {
		t.Fatalf("multiple pictures: paths = %v, err = %v", paths, err)
	}
	_, content, _ := strings.Cut(row, `"content":`)
	queued := `{"type":"attachment","sessionId":"manager-chat","uuid":"queue-row","attachment":{"type":"queued_command","commandMode":"prompt","source_uuid":"picture-prompt","origin":{"kind":"human"},"prompt":` + strings.TrimSuffix(content, "}") + "}"
	for _, tt := range []struct {
		name, input, want string
	}{
		{"picture-only", picture, ""},
		{"resized picture", strings.Replace(picture, path+"]", path+", original 1800x1200, displayed at 900x600. Multiply coordinates by 2.00 to map to original image.]", 1), ""},
		{"queued user row", strings.Replace(picture, `"typed"`, `"queued"`, 1), ""},
		{"queued attachment", queued + "\n" + companion, ""},
		{"words beside picture", strings.Replace(picture, "[Image #1]", "[Image #1] Please reply", 1), "contains text"},
		{"dev typed beside picture", strings.Replace(picture, "[Image #1]", "[dev boss inbox] [Image #1]", 1), "one dev typed"},
		{"peer", strings.Replace(picture, `"human"`, `"peer"`, 1), "another session's"},
		{"queued peer", picture + "\n" + strings.Replace(queued, `"human"`, `"peer"`, 1), "another session's"},
		{"plugin", strings.Replace(picture, `"human"`, `"plugin"`, 1), "plugin's prompt"},
		{"hook", strings.Replace(picture, `"promptSource":`, `"hookText":true,"promptSource":`, 1), "hook's text"},
		{"foreign transcript", strings.ReplaceAll(picture, "manager-chat", "different-chat"), "outside the manager's current conversation"},
		{"older picture", picture + "\n" + strings.Replace(lineTyped, `"uuid":`, `"sessionId":"manager-chat","uuid":`, 1), "contains text"},
		{"older picture within the same turn", picture + "\n" + strings.Replace(lineMidTurn, `"uuid":"m1"`, `"uuid":"m1","sessionId":"manager-chat"`, 1), "contains text"},
		{"question after picture", picture + "\n" + lineAsk, "question was asked"},
		{"marker without real image", strings.Replace(picture, `"type":"image"`, `"type":"text"`, 1), "real image blocks"},
		{"unlinked companion", row + "\n" + strings.Replace(companion, "picture-prompt", "older-prompt", 1), "source path for every picture"},
		{"missing path", strings.Replace(picture, path, filepath.Join(dir, "gone.png"), 1), "no such file"},
		{"directory as path", strings.Replace(picture, path, dir, 1), "not a regular file"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			shot, paths, err := LatestScreenshot(transcript(t, tt.input), socket, session)
			if tt.want != "" {
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Fatalf("LatestScreenshot = %+v, %v, %v, want %q", shot, paths, err, tt.want)
				}
			} else if err != nil || shot.UUID == "" || len(paths) != 1 || paths[0] != path {
				t.Fatalf("LatestScreenshot = %+v, %v, %v, want %q", shot, paths, err, path)
			}
		})
	}
	for _, tt := range []struct{ id, input string }{
		{"web-path", "'" + strings.ReplaceAll(path, " ", "\\ ") + "'"},
		{"web-marker", "[Image #1]"},
	} {
		t.Run(tt.id, func(t *testing.T) {
			// A separate conversation keeps the two provenance checks independent.
			webPicture := strings.ReplaceAll(picture, session, tt.id)
			if _, _, err := BeginUserSend(socket, tt.id, tt.id, tt.input, "page", time.Now()); err != nil {
				t.Fatal(err)
			}
			if _, _, err := LatestScreenshot(transcript(t, webPicture), socket, tt.id); err == nil || !strings.Contains(err.Error(), "/manager web composer") {
				t.Fatalf("LatestScreenshot = %v, want web composer refusal", err)
			}
		})
	}
}

func TestClaimScreenshot(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	shot := Go{UUID: "picture"}
	errs := make(chan error, 2)
	var ready sync.WaitGroup
	ready.Add(2)
	for range 2 {
		go func() {
			box, err := OpenScreenshotClaims()
			ready.Done()
			ready.Wait()
			if err == nil {
				err = box.ClaimScreenshot(shot)
			}
			errs <- err
		}()
	}
	a, b := <-errs, <-errs
	if (a == nil) == (b == nil) {
		t.Fatalf("concurrent claims = %v, %v, want one success", a, b)
	}
	for _, err := range []error{a, b} {
		if err != nil && !strings.Contains(err.Error(), "used for a send already") {
			t.Fatalf("concurrent claim refused with %v", err)
		}
	}
	box, err := OpenScreenshotClaims()
	if err != nil {
		t.Fatal(err)
	}
	if err := box.ClaimScreenshot(shot); err == nil || !strings.Contains(err.Error(), "used for a send already") {
		t.Fatalf("reopened store claim = %v, want replay refusal", err)
	}
	if err := box.UnclaimGo(shot); err != nil {
		t.Fatal(err)
	}
	if err := box.ClaimScreenshot(shot); err != nil {
		t.Fatalf("claim after failed delivery = %v", err)
	}
}
