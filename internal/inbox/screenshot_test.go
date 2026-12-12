package inbox

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	sysunix "golang.org/x/sys/unix"
)

func TestLatestScreenshot(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const socket, session = "/tmp/dev-test/screenshot", "manager-chat"
	data, err := os.ReadFile("testdata/picture-only.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	picture := strings.TrimSpace(string(data))
	row, _, _ := strings.Cut(picture, "\n")
	textBlock, rest, ok := strings.Cut(row, `,{"type":"image"`)
	if !ok {
		t.Fatal("fixture is missing its image block")
	}
	imageBlock := `,{"type":"image"` + strings.TrimSuffix(rest, "]}}")
	_, content, _ := strings.Cut(row, `"content":`)
	// Sent mid-turn: no companion row, so no source path anywhere
	queued := `{"type":"attachment","sessionId":"manager-chat","uuid":"queue-row","attachment":{"type":"queued_command","commandMode":"prompt","source_uuid":"s","origin":{"kind":"human"},"prompt":` + strings.TrimSuffix(content, "}") + "}"
	peer := strings.Replace(queued, `"human"`, `"peer"`, 1)
	inSession := func(line string) string {
		return strings.Replace(line, `"uuid":`, `"sessionId":"manager-chat","uuid":`, 1)
	}
	for _, tt := range []struct {
		name, input string
		pics        int
		want        string
	}{
		{"picture with its source path", picture, 1, ""},
		{"pasted picture without one", row, 1, ""},
		{"two pictures", strings.Replace(textBlock, "[Image #1]", "[Image #1] [Image #2]", 1) + imageBlock + imageBlock + "]}}", 2, ""},
		{"queued user row", strings.Replace(row, `"typed"`, `"queued"`, 1), 1, ""},
		{"mid-turn", inSession(lineTyped) + "\n" + queued, 1, ""},
		{"a boss's message mid-turn after it", picture + "\n" + peer, 1, ""},
		{"only its pictures, no marker", strings.Replace(row, `{"type":"text","text":"[Image #1]"},`, "", 1), 1, ""},
		{"only its pictures, mid-turn", inSession(lineTyped) + "\n" + strings.Replace(queued, `{"type":"text","text":"[Image #1]"},`, "", 1), 1, ""},
		{"more markers than pictures", strings.Replace(row, "[Image #1]", "[Image #1] [Image #2]", 1), 0, "real image blocks"},
		{"words beside picture", strings.Replace(picture, "[Image #1]", "[Image #1] Please reply", 1), 0, "contains text"},
		{"dev typed beside picture", strings.Replace(picture, "[Image #1]", "[dev boss inbox] [Image #1]", 1), 0, "one dev typed"},
		{"peer", strings.Replace(picture, `"human"`, `"peer"`, 1), 0, "another session's"},
		{"plugin", strings.Replace(picture, `"human"`, `"plugin"`, 1), 0, "plugin's prompt"},
		{"hook", strings.Replace(picture, `"origin":{"kind":"human"}`, `"hookText":true`, 1), 0, "hook's text"},
		{"sent by a program", strings.Replace(picture, `"typed"`, `"sdk"`, 1), 0, `came as "sdk"`},
		{"foreign transcript", strings.ReplaceAll(picture, "manager-chat", "different-chat"), 0, "outside the manager's current conversation"},
		{"older picture", picture + "\n" + inSession(lineTyped), 0, "contains text"},
		{"older picture within the same turn", picture + "\n" + inSession(lineMidTurn), 0, "contains text"},
		{"question after picture", picture + "\n" + lineAsk, 0, "question was asked"},
		{"marker without real image", textBlock + "]}}", 0, "real image blocks"},
		{"marker in plain text", strings.Replace(row, content, `"[Image #1]"}}`, 1), 0, "real image blocks"},
		{"another kind of file", strings.Replace(picture, "image/png", "application/pdf", 1), 0, "can't hand on as a picture"},
		{"broken picture data", strings.Replace(picture, `"data":"`, `"data":"!`, 1), 0, "can't be read"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			shot, pics, err := LatestScreenshot(transcript(t, tt.input), socket, session)
			if tt.want != "" {
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Fatalf("LatestScreenshot = %+v, %d pictures, %v, want %q", shot, len(pics), err, tt.want)
				}
			} else if err != nil || shot.UUID == "" || len(pics) != tt.pics {
				t.Fatalf("LatestScreenshot = %+v, %d pictures, %v, want %d", shot, len(pics), err, tt.pics)
			}
		})
	}
	second := strings.Replace(strings.Replace(imageBlock, "image/png", "image/jpeg", 1), `"data":"iVBO`, `"data":"/9j/`, 1)
	_, two, err := LatestScreenshot(transcript(t, strings.Replace(textBlock, "[Image #1]", "[Image #1] [Image #2]", 1)+imageBlock+second+"]}}"), socket, session)
	if err != nil || len(two) != 2 || two[0].ext != ".png" || two[1].ext != ".jpg" ||
		!strings.HasPrefix(string(two[0].data), "\x89PNG") || !strings.HasPrefix(string(two[1].data), "\xff\xd8\xff") {
		t.Fatalf("two different pictures = %v, %v, want them decoded, in order", two, err)
	}
	for id, text := range map[string]string{
		"quoted": `'/tmp/invented\ chat.png'`, "home": "~/Desktop/chat.JPG", "url": "file:///tmp/chat.jpeg", "two": "/tmp/a.webp /tmp/b.png",
	} {
		t.Run("web "+id, func(t *testing.T) {
			// However old: the message may still be the latest
			if _, _, err := BeginUserSend(socket, id, id, text, "page", time.Now().Add(-2*userSendPruneAge)); err != nil {
				t.Fatal(err)
			}
			if _, _, err := LatestScreenshot(transcript(t, strings.ReplaceAll(row, session, id)), socket, id); err == nil || !strings.Contains(err.Error(), "/manager web composer") {
				t.Fatalf("LatestScreenshot = %v, want web composer refusal", err)
			}
			// Claude Code may write one sent mid-turn without its marker
			bare := strings.Replace(strings.ReplaceAll(inSession(lineTyped)+"\n"+queued, session, id), `{"type":"text","text":"[Image #1]"},`, "", 1)
			if _, _, err := LatestScreenshot(transcript(t, bare), socket, id); err == nil || !strings.Contains(err.Error(), "/manager web composer") {
				t.Fatalf("mid-turn without a marker: %v, want web composer refusal", err)
			}
		})
	}
	if _, _, err := BeginUserSend(socket, "words", session, "status?", "page", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := BeginUserSend(socket, "prose-png", session, "Is report.png ready?", "page", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LatestScreenshot(transcript(t, row), socket, session); err != nil {
		t.Fatalf("after a web message without a picture (including prose naming report.png): %v", err)
	}

	// Finding 1 regression: 8-day-old web picture + new web send rejected for draft still refuses LatestScreenshot.
	const agedConv = "aged-web-pic-conv"
	eightDaysAgo := time.Now().Add(-8 * 24 * time.Hour)
	if _, _, err := BeginUserSend(socket, "aged-pic", agedConv, "/tmp/old-shot.png", "page", eightDaysAgo); err != nil {
		t.Fatal(err)
	}
	if _, _, err := BeginUserSend(socket, "rejected-later", agedConv, "status?", "page", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := FinishUserSend(socket, "rejected-later", "", true); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LatestScreenshot(transcript(t, strings.ReplaceAll(row, session, agedConv)), socket, agedConv); err == nil || !strings.Contains(err.Error(), "/manager web composer") {
		t.Fatalf("LatestScreenshot after 8d prune + rejected send = %v, want web composer refusal", err)
	}
}

func TestSaveWebPicturesAndPruneScreenshots(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	now := time.Now()
	pics := []Picture{NewPicture(".png", []byte("png-bytes")), NewPicture(".webp", []byte("webp-bytes"))}

	// Write a PR #409 terminal screenshot and a #651 web upload, age both past 7 days, plus one fresh web upload.
	termOld, err := SavePictures(Go{UUID: "term-old"}, pics[:1], now)
	if err != nil {
		t.Fatal(err)
	}
	webOld, err := SaveWebPictures("old-client-msg", pics, now)
	if err != nil || len(webOld.Paths) != 2 {
		t.Fatalf("SaveWebPictures = %+v, %v", webOld, err)
	}
	webOld.Keep()
	if !strings.HasPrefix(filepath.Base(webOld.Paths[0]), "web-") || !strings.HasSuffix(webOld.Paths[0], "-1.png") {
		t.Fatalf("unexpected web filename %q", webOld.Paths[0])
	}
	info, err := os.Stat(webOld.Paths[0])
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("web file mode = %v, %v; want 0600", info, err)
	}
	dirInfo, err := os.Stat(filepath.Dir(webOld.Paths[0]))
	if err != nil || dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("screenshots dir mode = %v, %v; want 0700", dirInfo, err)
	}

	// Unrelated aged file in screenshots/ must NOT be deleted by PruneScreenshots (Blocker 2).
	unrelated := filepath.Join(filepath.Dir(webOld.Paths[0]), "notes.txt")
	if err := os.WriteFile(unrelated, []byte("keep me"), 0o600); err != nil {
		t.Fatal(err)
	}

	webFresh, err := SaveWebPictures("fresh-client-msg", pics[:1], now)
	if err != nil {
		t.Fatal(err)
	}
	webFresh.Keep()
	past := now.Add(-keepThreads - time.Hour)
	for _, p := range append(append([]string{unrelated}, termOld...), webOld.Paths...) {
		if err := os.Chtimes(p, past, past); err != nil {
			t.Fatal(err)
		}
	}
	if err := PruneScreenshots(now); err != nil {
		t.Fatal(err)
	}
	for _, p := range append(termOld, webOld.Paths...) {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("expired screenshot %s still exists: %v", p, err)
		}
	}
	if _, err := os.Stat(webFresh.Paths[0]); err != nil {
		t.Errorf("fresh web screenshot removed: %v", err)
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Errorf("unrelated file in screenshots dir was removed: %v", err)
	}

	// Should-fix 1: client IDs differing only in internal whitespace must get distinct storage paths,
	// and exclusive creation refuses overwriting an existing file without deleting it.
	pSingle, err := WebPicturePaths("id a", []string{".png"})
	if err != nil {
		t.Fatal(err)
	}
	pDouble, err := WebPicturePaths("id  a", []string{".png"})
	if err != nil {
		t.Fatal(err)
	}
	if pSingle[0] == pDouble[0] {
		t.Fatalf("whitespace-distinct client IDs collided on %q", pSingle[0])
	}
	s1, err := SaveWebPictures("id a", pics[:1], now)
	if err != nil {
		t.Fatal(err)
	}
	s1.Keep()
	if _, err := SaveWebPictures("id a", []Picture{NewPicture(".png", []byte("clobber"))}, now); err == nil {
		t.Fatal("SaveWebPictures overwrote existing file despite O_EXCL")
	}
	if got, rerr := os.ReadFile(s1.Paths[0]); rerr != nil || string(got) != "png-bytes" {
		t.Fatalf("existing file altered after failed O_EXCL write: %q, %v", got, rerr)
	}

	// Blocker 2: symlink at screenshots directory is refused by PruneScreenshots, SaveWebPictures, and SavePictures,
	// and never deletes files inside the symlink target!
	symState := t.TempDir()
	t.Setenv("XDG_STATE_HOME", symState)
	victimDir := t.TempDir()
	victimFile := filepath.Join(victimDir, "0123456789abcdef-1.png")
	if err := os.WriteFile(victimFile, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(victimFile, past, past)
	if err := os.MkdirAll(filepath.Join(symState, "dev"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victimDir, filepath.Join(symState, "dev", "screenshots")); err != nil {
		t.Fatal(err)
	}
	if err := PruneScreenshots(now); err == nil {
		t.Fatal("PruneScreenshots followed symlinked screenshots directory")
	}
	if _, err := os.Stat(victimFile); err != nil {
		t.Fatalf("PruneScreenshots deleted file through symlink: %v", err)
	}
	if _, err := SaveWebPictures("sym-msg", pics[:1], now); err == nil {
		t.Fatal("SaveWebPictures followed symlinked screenshots directory")
	}
	if _, err := SavePictures(Go{UUID: "sym-term"}, pics[:1], now); err == nil {
		t.Fatal("SavePictures followed symlinked screenshots directory")
	}

	// Blocker 2: SavedWebPictures.Remove unlinks via pinned dirFD even if screenshots path is swapped after save.
	pinState := t.TempDir()
	t.Setenv("XDG_STATE_HOME", pinState)
	saved, err := SaveWebPictures("pinned-msg", pics[:1], now)
	if err != nil {
		t.Fatal(err)
	}
	origDir := filepath.Join(pinState, "dev", "screenshots")
	movedDir := filepath.Join(pinState, "dev", "screenshots-moved")
	decoyDir := t.TempDir()
	decoyFile := filepath.Join(decoyDir, filepath.Base(saved.Paths[0]))
	if err := os.WriteFile(decoyFile, []byte("decoy"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(origDir, movedDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(decoyDir, origDir); err != nil {
		t.Fatal(err)
	}
	saved.Remove()
	if _, err := os.Stat(filepath.Join(movedDir, filepath.Base(saved.Paths[0]))); !os.IsNotExist(err) {
		t.Errorf("pinned Remove did not delete original file in moved inode: %v", err)
	}
	if _, err := os.Stat(decoyFile); err != nil {
		t.Errorf("pinned Remove deleted decoy file through swapped symlink: %v", err)
	}
}

func TestSavePictures(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	now := time.Now()
	pics := []Picture{{".png", []byte("a")}, {".jpg", []byte("b")}}
	old, err := SavePictures(Go{UUID: "old"}, pics[:1], now)
	if err != nil {
		t.Fatal(err)
	}
	// The uuid comes from a transcript: it never leads out of the folder
	paths, err := SavePictures(Go{UUID: "../../x"}, pics, now)
	if err != nil || len(paths) != 2 {
		t.Fatalf("SavePictures = %v, %v", paths, err)
	}
	for i, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil || string(data) != string(pics[i].data) || filepath.Dir(p) != filepath.Join(state, "dev", "screenshots") {
			t.Errorf("%s = %q, %v", p, data, err)
		}
	}
	long := now.Add(-keepThreads - time.Hour)
	if err := os.Chtimes(old[0], long, long); err != nil {
		t.Fatal(err)
	}
	if _, err := SavePictures(Go{UUID: "new"}, pics[:1], now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old[0]); !os.IsNotExist(err) {
		t.Errorf("a picture past keepThreads stays: %v", err)
	}
	if _, err := os.Stat(paths[0]); err != nil {
		t.Errorf("a fresh picture went: %v", err)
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

func TestValidWebScreenshotID(t *testing.T) {
	valid := []string{
		"web-0123456789abcdef0123456789abcdef-1.png",
		"web-a4f8c102e9b34d7a1209f3e8c4567b12-2.jpg",
		"web-deadbeefcafebabe0011223344556677-3.webp",
		"web-ffffffffffffffffffffffffffffffff-4.gif",
	}
	for _, id := range valid {
		if !ValidWebScreenshotID(id) {
			t.Errorf("ValidWebScreenshotID(%q) = false, want true", id)
		}
	}
	invalid := []string{
		"",
		"..",
		"../web-0123456789abcdef0123456789abcdef-1.png",
		"sub/web-0123456789abcdef0123456789abcdef-1.png",
		`sub\web-0123456789abcdef0123456789abcdef-1.png`,
		"0123456789abcdef-1.png",                       // terminal screenshot
		"web-0123456789abcdef-1.png",                   // only 16 hex chars
		"web-0123456789abcdef0123456789abcdef-0.png",   // index 0
		"web-0123456789abcdef0123456789abcdef-5.png",   // index > 4
		"web-0123456789ABCDEF0123456789abcdef-1.png",   // uppercase hex
		"web-0123456789abcdef0123456789abcdef-1.jpeg",  // non-canonical ext
		"web-0123456789abcdef0123456789abcdef-1.svg",   // disallowed ext
		"web-0123456789abcdef0123456789abcdef-1.png\n", // trailing newline
		"web-0123456789abcdef0123456789abcdef0-1.png",  // 33 hex chars
	}
	for _, id := range invalid {
		if ValidWebScreenshotID(id) {
			t.Errorf("ValidWebScreenshotID(%q) = true, want false", id)
		}
	}
}

func TestReadWebScreenshotSafety(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	now := time.Now()

	// Missing directory returns fs.ErrNotExist.
	missingID := "web-0123456789abcdef0123456789abcdef-1.png"
	if _, _, err := ReadWebScreenshot(missingID); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing dir err = %v, want fs.ErrNotExist", err)
	}

	// Invalid ID rejected before touching filesystem.
	for _, bad := range []string{"../secret.png", "a/b.png", "0123456789abcdef-1.png"} {
		if _, _, err := ReadWebScreenshot(bad); !errors.Is(err, ErrInvalidWebScreenshotID) {
			t.Errorf("ReadWebScreenshot(%q) err = %v, want ErrInvalidWebScreenshotID", bad, err)
		}
	}

	// Valid saved web screenshot is read cleanly.
	saved, err := SaveWebPictures("read-test-msg", []Picture{
		NewPicture(".png", []byte("png-payload")),
		NewPicture(".webp", []byte("webp-payload")),
	}, now)
	if err != nil {
		t.Fatal(err)
	}
	defer saved.Keep()

	id1 := filepath.Base(saved.Paths[0])
	id2 := filepath.Base(saved.Paths[1])
	got1, ct1, err := ReadWebScreenshot(id1)
	if err != nil || string(got1) != "png-payload" || ct1 != "image/png" {
		t.Fatalf("ReadWebScreenshot(%s) = (%q, %q, %v)", id1, got1, ct1, err)
	}
	got2, ct2, err := ReadWebScreenshot(id2)
	if err != nil || string(got2) != "webp-payload" || ct2 != "image/webp" {
		t.Fatalf("ReadWebScreenshot(%s) = (%q, %q, %v)", id2, got2, ct2, err)
	}

	// Missing file in existing dir returns fs.ErrNotExist.
	if _, _, err := ReadWebScreenshot(missingID); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing file err = %v, want fs.ErrNotExist", err)
	}

	shotDir := filepath.Dir(saved.Paths[0])

	// Symlinked file inside screenshots/ is refused (O_NOFOLLOW).
	secretFile := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(secretFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	symID := "web-11111111111111111111111111111111-1.png"
	if err := os.Symlink(secretFile, filepath.Join(shotDir, symID)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadWebScreenshot(symID); !errors.Is(err, ErrUnsafeWebScreenshot) {
		t.Fatalf("symlink file err = %v, want ErrUnsafeWebScreenshot", err)
	}

	// Non-regular file (directory) is refused (S_IFREG).
	dirID := "web-22222222222222222222222222222222-1.png"
	if err := os.Mkdir(filepath.Join(shotDir, dirID), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadWebScreenshot(dirID); !errors.Is(err, ErrUnsafeWebScreenshot) {
		t.Fatalf("directory as screenshot err = %v, want ErrUnsafeWebScreenshot", err)
	}

	// A FIFO is refused without waiting for a writer.
	fifoID := "web-44444444444444444444444444444444-1.png"
	if err := sysunix.Mkfifo(filepath.Join(shotDir, fifoID), 0o600); err != nil {
		t.Fatal(err)
	}
	refused := make(chan error, 1)
	go func() {
		_, _, err := ReadWebScreenshot(fifoID)
		refused <- err
	}()
	select {
	case err := <-refused:
		if !errors.Is(err, ErrUnsafeWebScreenshot) {
			t.Fatalf("FIFO as screenshot err = %v, want ErrUnsafeWebScreenshot", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ReadWebScreenshot waits for a FIFO's writer")
	}

	// Oversized file (> MaxWebScreenshotBytes) is refused.
	bigID := "web-33333333333333333333333333333333-1.png"
	if err := os.WriteFile(filepath.Join(shotDir, bigID), bytes.Repeat([]byte{'x'}, MaxWebScreenshotBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadWebScreenshot(bigID); !errors.Is(err, ErrUnsafeWebScreenshot) {
		t.Fatalf("oversized screenshot err = %v, want ErrUnsafeWebScreenshot", err)
	}

	// Symlinked screenshots/ directory itself is refused.
	symState := t.TempDir()
	t.Setenv("XDG_STATE_HOME", symState)
	victimDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(victimDir, missingID), []byte("nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(symState, "dev"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victimDir, filepath.Join(symState, "dev", "screenshots")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadWebScreenshot(missingID); !errors.Is(err, ErrUnsafeWebScreenshot) {
		t.Fatalf("symlinked screenshots dir err = %v, want ErrUnsafeWebScreenshot", err)
	}
}

func TestExtractWebScreenshotIDs(t *testing.T) {
	id1 := "web-a4f8c102e9b34d7a1209f3e8c4567b12-1.png"
	id2 := "web-a4f8c102e9b34d7a1209f3e8c4567b12-2.webp"

	cases := []struct {
		name     string
		in       string
		wantText string
		wantIDs  []string
	}{
		{
			name:     "text plus two screenshot paths",
			in:       "Check these\n\n/Users/alice/.local/state/dev/screenshots/" + id1 + "\n~/.local/state/dev/screenshots/" + id2,
			wantText: "Check these",
			wantIDs:  []string{id1, id2},
		},
		{
			name:     "image only paths",
			in:       "/Users/alice/.local/state/dev/screenshots/" + id1 + "\n/Users/alice/.local/state/dev/screenshots/" + id2,
			wantText: "",
			wantIDs:  []string{id1, id2},
		},
		{
			name:     "quoted path with spaces in parent dir",
			in:       "See '/Users/alice/My Data/screenshots/" + id1 + "' please",
			wantText: "See please",
			wantIDs:  []string{id1},
		},
		{
			name:     "ignores non-screenshots dir, terminal names, and URLs",
			in:       "See /tmp/other/" + id1 + " and /Users/alice/.local/state/dev/screenshots/0123456789abcdef-1.png and https://example.com/screenshots/" + id1,
			wantText: "See /tmp/other/" + id1 + " and /Users/alice/.local/state/dev/screenshots/0123456789abcdef-1.png and https://example.com/screenshots/" + id1,
			wantIDs:  nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotText, gotIDs := ExtractWebScreenshotIDs(tc.in)
			if gotText != tc.wantText || !slices.Equal(gotIDs, tc.wantIDs) {
				t.Errorf("ExtractWebScreenshotIDs(%q) = (%q, %v), want (%q, %v)", tc.in, gotText, gotIDs, tc.wantText, tc.wantIDs)
			}
		})
	}
}
