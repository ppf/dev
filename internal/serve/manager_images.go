package serve

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"io/fs"
	"log"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ppf/dev/internal/inbox"
	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/vp8"
	"golang.org/x/image/vp8l"
	"golang.org/x/image/webp"
)

const (
	// MaxManagerImages is the maximum number of images accepted in one /manager message.
	MaxManagerImages = 4
	// MaxManagerImageBytes caps each uploaded image at 5 MB.
	MaxManagerImageBytes = 5 << 20
	// MaxManagerMultipartBytes caps the whole multipart request body at 22 MB.
	MaxManagerMultipartBytes = 22 << 20
	// MaxManagerTextBytes caps the message text at 16 KB.
	MaxManagerTextBytes = 16 << 10
	// maxManagerImageDim and maxManagerImagePixels bound decoded image geometry against malformed bombs;
	// WebP performs full bitstream decoding so it keeps a tighter per-decode pixel budget.
	maxManagerImageDim         = 32768
	maxManagerImagePixels      = 64_000_000
	maxManagerWebPDecodePixels = 32_000_000
	managerThumbMaxSide        = 280
	managerThumbJPEGQuality    = 82
	managerThumbMaxPixels      = 16 << 20 // larger originals are served as-is, not decoded per request

	managerSendReadTimeout  = 90 * time.Second
	managerSendWriteTimeout = 120 * time.Second
)

// ManagerImage is a server-validated image uploaded via POST /v1/manager/send.
type ManagerImage struct {
	Ext    string // canonical extension from validated content: .png, .jpg, .gif, .webp
	SHA256 string // lowercase hex SHA-256 of Data
	Data   []byte
}

type managerImageMeta struct {
	Ext          string
	ContentType  string
	Width        int
	Height       int
	AnimatedWebP bool
}

// inspectManagerImage verifies raw image bytes strictly by magic bytes, config decode, and pixel-budget guards.
func inspectManagerImage(data []byte) (managerImageMeta, error) {
	if len(data) == 0 {
		return managerImageMeta{}, errors.New("image file is empty")
	}
	if len(data) > MaxManagerImageBytes {
		return managerImageMeta{}, errors.New("image exceeds 5 MB limit")
	}
	if isHEIF(data) {
		return managerImageMeta{}, errors.New("HEIC/HEIF images are not supported by Claude; convert to JPEG or PNG")
	}
	var meta managerImageMeta
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil || format != "png" {
			return managerImageMeta{}, errors.New("corrupt or invalid PNG image")
		}
		meta = managerImageMeta{Ext: ".png", ContentType: "image/png", Width: cfg.Width, Height: cfg.Height}
	case bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff}):
		cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil || format != "jpeg" {
			return managerImageMeta{}, errors.New("corrupt or invalid JPEG image")
		}
		meta = managerImageMeta{Ext: ".jpg", ContentType: "image/jpeg", Width: cfg.Width, Height: cfg.Height}
	case bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a")):
		cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil || format != "gif" {
			return managerImageMeta{}, errors.New("corrupt or invalid GIF image")
		}
		meta = managerImageMeta{Ext: ".gif", ContentType: "image/gif", Width: cfg.Width, Height: cfg.Height}
	case len(data) >= 12 && bytes.Equal(data[0:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")):
		w, h, animated, ok := decodeWebPInfo(data)
		if !ok {
			return managerImageMeta{}, errors.New("corrupt or invalid WebP image")
		}
		meta = managerImageMeta{Ext: ".webp", ContentType: "image/webp", Width: w, Height: h, AnimatedWebP: animated}
	default:
		return managerImageMeta{}, errors.New("unsupported image format; use PNG, JPEG, GIF, or WebP")
	}
	if !validImageDims(meta.Width, meta.Height) {
		return managerImageMeta{}, errors.New("invalid image dimensions")
	}
	return meta, nil
}

// ValidateManagerImage verifies raw image bytes strictly by content (magic bytes + config decode),
// never by filename or client Content-Type. Accepts PNG, JPEG, GIF, and WebP only.
func ValidateManagerImage(data []byte) (ManagerImage, error) {
	meta, err := inspectManagerImage(data)
	if err != nil {
		return ManagerImage{}, err
	}
	sum := sha256.Sum256(data)
	return ManagerImage{
		Ext:    meta.Ext,
		SHA256: hex.EncodeToString(sum[:]),
		Data:   data,
	}, nil
}

