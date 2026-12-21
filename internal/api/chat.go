package api

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/weijia/onenav-chat/internal/auth"
	"github.com/weijia/onenav-chat/internal/store"
)

var errInvalidCursor = errors.New("api: invalid cursor")

// ---------- JSON 形状 ----------

type senderJSON struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"`
}

type messageJSON struct {
	ID          string     `json:"id"`
	RoomID      string     `json:"roomId"`
	Sender      senderJSON `json:"sender"`
	Content     string     `json:"content"`
	MessageType string     `json:"messageType"`
	MediaURL    *string    `json:"mediaUrl"`
	CreatedAt   string     `json:"createdAt"`
}

type roomJSON struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	InviteCode    string `json:"inviteCode,omitempty"`
	CreatedAt     string `json:"createdAt"`
	LastMessageAt string `json:"lastMessageAt,omitempty"`
	IsActive      bool   `json:"isActive"`
	Status        string `json:"status"`
}

func toMessageJSON(r *http.Request, a *API, m store.Message) messageJSON {
	var media *string
	if m.MediaURL != "" {
		u := a.absoluteMediaURL(r, m.MediaURL)
		media = &u
	}
	return messageJSON{
		ID:          m.ID,
		RoomID:      m.RoomID,
		Sender:      senderJSON{ID: m.SenderID, Name: m.SenderName, Kind: m.SenderKind},
		Content:     m.Content,
		MessageType: m.MessageType,
		MediaURL:    media,
		CreatedAt:   store.FormatTime(m.CreatedAt),
	}
}

func toRoomJSON(r store.Room) roomJSON {
	out := roomJSON{
		ID:        r.ID,
		Name:      r.Name,
		CreatedAt: store.FormatTime(r.CreatedAt),
		IsActive:  r.IsActive,
		Status:    r.Status,
	}
	if r.LastMessageAt.IsZero() == false {
		out.LastMessageAt = store.FormatTime(r.LastMessageAt)
	}
	return out
}

// ---------- /api/v1/me ----------

func (a *API) handleMe(w http.ResponseWriter, r *http.Request, claims auth.Claims) {
	if claims.Kind == "guest" {
		writeData(w, http.StatusOK, map[string]any{
			"kind":          "guest",
			"visitorId":     claims.Sub,
			"roomId":        claims.RoomID,
			"participantId": claims.ParticipantID,
			"nickname":      claims.Nickname,
		})
		return
	}
	user, err := a.Store.FindUserByID(r.Context(), claims.Sub)
	if err != nil {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "用户不存在")
		return
	}
	writeData(w, http.StatusOK, map[string]any{
		"kind":     "user",
		"id":       user.ID,
		"username": user.Username,
		"role":     user.Role,
		"isAdmin":  user.IsAdmin(),
	})
}

// ---------- /api/v1/rooms ----------

// handleCreateRoomPublic 匿名创建房间：不需要登录，只要一个房间名。
// 返回房间信息（含随机邀请码），创建者与任何人随后都能凭邀请码以访客身份进房。
// 用 IP 限流，防止被刷房。
func (a *API) handleCreateRoomPublic(w http.ResponseWriter, r *http.Request) {
	if !a.limiter.Allow("create-room|" + clientIP(r)) {
		writeErr(w, http.StatusTooManyRequests, "RATE_LIMIT_EXCEEDED", "创建太频繁，请稍后再试")
		return
	}

	var req struct {
		Name string `json:"name"`
	}
	body := http.MaxBytesReader(w, r.Body, 1<<12)
	if err := json.NewDecoder(body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "VALIDATION_ERROR", "请求体不是合法 JSON")
		return
	}

	name := strings.TrimSpace(req.Name)
	if runes := []rune(name); len(runes) == 0 || len(runes) > 40 {
		writeErr(w, http.StatusBadRequest, "VALIDATION_ERROR", "房间名长度需在 1-40 字之间")
		return
	}

	for attempt := 0; attempt < 6; attempt++ {
		room := store.Room{
			ID:         store.NewID(),
			Name:       name,
			InviteCode: newInviteCode(),
			IsActive:   true,
			Status:     "active",
			CreatedAt:  time.Now().UTC(),
		}
		err := a.Store.CreateRoom(r.Context(), room)
		if err == nil {
			out := toRoomJSON(room)
			out.InviteCode = room.InviteCode
			writeData(w, http.StatusCreated, out)
			return
		}
		if !isUniqueViolation(err) {
			writeErr(w, http.StatusInternalServerError, "INTERNAL_ERROR", "创建房间失败")
			return
		}
	}
	writeErr(w, http.StatusInternalServerError, "INTERNAL_ERROR", "创建房间失败，请重试")
}

