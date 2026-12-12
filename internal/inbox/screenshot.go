package inbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/ppf/dev/internal/config"
	sysunix "golang.org/x/sys/unix"
)

// Picture is one picture of a message, as the transcript or a web upload holds it.
type Picture struct {
	ext  string
	data []byte
}

// NewPicture constructs a Picture from a validated canonical extension (.png, .jpg, .gif, .webp) and bytes.
func NewPicture(ext string, data []byte) Picture {
	return Picture{ext: ext, data: data}
}

// pictureExts are the media types Claude Code attaches.
var pictureExts = map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif", "image/webp": ".webp"}

// LatestScreenshot is the user's latest message in the transcript at path when it holds only pictures, under LatestGo's
// checks of who sent it; unlike a go, never an earlier one of the turn.
func LatestScreenshot(path, socket, conversation string) (Go, []Picture, error) {
	turn, _, _, err := readTurn(path, "--screenshot")
	if err != nil {
		return Go{}, nil, err
	}
	last := turn[len(turn)-1]
	text := last.text()
	refuse := func(reason string) (Go, []Picture, error) {
		return Go{}, nil, errors.New("--screenshot: " + reason + askAgain)
	}
	if why := typedRefusal(last, text, false); why != "" {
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
	if web, err := sentPicture(socket, conversation); err != nil {
		return Go{}, nil, err
	} else if web {
		return Go{}, nil, errors.New("--screenshot: a picture came from the /manager web composer in this conversation, and dev can't tell this one from it: ask with a --hand-on approval card and use --approval <id>")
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

// MaxWebScreenshotBytes caps web screenshot reads at 5 MiB (matching serve.MaxManagerImageBytes).
const MaxWebScreenshotBytes = 5 << 20

var (
	// ErrInvalidWebScreenshotID is returned when a screenshot ID fails the strict web-* allowlist.
	ErrInvalidWebScreenshotID = errors.New("invalid web screenshot id")
	// ErrUnsafeWebScreenshot is returned when a screenshot directory/file is a symlink, non-regular file, or exceeds MaxWebScreenshotBytes.
	ErrUnsafeWebScreenshot = errors.New("unsafe web screenshot file")
)

// devScreenshotName matches strictly the two dev-owned screenshot filename formats:
// - PR #409 terminal screenshots: <16-hex>-<n>.<ext>
// - #651 web composer uploads: web-<16..64-hex>-<n>.<ext>
var devScreenshotName = regexp.MustCompile(`^(?:web-[0-9a-f]{16,64}|[0-9a-f]{16})-[1-9][0-9]*\.(?:png|jpg|gif|webp)$`)

// webScreenshotIDRe is the strict allowlist for web screenshots served via GET /v1/manager/images/{id}.
var webScreenshotIDRe = regexp.MustCompile(`^web-[0-9a-f]{32}-[1-4]\.(?:png|jpg|webp|gif)$`)

func isDevScreenshotName(name string) bool {
	return devScreenshotName.MatchString(name)
}

// ValidWebScreenshotID reports whether id matches the strict web screenshot filename allowlist
// (^web-[0-9a-f]{32}-[1-4]\.(png|jpg|webp|gif)$), rejecting path traversal, separators, terminal names, and other inputs.
func ValidWebScreenshotID(id string) bool {
	return webScreenshotIDRe.MatchString(id)
}

func webScreenshotContentType(id string) string {
	switch filepath.Ext(id) {
	case ".png":
		return "image/png"
	case ".jpg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	default:
		return ""
	}
}

// ReadWebScreenshot safely reads an allowlisted web screenshot via a pinned screenshots directory FD
// using O_RDONLY|O_NOFOLLOW|O_NONBLOCK|O_CLOEXEC, verifying S_IFREG and size <= MaxWebScreenshotBytes.
// Returns fs.ErrNotExist when the directory or file does not exist.
func ReadWebScreenshot(id string) ([]byte, string, error) {
	if !ValidWebScreenshotID(id) {
		return nil, "", ErrInvalidWebScreenshotID
	}
	dirFD, _, err := openScreenshotsDirFD(false)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, "", fs.ErrNotExist
		}
		if errors.Is(err, sysunix.ELOOP) || errors.Is(err, sysunix.ENOTDIR) {
			return nil, "", fmt.Errorf("%w: %v", ErrUnsafeWebScreenshot, err)
		}
		return nil, "", err
	}
	defer func() { _ = sysunix.Close(dirFD) }()

	// O_NONBLOCK: opening a FIFO would wait for a writer, before the type check below
	fd, err := sysunix.Openat(dirFD, id, sysunix.O_RDONLY|sysunix.O_NOFOLLOW|sysunix.O_NONBLOCK|sysunix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, sysunix.ENOENT) {
			return nil, "", fs.ErrNotExist
		}
		if errors.Is(err, sysunix.ELOOP) {
			return nil, "", fmt.Errorf("%w: %s is a symlink", ErrUnsafeWebScreenshot, id)
		}
		return nil, "", err
	}
	var st sysunix.Stat_t
	if err := sysunix.Fstat(fd, &st); err != nil {
		_ = sysunix.Close(fd)
		return nil, "", err
	}
	if st.Mode&sysunix.S_IFMT != sysunix.S_IFREG {
		_ = sysunix.Close(fd)
		return nil, "", fmt.Errorf("%w: %s is not a regular file", ErrUnsafeWebScreenshot, id)
	}
	if st.Size < 0 || st.Size > MaxWebScreenshotBytes {
		_ = sysunix.Close(fd)
		return nil, "", fmt.Errorf("%w: %s exceeds %d byte limit", ErrUnsafeWebScreenshot, id, MaxWebScreenshotBytes)
	}
	f := os.NewFile(uintptr(fd), id)
	data, rerr := io.ReadAll(io.LimitReader(f, MaxWebScreenshotBytes+1))
	_ = f.Close()
	if rerr != nil {
		return nil, "", rerr
	}
	if len(data) > MaxWebScreenshotBytes {
		return nil, "", fmt.Errorf("%w: %s exceeds %d byte limit", ErrUnsafeWebScreenshot, id, MaxWebScreenshotBytes)
	}
	return data, webScreenshotContentType(id), nil
}