// isHEIF detects ISO Base Media File Format containers carrying HEIC/HEIF brands.
func isHEIF(data []byte) bool {
	if len(data) < 12 || !bytes.Equal(data[4:8], []byte("ftyp")) {
		return false
	}
	brand := string(data[8:12])
	switch brand {
	case "heic", "heix", "hevc", "hevx", "heim", "heis", "hevm", "hevs", "mif1", "msf1":
		return true
	}
	return false
}

func validImageDims(w, h int) bool {
	return w > 0 && h > 0 && w <= maxManagerImageDim && h <= maxManagerImageDim && int64(w)*int64(h) <= maxManagerImagePixels
}

func validWebPDims(w, h int) bool {
	return w > 0 && h > 0 && w <= maxManagerImageDim && h <= maxManagerImageDim && int64(w)*int64(h) <= maxManagerWebPDecodePixels
}

func validateVP8Chunk(payload []byte) (int, int, bool) {
	if len(payload) < 10 {
		return 0, 0, false
	}
	d := vp8.NewDecoder()
	d.Init(bytes.NewReader(payload), len(payload))
	fh, err := d.DecodeFrameHeader()
	if err != nil || !validWebPDims(fh.Width, fh.Height) {
		return 0, 0, false
	}
	if _, err := d.DecodeFrame(); err != nil {
		return 0, 0, false
	}
	return fh.Width, fh.Height, true
}

func validateVP8LChunk(payload []byte) (int, int, bool) {
	if len(payload) < 6 {
		return 0, 0, false
	}
	cfg, err := vp8l.DecodeConfig(bytes.NewReader(payload))
	if err != nil || !validWebPDims(cfg.Width, cfg.Height) {
		return 0, 0, false
	}
	if _, err := vp8l.Decode(bytes.NewReader(payload)); err != nil {
		return 0, 0, false
	}
	return cfg.Width, cfg.Height, true
}

func validateANMFChunk(payload []byte) bool {
	// ANMF header is 16 bytes (X:3, Y:3, W-1:3, H-1:3, Duration:3, Flags:1) + frame bitstream chunks.
	if len(payload) <= 16 {
		return false
	}
	fw := int(uint32(payload[6])|uint32(payload[7])<<8|uint32(payload[8])<<16) + 1
	fh := int(uint32(payload[9])|uint32(payload[10])<<8|uint32(payload[11])<<16) + 1
	if !validWebPDims(fw, fh) {
		return false
	}
	hasBitstream := false
	for off := int64(16); off < int64(len(payload)); {
		if off+8 > int64(len(payload)) {
			return false
		}
		subCC := string(payload[off : off+4])
		subSize := int64(binary.LittleEndian.Uint32(payload[off+4 : off+8]))
		if subSize < 0 || off+8+subSize > int64(len(payload)) {
			return false
		}
		subData := payload[off+8 : off+8+subSize]
		switch subCC {
		case "VP8 ":
			if _, _, ok := validateVP8Chunk(subData); !ok {
				return false
			}
			hasBitstream = true
		case "VP8L":
			if _, _, ok := validateVP8LChunk(subData); !ok {
				return false
			}
			hasBitstream = true
		}
		off += 8 + subSize + (subSize & 1)
	}
	return hasBitstream
}