var inviteCodeCharset = []byte("abcdefghijkmnpqrstuvwxyz23456789") // 去掉易混的 0/o/1/l

func newInviteCode() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		panic("api: crypto/rand 不可用: " + err.Error())
	}
	for i := range buf {
		buf[i] = inviteCodeCharset[int(buf[i])%len(inviteCodeCharset)]
	}
	return string(buf)
}

func isUniqueViolation(err error) bool {
	return err != nil && strings.Contains(strings.ToUpper(err.Error()), "UNIQUE")
}

func (a *API) handleListRooms(w http.ResponseWriter, r *http.Request, claims auth.Claims) {
	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			limit = clamp(n, 1, 500)
		}
	}

	if claims.Kind == "guest" {
		room, err := a.Store.FindRoom(r.Context(), claims.RoomID)
		if err != nil || !room.IsActive {
			writeData(w, http.StatusOK, []roomJSON{})
			return
		}
		item := toRoomJSON(room)
		item.InviteCode = room.InviteCode
		writeData(w, http.StatusOK, []roomJSON{item})
		return
	}

	// 管理员看全部房间（含已下线，方便恢复），普通用户只看自己参与过的
	if a.isAdmin(r, claims) {
		rooms, err := a.Store.ListAllRooms(r.Context(), limit, true)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "INTERNAL_ERROR", "查询房间失败")
			return
		}
		out := make([]roomJSON, 0, len(rooms))
		for _, room := range rooms {
			item := toRoomJSON(room)
			item.InviteCode = room.InviteCode
			out = append(out, item)
		}
		writeData(w, http.StatusOK, out)
		return
	}

	rooms, err := a.Store.ListRoomsForUser(r.Context(), claims.Sub, limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "INTERNAL_ERROR", "查询房间失败")
		return
	}
	out := make([]roomJSON, 0, len(rooms))
	for _, room := range rooms {
		item := toRoomJSON(room)
		item.InviteCode = room.InviteCode
		out = append(out, item)
	}
	writeData(w, http.StatusOK, out)
}

// ---------- /api/v1/rooms/{roomId}/messages ----------

func (a *API) handleListMessages(w http.ResponseWriter, r *http.Request, claims auth.Claims) {
	roomID := r.PathValue("roomId")
	if _, ok := a.memberParticipant(r, claims, roomID); !ok && !a.isAdmin(r, claims) {
		writeErr(w, http.StatusForbidden, "NOT_ROOM_MEMBER", "你不在这个房间里")
		return
	}
	if !claims.HasScope("chat.read") {
		writeErr(w, http.StatusForbidden, "INSUFFICIENT_SCOPE", "缺少 chat.read")
		return
	}

	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			limit = clamp(n, 1, 100)
		}
	}

	q := store.MessageQuery{RoomID: roomID, Limit: limit}
	if raw := r.URL.Query().Get("after"); raw != "" {
		cur, err := decodeCursor(raw)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "INVALID_REQUEST", "after 游标格式错误")
			return
		}
		q.After = cur
	}

	msgs, hasMore, err := a.Store.ListMessages(r.Context(), q)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "INTERNAL_ERROR", "查询消息失败")
		return
	}
	out := make([]messageJSON, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, toMessageJSON(r, a, m))
	}
	var next string
	if len(msgs) > 0 {
		next = encodeCursor(msgs[len(msgs)-1])
	}
	writeData(w, http.StatusOK, map[string]any{
		"messages":   out,
		"nextCursor": next,
		"hasMore":    hasMore,
	})
}