// webPictureKey derives an exact, collision-resistant storage key from clientMsgID using the same
// trimmed identity as BeginUserSendFull (never collapsing internal whitespace like TextSum).
func webPictureKey(clientMsgID string) string {
	return ExactSum(strings.TrimSpace(clientMsgID))[:32]
}

// ScreenshotsDir returns dev's screenshots folder ($XDG_STATE_HOME/dev/screenshots).
func ScreenshotsDir() (string, error) {
	state, err := config.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(state, "screenshots"), nil
}

// openScreenshotsDirFD opens and pins $XDG_STATE_HOME/dev/screenshots without following a symlink
// at the screenshots directory itself. When create is false and the directory does not exist, it returns fs.ErrNotExist.
func openScreenshotsDirFD(create bool) (dirFD int, dirPath string, err error) {
	state, err := config.StateDir()
	if err != nil {
		return -1, "", err
	}
	if create {
		if err := os.MkdirAll(state, 0o700); err != nil {
			return -1, "", err
		}
	}
	parentFD, err := sysunix.Open(state, sysunix.O_RDONLY|sysunix.O_DIRECTORY|sysunix.O_CLOEXEC, 0)
	if err != nil {
		if !create && errors.Is(err, sysunix.ENOENT) {
			return -1, "", fs.ErrNotExist
		}
		return -1, "", err
	}
	defer func() { _ = sysunix.Close(parentFD) }()

	if create {
		if err := sysunix.Mkdirat(parentFD, "screenshots", 0o700); err != nil && !errors.Is(err, sysunix.EEXIST) {
			return -1, "", err
		}
	}
	fd, err := sysunix.Openat(parentFD, "screenshots", sysunix.O_RDONLY|sysunix.O_DIRECTORY|sysunix.O_NOFOLLOW|sysunix.O_CLOEXEC, 0)
	if err != nil {
		if !create && errors.Is(err, sysunix.ENOENT) {
			return -1, "", fs.ErrNotExist
		}
		if errors.Is(err, sysunix.ELOOP) || errors.Is(err, sysunix.ENOTDIR) {
			return -1, "", fmt.Errorf("screenshots directory %s must be a real directory, not a symlink: %w", filepath.Join(state, "screenshots"), err)
		}
		return -1, "", err
	}
	var st sysunix.Stat_t
	if err := sysunix.Fstat(fd, &st); err != nil {
		_ = sysunix.Close(fd)
		return -1, "", err
	}
	if st.Mode&sysunix.S_IFMT != sysunix.S_IFDIR {
		_ = sysunix.Close(fd)
		return -1, "", fmt.Errorf("screenshots path %s is not a directory", filepath.Join(state, "screenshots"))
	}
	if create {
		_ = sysunix.Fchmod(fd, 0o700)
	}
	return fd, filepath.Join(state, "screenshots"), nil
}