func decodeWebPInfo(data []byte) (int, int, bool, bool) {
	if len(data) < 20 || !bytes.Equal(data[0:4], []byte("RIFF")) || !bytes.Equal(data[8:12], []byte("WEBP")) {
		return 0, 0, false, false
	}
	riffSize := int64(binary.LittleEndian.Uint32(data[4:8]))
	end := 8 + riffSize
	if riffSize < 12 || end > int64(len(data)) {
		return 0, 0, false, false
	}
	fourCC := string(data[12:16])
	chunkSize := int64(binary.LittleEndian.Uint32(data[16:20]))
	if chunkSize < 0 || 20+chunkSize > end {
		return 0, 0, false, false
	}
	payload := data[20 : 20+chunkSize]
	switch fourCC {
	case "VP8 ":
		w, h, ok := validateVP8Chunk(payload)
		return w, h, false, ok
	case "VP8L":
		w, h, ok := validateVP8LChunk(payload)
		return w, h, false, ok
	case "VP8X":
		// Extended: chunk size must be 10; reserved bits 0, 6, 7 must be zero; canvas dims > 0;
		// and subsequent chunks must contain actual VP8/VP8L image data or ANIM+ANMF frames.
		if len(payload) != 10 || payload[0]&0xc1 != 0 {
			return 0, 0, false, false
		}
		canvasW := int(uint32(payload[4])|uint32(payload[5])<<8|uint32(payload[6])<<16) + 1
		canvasH := int(uint32(payload[7])|uint32(payload[8])<<8|uint32(payload[9])<<16) + 1
		if !validWebPDims(canvasW, canvasH) {
			return 0, 0, false, false
		}
		isAnim := payload[0]&0x02 != 0
		hasImage, hasAnim, hasFrame := false, false, false
		for off := int64(30); off < end; {
			if off+8 > end {
				return 0, 0, false, false
			}
			cc := string(data[off : off+4])
			cSize := int64(binary.LittleEndian.Uint32(data[off+4 : off+8]))
			if cSize < 0 || off+8+cSize > end {
				return 0, 0, false, false
			}
			cData := data[off+8 : off+8+cSize]
			switch cc {
			case "VP8 ":
				if isAnim {
					return 0, 0, false, false
				}
				if w, h, ok := validateVP8Chunk(cData); !ok || w > canvasW || h > canvasH {
					return 0, 0, false, false
				}
				hasImage = true
			case "VP8L":
				if isAnim {
					return 0, 0, false, false
				}
				if w, h, ok := validateVP8LChunk(cData); !ok || w > canvasW || h > canvasH {
					return 0, 0, false, false
				}
				hasImage = true
			case "ANIM":
				if len(cData) < 6 {
					return 0, 0, false, false
				}
				hasAnim = true
			case "ANMF":
				if !isAnim || !validateANMFChunk(cData) {
					return 0, 0, false, false
				}
				hasFrame = true
			}
			off += 8 + cSize + (cSize & 1)
		}
		if isAnim {
			return canvasW, canvasH, true, hasAnim && hasFrame
		}
		if !hasImage {
			return 0, 0, false, false
		}
		cfg, err := webp.DecodeConfig(bytes.NewReader(data))
		if err != nil || !validWebPDims(cfg.Width, cfg.Height) {
			return 0, 0, false, false
		}
		if _, err := webp.Decode(bytes.NewReader(data)); err != nil {
			return 0, 0, false, false
		}
		return canvasW, canvasH, false, true
	default:
		return 0, 0, false, false
	}
}