func (a *API) handlePostMessage(w http.ResponseWriter, r *http.Request, claims auth.Claims) {
	roomID := r.PathValue("roomId")
	// 管理员能在任意房间发言（缺参与者记录时自动补一条）
	p, ok := a.roomParticipant(r, claims, roomID)
	if !ok {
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

	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var body struct {
		Content     string `json:"content"`
		MessageType string `json:"messageType"`
		Type        string `json:"message_type"`
		MediaURL    string `json:"mediaUrl"`
		MediaURLAlt string `json:"media_url"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "INVALID_REQUEST", "请求体不是合法 JSON")
		return
	}
	kind := body.MessageType
	if kind == "" {
		kind = body.Type
	}
	if kind == "" {
		kind = "text"
	}
	if kind != "text" && kind != "image" && kind != "video" && kind != "audio" {
		writeErr(w, http.StatusBadRequest, "VALIDATION_ERROR", "messageType 只能是 text / image / video / audio")
		return
	}
	content := strings.TrimSpace(body.Content)
	mediaURL := strings.TrimSpace(body.MediaURL)
	if mediaURL == "" {
		mediaURL = strings.TrimSpace(body.MediaURLAlt)
	}
	if kind == "text" {
		if content == "" || len([]rune(content)) > 4000 {
			writeErr(w, http.StatusBadRequest, "VALIDATION_ERROR", "消息内容需为 1–4000 字符")
			return
		}
	} else {
		if mediaURL == "" {
			writeErr(w, http.StatusBadRequest, "VALIDATION_ERROR", "媒体消息必须带 mediaUrl（先调 POST /api/v1/rooms/{id}/media 上传）")
			return
		}
		if !a.validMediaRef(roomID, mediaURL) {
			writeErr(w, http.StatusBadRequest, "VALIDATION_ERROR", "mediaUrl 不属于这个房间，或文件不存在")
			return
		}
		mediaURL, _ = a.normalizeMediaRef(roomID, mediaURL)
		if len([]rune(content)) > 2000 {
			writeErr(w, http.StatusBadRequest, "VALIDATION_ERROR", "图片/视频说明最多 2000 字")
			return
		}
	}

	msg, err := a.Store.InsertMessageWithMedia(r.Context(), roomID, p.ID, content, kind, mediaURL, time.Now())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "INTERNAL_ERROR", "写入消息失败")
		return
	}
	writeData(w, http.StatusOK, toMessageJSON(r, a, msg))
}

// ensureRoomActive 确认房间存在且启用；不存在时直接写 404。
func (a *API) ensureRoomActive(w http.ResponseWriter, r *http.Request, roomID string) bool {
	room, err := a.Store.FindRoom(r.Context(), roomID)
	if err != nil || !room.IsActive {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "房间不存在")
		return false
	}
	return true
}

// ---------- 撤回 ----------

func (a *API) handleDeleteMessage(w http.ResponseWriter, r *http.Request, claims auth.Claims) {
	roomID := r.PathValue("roomId")
	messageID := r.PathValue("messageId")
	p, ok := a.roomParticipant(r, claims, roomID)
	if !ok {
		writeErr(w, http.StatusForbidden, "NOT_ROOM_MEMBER", "你不在这个房间里")
		return
	}
	msg, err := a.Store.FindMessage(r.Context(), messageID)
	if err != nil || msg.RoomID != roomID {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "消息不存在")
		return
	}
	if msg.SenderID != p.ID {
		writeErr(w, http.StatusForbidden, "NOT_ROOM_MEMBER", "只能撤回自己发的消息")
		return
	}
	if err := a.Store.SoftDeleteMessage(r.Context(), roomID, p.ID, messageID); err != nil {
		writeErr(w, http.StatusInternalServerError, "INTERNAL_ERROR", "撤回失败")
		return
	}
	writeData(w, http.StatusOK, map[string]any{"ok": true, "messageId": messageID})
}

// ---------- 删除 / 恢复房间 ----------

// canManageRoom 判断当前用户能否管理（删除/恢复）该房间：管理员，或房间创建者。
func (a *API) canManageRoom(r *http.Request, claims auth.Claims, room store.Room) (store.User, bool) {
	user, ok := a.currentUser(r, claims)
	if !ok {
		return store.User{}, false
	}
	if user.IsAdmin() {
		return user, true
	}
	if room.CreatorID != "" && room.CreatorID == user.ID {
		return user, true
	}
	return user, false
}

// handleDeleteRoom 删除房间。默认只下线（is_active=0，可恢复）；
// 带 ?purge=1 时物理删除，且只有管理员能做（消息/参与者随外键级联清空，媒体目录一并删掉）。
func (a *API) handleDeleteRoom(w http.ResponseWriter, r *http.Request, claims auth.Claims) {
	roomID := r.PathValue("roomId")
	room, err := a.Store.FindRoom(r.Context(), roomID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "房间不存在")
		return
	}
	user, ok := a.canManageRoom(r, claims, room)
	if !ok {
		writeErr(w, http.StatusForbidden, "NOT_ROOM_OWNER", "只有管理员或房间创建者能删除房间")
		return
	}
	purge := false
	if raw := r.URL.Query().Get("purge"); raw == "1" || strings.EqualFold(raw, "true") {
		purge = true
	}
	if purge && !user.IsAdmin() {
		writeErr(w, http.StatusForbidden, "INSUFFICIENT_SCOPE", "只有管理员能彻底删除房间")
		return
	}

	messages, _ := a.Store.CountRoomMessages(r.Context(), roomID)
	if err := a.Store.DeleteRoom(r.Context(), roomID, purge); err != nil {
		writeErr(w, http.StatusInternalServerError, "INTERNAL_ERROR", "删除房间失败")
		return
	}
	if purge && a.Cfg.MediaDir != "" {
		// 媒体按房间分目录落盘，整目录删掉即可
		_ = os.RemoveAll(filepath.Join(a.Cfg.MediaDir, roomID))
	}
	writeData(w, http.StatusOK, map[string]any{
		"ok":       true,
		"roomId":   roomID,
		"purged":   purge,
		"messages": messages,
	})
}

// handleRestoreRoom 把下线的房间重新启用。
func (a *API) handleRestoreRoom(w http.ResponseWriter, r *http.Request, claims auth.Claims) {
	roomID := r.PathValue("roomId")
	room, err := a.Store.FindRoom(r.Context(), roomID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "房间不存在")
		return
	}
	if _, ok := a.canManageRoom(r, claims, room); !ok {
		writeErr(w, http.StatusForbidden, "NOT_ROOM_OWNER", "只有管理员或房间创建者能恢复房间")
		return
	}
	if err := a.Store.RestoreRoom(r.Context(), roomID); err != nil {
		writeErr(w, http.StatusInternalServerError, "INTERNAL_ERROR", "恢复房间失败")
		return
	}
	room.IsActive = true
	writeData(w, http.StatusOK, toRoomJSON(room))
}

// ---------- 锁房 ----------

func (a *API) handleSetLock(locked bool) authHandler {
	return func(w http.ResponseWriter, r *http.Request, claims auth.Claims) {
		roomID := r.PathValue("roomId")
		if claims.Kind != "user" {
			writeErr(w, http.StatusForbidden, "INSUFFICIENT_SCOPE", "访客不能锁定房间")
			return
		}
		if _, ok := a.memberParticipant(r, claims, roomID); !ok && !a.isAdmin(r, claims) {
			writeErr(w, http.StatusForbidden, "NOT_ROOM_MEMBER", "你不在这个房间里")
			return
		}
		room, err := a.Store.FindRoom(r.Context(), roomID)
		if err != nil {
			writeErr(w, http.StatusNotFound, "NOT_FOUND", "房间不存在")
			return
		}
		status := "active"
		if locked {
			status = "locked"
		}
		if err := a.Store.SetRoomStatus(r.Context(), roomID, status); err != nil {
			writeErr(w, http.StatusInternalServerError, "INTERNAL_ERROR", "更新锁房状态失败")
			return
		}
		room.Status = status
		writeData(w, http.StatusOK, toRoomJSON(room))
	}
}

// ---------- 游标 ----------

func encodeCursor(m store.Message) string {
	return base64.RawURLEncoding.EncodeToString([]byte(store.FormatTime(m.CreatedAt) + "|" + m.ID))
}

func decodeCursor(raw string) (*store.Cursor, error) {
	decoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		// 兼容未编码的明文游标，便于手工调试
		decoded = []byte(raw)
	}
	parts := strings.SplitN(string(decoded), "|", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return nil, errInvalidCursor
	}
	if _, err := time.Parse(store.TimeLayout, parts[0]); err != nil {
		return nil, errInvalidCursor
	}
	return &store.Cursor{CreatedAt: parts[0], ID: parts[1]}, nil
}

func clamp(v, min, max int) int {
	if v < min {
		return min
	}
	if v > max {
		return max
	}
	return v
}