func pruneScreenshotsFD(dirFD int, now time.Time) error {
	protected, err := queuedScreenshotNames()
	if err != nil {
		// Fail closed: if any manager queue file is unreadable, do not risk deleting a queued screenshot.
		return nil
	}
	listFD, err := sysunix.Openat(dirFD, ".", sysunix.O_RDONLY|sysunix.O_DIRECTORY|sysunix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(listFD), ".")
	names, err := f.Readdirnames(-1)
	_ = f.Close()
	if err != nil {
		return err
	}
	for _, name := range names {
		if !isDevScreenshotName(name) || protected[name] {
			continue
		}
		var st sysunix.Stat_t
		if err := sysunix.Fstatat(dirFD, name, &st, sysunix.AT_SYMLINK_NOFOLLOW); err != nil {
			continue
		}
		if st.Mode&sysunix.S_IFMT != sysunix.S_IFREG {
			continue
		}
		if now.Sub(time.Unix(st.Mtim.Sec, st.Mtim.Nsec)) > keepThreads {
			_ = sysunix.Unlinkat(dirFD, name, 0)
		}
	}
	return nil
}

// RemoveWebPictureFiles unlinks dev-owned screenshot files inside the pinned screenshots directory.
// Paths outside ScreenshotsDir or with non-dev filenames are ignored.
func RemoveWebPictureFiles(paths []string) {
	if len(paths) == 0 {
		return
	}
	dirFD, dir, err := openScreenshotsDirFD(false)
	if err != nil {
		return
	}
	defer func() { _ = sysunix.Close(dirFD) }()
	cleanDir := filepath.Clean(dir)
	for _, p := range paths {
		if p == "" {
			continue
		}
		cleanP := filepath.Clean(p)
		if filepath.Dir(cleanP) != cleanDir {
			continue
		}
		name := filepath.Base(cleanP)
		if !isDevScreenshotName(name) {
			continue
		}
		_ = sysunix.Unlinkat(dirFD, name, 0)
	}
}

func writeFileAtFD(dirFD int, name string, data []byte, exclusive bool) error {
	flags := sysunix.O_WRONLY | sysunix.O_CREAT | sysunix.O_NOFOLLOW | sysunix.O_CLOEXEC
	if exclusive {
		flags |= sysunix.O_EXCL
	} else {
		flags |= sysunix.O_TRUNC
	}
	fd, err := sysunix.Openat(dirFD, name, flags, 0o600)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), name)
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr != nil {
		_ = sysunix.Unlinkat(dirFD, name, 0)
		return werr
	}
	if cerr != nil {
		_ = sysunix.Unlinkat(dirFD, name, 0)
		return cerr
	}
	return nil
}

// PruneScreenshots removes dev-owned screenshot files older than keepThreads (7 days) relative to a
// pinned, non-symlinked screenshots directory descriptor, covering both PR #409 terminal screenshots
// and #651 web composer uploads without deleting unrelated files or following symlinks.
func PruneScreenshots(now time.Time) error {
	dirFD, _, err := openScreenshotsDirFD(false)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = sysunix.Close(dirFD) }()
	return pruneScreenshotsFD(dirFD, now)
}