// managerImage serves GET /v1/manager/images/{id} (with optional ?thumb=1) under mgrGuard.
// No X-Dev-Page header is required so native <img> tags work with the SameSite=Strict session cookie.
func (cfg Config) managerImage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !inbox.ValidWebScreenshotID(id) {
		w.Header().Set("Cache-Control", "no-store")
		writeError(w, http.StatusBadRequest, "invalid image id")
		return
	}
	data, _, err := inbox.ReadWebScreenshot(id)
	if err != nil {
		w.Header().Set("Cache-Control", "no-store")
		switch {
		case errors.Is(err, fs.ErrNotExist):
			writeError(w, http.StatusNotFound, "image not found")
		case errors.Is(err, inbox.ErrInvalidWebScreenshotID):
			writeError(w, http.StatusBadRequest, "invalid image id")
		case errors.Is(err, inbox.ErrUnsafeWebScreenshot):
			log.Printf("dev serve: manager image %s refused: %v", id, err)
			writeError(w, http.StatusNotFound, "image not found")
		default:
			log.Printf("dev serve: manager image %s: %v", id, err)
			writeError(w, http.StatusInternalServerError, "could not read image")
		}
		return
	}
	meta, err := inspectManagerImage(data)
	if err != nil {
		log.Printf("dev serve: manager image %s invalid content: %v", id, err)
		w.Header().Set("Cache-Control", "no-store")
		writeError(w, http.StatusNotFound, "image not found")
		return
	}
	q := r.URL.Query().Get("thumb")
	thumb := q == "1" || q == "true"
	sum := sha256.Sum256(data)
	etag := fmt.Sprintf(`"%x"`, sum)
	if thumb {
		etag = fmt.Sprintf(`"%x-%d-%d"`, sum, managerThumbMaxSide, managerThumbJPEGQuality)
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'")
	// no-cache: a browser asks before each reuse, so an unpaired one gets mgrGuard's refusal, not its old copy
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Set("ETag", etag)
	if matches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	out, contentType := data, meta.ContentType
	if thumb {
		out, contentType = makeManagerThumbnail(data, meta)
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(out)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}

func makeManagerThumbnail(data []byte, meta managerImageMeta) ([]byte, string) {
	if meta.AnimatedWebP || (meta.Width <= managerThumbMaxSide && meta.Height <= managerThumbMaxSide) || meta.Width*meta.Height > managerThumbMaxPixels {
		return data, meta.ContentType
	}
	var (
		src image.Image
		err error
	)
	switch meta.Ext {
	case ".png":
		src, err = png.Decode(bytes.NewReader(data))
	case ".jpg":
		src, err = jpeg.Decode(bytes.NewReader(data))
	case ".gif":
		src, err = gif.Decode(bytes.NewReader(data))
	case ".webp":
		src, err = webp.Decode(bytes.NewReader(data))
	default:
		return data, meta.ContentType
	}
	if err != nil || src == nil {
		log.Printf("dev serve: manager thumbnail decode failed, serving original: %v", err)
		return data, meta.ContentType
	}
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	if sw <= 0 || sh <= 0 || (sw <= managerThumbMaxSide && sh <= managerThumbMaxSide) {
		return data, meta.ContentType
	}
	var dw, dh int
	if sw >= sh {
		dw = managerThumbMaxSide
		dh = max(1, (sh*managerThumbMaxSide+sw/2)/sw)
	} else {
		dh = managerThumbMaxSide
		dw = max(1, (sw*managerThumbMaxSide+sh/2)/sh)
	}
	dst := image.NewNRGBA(image.Rect(0, 0, dw, dh))
	xdraw.BiLinear.Scale(dst, dst.Bounds(), src, b, xdraw.Over, nil)

	var buf bytes.Buffer
	if meta.Ext != ".jpg" && nrgbaHasAlpha(dst) {
		if err := png.Encode(&buf, dst); err != nil {
			log.Printf("dev serve: manager thumbnail encode failed, serving original: %v", err)
			return data, meta.ContentType
		}
		return buf.Bytes(), "image/png"
	}
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: managerThumbJPEGQuality}); err != nil {
		log.Printf("dev serve: manager thumbnail encode failed, serving original: %v", err)
		return data, meta.ContentType
	}
	return buf.Bytes(), "image/jpeg"
}

func nrgbaHasAlpha(img *image.NRGBA) bool {
	pix := img.Pix
	for i := 3; i < len(pix); i += 4 {
		if pix[i] != 0xff {
			return true
		}
	}
	return false
}

func hasUnsupportedControlChars(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 0x20 && c != '\n' && c != '\r' && c != '\t' {
			return true
		}
	}
	return false
}

