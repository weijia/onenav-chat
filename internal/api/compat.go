package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/weijia/onenav-chat/internal/store"
)

// PostgREST 兼容层：让现成的 python 导出脚本（home_cloud/scripts/download_chat_media.py）
// 只改 SUPABASE_URL 就能从这台自建 Go 服务拉数据。
//
// 脚本实际用到两个接口：
//
//	POST /rest/v1/rpc/join_room_by_code   {"p_code": "<邀请码>"} → [{"id":..., "name":...}]
//	GET  /rest/v1/messages?chat_room_id=eq.<id>&select=...&order=created_at.desc
//	          &limit=1000&deleted_at=is.null[&created_at=gte.X | lt.Y][&and=(created_at.gte.X,created_at.lt.Y)]
//
// 只需要实现这几个参数；其余 PostgREST 语法一律忽略或按默认处理。

func (a *API) compatAllowed(r *http.Request) bool {
	if a.Cfg.ExportToken == "" {
		return true
	}
	if r.Header.Get("apikey") == a.Cfg.ExportToken {
		return true
	}
	authz := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(authz, "Bearer ") && strings.TrimSpace(strings.TrimPrefix(authz, "Bearer ")) == a.Cfg.ExportToken {
		return true
	}
	return false
}

func writePostgrestJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// ---------- POST /rest/v1/rpc/join_room_by_code ----------

func (a *API) handleCompatJoinRoom(w http.ResponseWriter, r *http.Request) {
	if !a.compatAllowed(r) {
		writePostgrestJSON(w, http.StatusUnauthorized, map[string]any{"message": "apikey 无效"})
		return
	}
	if !a.compatLimiter.Allow("compat|" + clientIP(r)) {
		writePostgrestJSON(w, http.StatusTooManyRequests, map[string]any{"message": "请求过于频繁"})
		return
	}

	var body map[string]any
	r.Body = http.MaxBytesReader(w, r.Body, 1<<12)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writePostgrestJSON(w, http.StatusBadRequest, map[string]any{"message": "请求体不是合法 JSON"})
		return
	}
	code, _ := body["p_code"].(string)
	if strings.TrimSpace(code) == "" {
		if raw, ok := body["p_invite_code"].(string); ok {
			code = raw
		}
	}
	code = strings.TrimSpace(code)
	if code == "" {
		writePostgrestJSON(w, http.StatusBadRequest, map[string]any{"message": "缺少 p_code"})
		return
	}

	room, err := a.Store.FindRoomByInvite(r.Context(), code)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// Supabase 的 rpc 在 curl 里表现为 200 + 空数组；脚本据此报「邀请码无效」
			writePostgrestJSON(w, http.StatusOK, []any{})
			return
		}
		writePostgrestJSON(w, http.StatusInternalServerError, map[string]any{"message": "查询房间失败"})
		return
	}
	if !room.IsActive {
		writePostgrestJSON(w, http.StatusOK, []any{})
		return
	}
	writePostgrestJSON(w, http.StatusOK, []map[string]any{{"id": room.ID, "name": room.Name}})
}

// ---------- GET /rest/v1/messages ----------

func (a *API) handleCompatMessages(w http.ResponseWriter, r *http.Request) {
	if !a.compatAllowed(r) {
		writePostgrestJSON(w, http.StatusUnauthorized, map[string]any{"message": "apikey 无效"})
		return
	}
	if !a.compatLimiter.Allow("compat|" + clientIP(r)) {
		writePostgrestJSON(w, http.StatusTooManyRequests, map[string]any{"message": "请求过于频繁"})
		return
	}

	q := r.URL.Query()
	roomFilter := q.Get("chat_room_id")
	roomID := strings.TrimPrefix(roomFilter, "eq.")
	if !strings.HasPrefix(roomFilter, "eq.") || roomID == "" {
		writePostgrestJSON(w, http.StatusBadRequest, map[string]any{"message": "缺少 chat_room_id=eq.<id>"})
		return
	}

	limit := 1000
	if raw := q.Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			limit = clamp(n, 1, 2000)
		}
	}

	// 时间条件：created_at=gte.X / lt.Y，或 and=(created_at.gte.X,created_at.lt.Y)
	var from, to *time.Time
	if raw := q.Get("created_at"); raw != "" {
		applyTimeFilter("created_at."+raw, &from, &to)
	} else if raw := q.Get("and"); raw != "" {
		for _, part := range strings.Split(strings.Trim(raw, "()"), ",") {
			applyTimeFilter(strings.TrimSpace(part), &from, &to)
		}
	}
	if to == nil && from == nil {
		// 也接受分页脚本可能用的 before 参数
		if raw := q.Get("before"); raw != "" {
			applyTimeFilter("created_at.lt."+raw, &from, &to)
		}
	}

	// order 只支持 created_at.desc（脚本固定用倒序 + lt 翻页），其它按倒序处理
	msgs, err := a.Store.ListMessagesDescBefore(r.Context(), roomID, to, limit)
	if err != nil {
		writePostgrestJSON(w, http.StatusInternalServerError, map[string]any{"message": "查询消息失败"})
		return
	}

	rows := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		if from != nil && m.CreatedAt.Before(*from) {
			continue
		}
		var sender any
		if m.SenderID != "" {
			var userID any
			if m.SenderKind == "user" {
				userID = m.SenderID
			} else {
				userID = nil
			}
			sender = map[string]any{
				"user_id":    userID,
				"guest_name": m.SenderName,
			}
		}
		var mediaURL any
		if m.MediaURL != "" {
			mediaURL = a.absoluteMediaURL(r, m.MediaURL)
		} else {
			mediaURL = nil
		}
		rows = append(rows, map[string]any{
			"id":           m.ID,
			"content":      m.Content,
			"message_type": m.MessageType,
			"media_url":    mediaURL,
			"created_at":   store.FormatTimeRFC(m.CreatedAt),
			"deleted_at":   nil,
			"sender_id":    m.SenderID,
			"sender":       sender,
		})
	}
	writePostgrestJSON(w, http.StatusOK, rows)
}

// applyTimeFilter 解析 PostgREST 的列过滤写法，如 created_at=gte.2026-12-19T01:00:00Z
// 以及 and=(...) 里的 created_at.gte.X / created_at.lt.Y。
func applyTimeFilter(raw string, from, to **time.Time) {
	s := strings.TrimSpace(raw)
	col := "created_at."
	if !strings.HasPrefix(s, col) {
		return
	}
	s = strings.TrimPrefix(s, col)
	sep := strings.Index(s, ".")
	if sep <= 0 {
		return
	}
	op, value := s[:sep], s[sep+1:]
	if i := strings.Index(value, ","); i >= 0 {
		value = value[:i]
	}
	t, err := parseCompatTime(value)
	if err != nil {
		return
	}
	switch op {
	case "gte", "gt":
		*from = t
	case "lt", "lte":
		*to = t
	}
}

func parseCompatTime(raw string) (*time.Time, error) {
	s := strings.TrimSpace(raw)
	// PostgREST 里空格会被还原；顺便兼容 "+00:00" 被编码成 "+" 的情况
	s = strings.ReplaceAll(s, " ", "+")
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, store.TimeLayout, "2006-01-02T15:04:05.000Z"} {
		if t, err := time.Parse(layout, s); err == nil {
			u := t.UTC()
			return &u, nil
		}
	}
	return nil, errors.New("invalid time")
}