// WebPicturePaths returns the deterministic dev-owned paths for a /manager web upload without writing files yet.
func WebPicturePaths(clientMsgID string, exts []string) ([]string, error) {
	dir, err := ScreenshotsDir()
	if err != nil {
		return nil, err
	}
	key := webPictureKey(clientMsgID)
	paths := make([]string, len(exts))
	for i, ext := range exts {
		paths[i] = filepath.Join(dir, fmt.Sprintf("web-%s-%d%s", key, i+1, ext))
	}
	return paths, nil
}

// SavedWebPictures holds paths written by SaveWebPictures together with the pinned directory fd
// so pre-paste refusal cleanup unlinks only the files created by this call relative to the same directory inode.
type SavedWebPictures struct {
	Paths []string
	dirFD int
	names []string
}

// Keep retains the written files on disk and closes the pinned directory descriptor.
func (s *SavedWebPictures) Keep() {
	if s != nil && s.dirFD >= 0 {
		_ = sysunix.Close(s.dirFD)
		s.dirFD = -1
	}
}

// Remove unlinks only the files created by this SaveWebPictures call via the pinned directory descriptor
// and closes the descriptor.
func (s *SavedWebPictures) Remove() {
	if s == nil || s.dirFD < 0 {
		return
	}
	for _, name := range s.names {
		_ = sysunix.Unlinkat(s.dirFD, name, 0)
	}
	_ = sysunix.Close(s.dirFD)
	s.dirFD = -1
}

// SaveWebPictures writes validated /manager web images exclusively (O_CREAT|O_EXCL) into a pinned,
// non-symlinked screenshots folder (0700 dir, 0600 files) under exact dev-owned names
// (web-<ExactSum(trimmed client_msg_id)[:32]>-<n><ext>) and prunes >7-day-old dev screenshots.
// Callers MUST call Keep() or Remove() on the returned handle.
func SaveWebPictures(clientMsgID string, pics []Picture, now time.Time) (*SavedWebPictures, error) {
	if len(pics) == 0 {
		return &SavedWebPictures{dirFD: -1}, nil
	}
	dirFD, dir, err := openScreenshotsDirFD(true)
	if err != nil {
		return nil, err
	}
	_ = pruneScreenshotsFD(dirFD, now)
	key := webPictureKey(clientMsgID)
	paths := make([]string, 0, len(pics))
	names := make([]string, 0, len(pics))
	for i, p := range pics {
		name := fmt.Sprintf("web-%s-%d%s", key, i+1, p.ext)
		if err := writeFileAtFD(dirFD, name, p.data, true); err != nil {
			for _, created := range names {
				_ = sysunix.Unlinkat(dirFD, created, 0)
			}
			_ = sysunix.Close(dirFD)
			return nil, err
		}
		names = append(names, name)
		paths = append(paths, filepath.Join(dir, name))
	}
	return &SavedWebPictures{Paths: paths, dirFD: dirFD, names: names}, nil
}

// SavePictures writes g's pictures to files the boss can open and returns their paths: a pasted picture has no file of
// its own, and macOS deletes a dragged screenshot's. Dev-owned files older than keepThreads go.
func SavePictures(g Go, pics []Picture, now time.Time) ([]string, error) {
	dirFD, dir, err := openScreenshotsDirFD(true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = sysunix.Close(dirFD) }()
	if err := pruneScreenshotsFD(dirFD, now); err != nil {
		return nil, err
	}
	var paths []string
	for i, p := range pics {
		name := fmt.Sprintf("%s-%d%s", TextSum(g.UUID), i+1, p.ext)
		if err := writeFileAtFD(dirFD, name, p.data, false); err != nil {
			return nil, err
		}
		paths = append(paths, filepath.Join(dir, name))
	}
	return paths, nil
}