// parseManagerSendRequest decodes and validates POST /v1/manager/send for both JSON (text-only)
// and multipart/form-data (optional text + 1..4 images) before the send lock is acquired.
func parseManagerSendRequest(w http.ResponseWriter, r *http.Request) (clientMsgID, text string, images []ManagerImage, statusCode int, errMsg string) {
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if mediaType == "multipart/form-data" {
		return parseManagerMultipart(w, r)
	}
	var req struct {
		ClientMsgID string `json:"client_msg_id"`
		Text        string `json:"text"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&req); err != nil {
		return "", "", nil, http.StatusBadRequest, `send {"client_msg_id":"...","text":"..."}`
	}
	clientMsgID = strings.TrimSpace(req.ClientMsgID)
	if clientMsgID == "" || len(clientMsgID) > 128 {
		return "", "", nil, http.StatusBadRequest, "client_msg_id is required (1..128 chars)"
	}
	if strings.TrimSpace(req.Text) == "" {
		return "", "", nil, http.StatusBadRequest, "text cannot be empty"
	}
	if len(req.Text) > MaxManagerTextBytes {
		return "", "", nil, http.StatusBadRequest, "text exceeds 16 KB limit"
	}
	if hasUnsupportedControlChars(req.Text) {
		return "", "", nil, http.StatusBadRequest, "text contains unsupported control characters"
	}
	return clientMsgID, req.Text, nil, 0, ""
}

func parseManagerMultipart(w http.ResponseWriter, r *http.Request) (clientMsgID, text string, images []ManagerImage, statusCode int, errMsg string) {
	rc := http.NewResponseController(w)
	now := time.Now()
	_ = rc.SetReadDeadline(now.Add(managerSendReadTimeout))
	_ = rc.SetWriteDeadline(now.Add(managerSendWriteTimeout))

	r.Body = http.MaxBytesReader(w, r.Body, MaxManagerMultipartBytes)
	mr, err := r.MultipartReader()
	if err != nil {
		return "", "", nil, http.StatusBadRequest, "invalid multipart/form-data request"
	}
	readBounded := func(src io.Reader, limit int64) ([]byte, bool, error) {
		b, err := io.ReadAll(io.LimitReader(src, limit+1))
		if err != nil {
			return nil, false, err
		}
		if int64(len(b)) > limit {
			return nil, true, nil
		}
		return b, false, nil
	}
	maxBytesErr := func(err error) bool {
		var mbe *http.MaxBytesError
		return errors.As(err, &mbe)
	}
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if maxBytesErr(err) {
				return "", "", nil, http.StatusRequestEntityTooLarge, "upload exceeds 22 MB total limit"
			}
			return "", "", nil, http.StatusBadRequest, "could not read multipart upload"
		}
		name := part.FormName()
		switch name {
		case "client_msg_id":
			b, over, rerr := readBounded(part, 256)
			_ = part.Close()
			if rerr != nil {
				if maxBytesErr(rerr) {
					return "", "", nil, http.StatusRequestEntityTooLarge, "upload exceeds 22 MB total limit"
				}
				return "", "", nil, http.StatusBadRequest, "could not read client_msg_id"
			}
			if over {
				return "", "", nil, http.StatusBadRequest, "client_msg_id is required (1..128 chars)"
			}
			clientMsgID = strings.TrimSpace(string(b))
		case "text":
			b, over, rerr := readBounded(part, MaxManagerTextBytes)
			_ = part.Close()
			if rerr != nil {
				if maxBytesErr(rerr) {
					return "", "", nil, http.StatusRequestEntityTooLarge, "upload exceeds 22 MB total limit"
				}
				return "", "", nil, http.StatusBadRequest, "could not read message text"
			}
			if over {
				return "", "", nil, http.StatusBadRequest, "text exceeds 16 KB limit"
			}
			text = string(b)
		case "images", "image":
			if len(images) >= MaxManagerImages {
				_ = part.Close()
				return "", "", nil, http.StatusBadRequest, fmt.Sprintf("at most %d images per message", MaxManagerImages)
			}
			b, over, rerr := readBounded(part, MaxManagerImageBytes)
			_ = part.Close()
			if rerr != nil {
				if maxBytesErr(rerr) {
					return "", "", nil, http.StatusRequestEntityTooLarge, "upload exceeds 22 MB total limit"
				}
				return "", "", nil, http.StatusBadRequest, "could not read uploaded image"
			}
			if over {
				return "", "", nil, http.StatusRequestEntityTooLarge, "image exceeds 5 MB limit"
			}
			img, verr := ValidateManagerImage(b)
			if verr != nil {
				return "", "", nil, http.StatusBadRequest, verr.Error()
			}
			images = append(images, img)
		default:
			_, _ = io.Copy(io.Discard, io.LimitReader(part, 64<<10))
			_ = part.Close()
		}
	}
	if clientMsgID == "" || len(clientMsgID) > 128 {
		return "", "", nil, http.StatusBadRequest, "client_msg_id is required (1..128 chars)"
	}
	if strings.TrimSpace(text) == "" && len(images) == 0 {
		return "", "", nil, http.StatusBadRequest, "message requires text or at least one image"
	}
	if hasUnsupportedControlChars(text) {
		return "", "", nil, http.StatusBadRequest, "text contains unsupported control characters"
	}
	return clientMsgID, text, images, 0, ""
}
