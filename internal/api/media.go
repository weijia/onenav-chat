package api

import (
	"errors"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/weijia/onenav-chat/internal/auth"
	"github.com/weijia/onenav-chat/internal/store"
)

// 媒体消息（图片 / 视频 / 语音）的上传、校验与静态下发。
//
// 设计要点：
//   - 落盘位置 <MEDIA_DIR>/<roomId>/<uuid>.<ext>，DB 只存站内相对路径 /media/<roomId>/<file>，
//     换域名或端口（比如 443 → 8443）不会让历史消息里的链接失效；
//   - 静态路由不鉴权：导出脚本（python）是用裸 GET 抓 media_url 的，带不了 token；
//     文件名是随机 uuid，不可猜；
//   - 对外返回时（API / 导出 / 兼容层）再按请求 Host 拼成绝对地址，方便跨域前端和脚本直接下载。

type mediaKind struct {
	messageType string
	maxBytes    int64
	exts        map[string]string // 扩展名 → Content-Type
}

var mediaKinds = map[string]mediaKind{
	"image": {
		messageType: "image",
		maxBytes:    8 << 20,
		exts: map[string]string{
			".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png",
			".gif": "image/gif", ".webp": "image/webp",
		},
	},
	"video": {
		messageType: "video",
		maxBytes:    80 << 20,
		exts: map[string]string{
			".mp4": "video/mp4", ".mov": "video/quicktime", ".webm": "video/webm",
		},
	},
	"audio": {
		messageType: "audio",
		maxBytes:    25 << 20,
		exts: map[string]string{
			".mp3": "audio/mpeg", ".m4a": "audio/mp4", ".aac": "audio/aac",
			".ogg": "audio/ogg", ".opus": "audio/ogg", ".wav": "audio/wav",
			".webm": "audio/webm", ".amr": "audio/amr",
		},
	},
}

var (
	mediaFileRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,120}$`)
	mediaRoomRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
)

// ---------- 上传 ----------

func (a *API) handleUploadMedia(w http.ResponseWriter, r *http.Request, claims auth.Claims) {
	roomID := r.PathValue("roomId")
	if _, ok := a.memberParticipant(r, claims, roomID); !ok {
		writeErr(w, http.StatusForbidden, "NOT_ROOM_MEMBER", "你不在这个房间里")
		return
	}
	if !claims.HasScope("chat.write") {
		writeErr(w, http.StatusForbidden, "INSUFFICIENT_SCOPE", "缺少 chat.write")
		return
	}
	if !a.ensureRoomActive(w, r, roomID) {
		return
	}

	// 1) 先按上限卡住整体请求体，避免大文件把磁盘/内存打爆
	kindName := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("kind")))
	kind, ok := mediaKinds[kindName]
	maxBody := int64(80 << 20)
	if ok {
		maxBody = kind.maxBytes + (1 << 20)
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)

	if err := r.ParseMultipartForm(8 << 20); err != nil {
		if errors.Is(err, http.ErrHandlerTimeout) || strings.Contains(err.Error(), "too large") {
			writeErr(w, http.StatusRequestEntityTooLarge, "VALIDATION_ERROR", "文件太大，超出该类型上限")
			return
		}
		writeErr(w, http.StatusBadRequest, "INVALID_REQUEST", "上传内容不是合法的 multipart/form-data")
		return
	}
	defer func() { _ = r.MultipartForm.RemoveAll() }()

	file, header, err := r.FormFile("file")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "VALIDATION_ERROR", "缺少 file 字段")
		return
	}
	defer file.Close()

	// 2) 嗅探真实类型（前 512 字节），不用客户端给的 Content-Type
	head := make([]byte, 512)
	n, err := io.ReadFull(file, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		writeErr(w, http.StatusBadRequest, "VALIDATION_ERROR", "读取上传文件失败")
		return
	}
	head = head[:n]
	sniffed := http.DetectContentType(head)

	if kindName == "" {
		kindName = kindFromMIME(sniffed)
		kind, ok = mediaKinds[kindName]
	}
	if !ok {
		writeErr(w, http.StatusBadRequest, "VALIDATION_ERROR", "kind 只能是 image / video / audio")
		return
	}

	ext := mediaExt(kind, header.Filename, sniffed)
	if ext == "" {
		writeErr(w, http.StatusBadRequest, "VALIDATION_ERROR", "不支持的文件类型："+sniffed)
		return
	}

	// 3) 落盘
	dir := filepath.Join(a.Cfg.MediaDir, roomID)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		writeErr(w, http.StatusInternalServerError, "INTERNAL_ERROR", "创建媒体目录失败")
		return
	}
	name := store.NewID() + ext
	dst := filepath.Join(dir, name)
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "INTERNAL_ERROR", "保存文件失败")
		return
	}

	if _, err := out.Write(head); err != nil {
		out.Close()
		_ = os.Remove(dst)
		writeErr(w, http.StatusInternalServerError, "INTERNAL_ERROR", "保存文件失败")
		return
	}
	written := int64(len(head))
	copied, copyErr := io.Copy(out, io.LimitReader(file, kind.maxBytes-written+1))
	written += copied
	closeErr := out.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(dst)
		writeErr(w, http.StatusInternalServerError, "INTERNAL_ERROR", "保存文件失败")
		return
	}
	if written > kind.maxBytes {
		_ = os.Remove(dst)
		writeErr(w, http.StatusRequestEntityTooLarge, "VALIDATION_ERROR", "文件太大，超出该类型上限")
		return
	}

	rel := "/media/" + roomID + "/" + name
	writeData(w, http.StatusCreated, map[string]any{
		"mediaUrl":    a.absoluteMediaURL(r, rel),
		"mediaPath":   rel,
		"messageType": kind.messageType,
		"size":        written,
		"contentType": kind.exts[ext],
	})
}

func kindFromMIME(mime string) string {
	switch {
	case strings.HasPrefix(mime, "image/"):
		return "image"
	case strings.HasPrefix(mime, "video/"):
		return "video"
	case strings.HasPrefix(mime, "audio/"):
		return "audio"
	}
	return ""
}

// mediaExt 先信任扩展名（webm/m4a 这类容器用嗅探分不清音视频），
// 扩展名不认识时再按嗅探结果挑一个同类扩展名。
func mediaExt(kind mediaKind, filename, sniffed string) string {
	ext := strings.ToLower(path.Ext(filename))
	if _, ok := kind.exts[ext]; ok {
		return ext
	}
	for e, mime := range kind.exts {
		if mime == sniffed {
			return e
		}
	}
	switch sniffed {
	case "image/jpeg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "video/mp4":
		return ".mp4"
	case "video/quicktime":
		return ".mov"
	case "video/webm":
		return ".webm"
	case "audio/mpeg":
		return ".mp3"
	case "audio/wav":
		return ".wav"
	case "audio/ogg":
		return ".ogg"
	case "audio/mp4":
		return ".m4a"
	}
	return ""
}

// ---------- 静态下发 ----------

func (a *API) handleServeMedia(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/media/")
	parts := strings.SplitN(rest, "/", 2)
	if len(parts) != 2 || !mediaRoomRe.MatchString(parts[0]) || !mediaFileRe.MatchString(parts[1]) {
		http.NotFound(w, r)
		return
	}
	roomID, name := parts[0], parts[1]
	ext := strings.ToLower(path.Ext(name))
	mime := ""
	for _, kind := range mediaKinds {
		if v, ok := kind.exts[ext]; ok {
			mime = v
			break
		}
	}
	if mime == "" {
		http.NotFound(w, r)
		return
	}
	full := filepath.Join(a.Cfg.MediaDir, roomID, name)
	if info, err := os.Stat(full); err != nil || info.IsDir() {
		http.NotFound(w, r)
		return
	}

	w.Header().Set("Content-Type", mime)
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("Content-Disposition", "inline")
	// ServeFile 负责 Range / HEAD / Last-Modified，视频拖动进度条靠它
	http.ServeFile(w, r, full)
}

// ---------- 工具 ----------

// validMediaRef 校验发消息时带的 mediaUrl 确实属于本房间，且文件真的在盘上。
func (a *API) validMediaRef(roomID, mediaURL string) bool {
	_, ok := a.normalizeMediaRef(roomID, mediaURL)
	return ok
}

// normalizeMediaRef 把客户端传来的绝对/相对地址统一成库里的站内相对路径。
func (a *API) normalizeMediaRef(roomID, mediaURL string) (string, bool) {
	rel := mediaURL
	if idx := strings.Index(rel, "/media/"); idx >= 0 {
		rel = rel[idx:]
	}
	if i := strings.IndexAny(rel, "?#"); i >= 0 {
		rel = rel[:i]
	}
	parts := strings.SplitN(strings.TrimPrefix(rel, "/media/"), "/", 2)
	if len(parts) != 2 || parts[0] != roomID || !mediaFileRe.MatchString(parts[1]) {
		return "", false
	}
	info, err := os.Stat(filepath.Join(a.Cfg.MediaDir, roomID, parts[1]))
	if err != nil || info.IsDir() {
		return "", false
	}
	return "/media/" + roomID + "/" + parts[1], true
}

// absoluteMediaURL 把库里的站内相对路径拼成绝对地址。
// 优先用 Caddy 传来的 X-Forwarded-Proto，其次看是否直接 TLS。
func (a *API) absoluteMediaURL(r *http.Request, rel string) string {
	if rel == "" {
		return ""
	}
	if strings.HasPrefix(rel, "http://") || strings.HasPrefix(rel, "https://") {
		return rel
	}
	scheme := "http"
	if r != nil {
		if proto := r.Header.Get("X-Forwarded-Proto"); proto != "" {
			scheme = strings.Split(proto, ",")[0]
		} else if r.TLS != nil {
			scheme = "https"
		}
	} else if strings.HasPrefix(a.Cfg.BaseURL, "https://") {
		scheme = "https"
	}
	host := ""
	if r != nil {
		host = r.Host
	}
	if host == "" {
		host = strings.TrimPrefix(strings.TrimPrefix(a.Cfg.BaseURL, "https://"), "http://")
	}
	if host == "" {
		return rel
	}
	return scheme + "://" + host + rel
}
