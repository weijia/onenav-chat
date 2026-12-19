package api

import (
	"bytes"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/weijia/onenav-chat/internal/auth"
	"github.com/weijia/onenav-chat/internal/store"
)

// 导出聊天记录：结构与 guest-chat-platform 的 edge function `export-chat` 保持一致，
// 前端拿到的就是一个可直接保存/打印的单个 HTML 文件（图片、视频、语音都用绝对地址）。
//
// GET /api/v1/rooms/{roomId}/export?startTime=...&endTime=...&format=html|json

const exportMaxMessages = 20000

func (a *API) handleExportRoom(w http.ResponseWriter, r *http.Request, claims auth.Claims) {
	roomID := r.PathValue("roomId")
	if _, ok := a.memberParticipant(r, claims, roomID); !ok {
		writeErr(w, http.StatusForbidden, "NOT_ROOM_MEMBER", "你不在这个房间里")
		return
	}
	if !claims.HasScope("chat.read") {
		writeErr(w, http.StatusForbidden, "INSUFFICIENT_SCOPE", "缺少 chat.read")
		return
	}

	room, err := a.Store.FindRoom(r.Context(), roomID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "NOT_FOUND", "房间不存在")
		return
	}

	q := r.URL.Query()
	from, to, err := parseExportRange(q.Get("startTime"), q.Get("endTime"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "VALIDATION_ERROR", err.Error())
		return
	}

	msgs, err := a.Store.ListMessagesAscRange(r.Context(), roomID, from, to, exportMaxMessages)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "INTERNAL_ERROR", "查询消息失败")
		return
	}

	format := strings.ToLower(strings.TrimSpace(q.Get("format")))
	if format == "" {
		format = "html"
	}

	switch format {
	case "json":
		out := make([]map[string]any, 0, len(msgs))
		for _, m := range msgs {
			out = append(out, map[string]any{
				"id":          m.ID,
				"content":     m.Content,
				"messageType": m.MessageType,
				"mediaUrl":    a.absoluteMediaURL(r, m.MediaURL),
				"createdAt":   store.FormatTimeRFC(m.CreatedAt),
				"senderName":  m.SenderName,
				"senderKind":  m.SenderKind,
			})
		}
		writeData(w, http.StatusOK, map[string]any{
			"room":     map[string]any{"id": room.ID, "name": room.Name},
			"messages": out,
		})
	case "html":
		html := a.renderExportHTML(r, room.Name, msgs, from, to)
		name := fmt.Sprintf("chat-export-%s-%s.html", sanitizeFileName(room.Name), time.Now().Format("20060102"))
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, name))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(html))
	default:
		writeErr(w, http.StatusBadRequest, "VALIDATION_ERROR", "format 只能是 html / json")
	}
}

func parseExportRange(start, end string) (*time.Time, *time.Time, error) {
	parse := func(raw string) (*time.Time, error) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return nil, nil
		}
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339, store.TimeLayout, "2006-01-02T15:04:05.000Z"} {
			if t, err := time.Parse(layout, raw); err == nil {
				u := t.UTC()
				return &u, nil
			}
		}
		return nil, fmt.Errorf("时间格式错误：%s（需要 ISO8601，例如 2026-12-01T00:00:00Z）", raw)
	}
	from, err := parse(start)
	if err != nil {
		return nil, nil, err
	}
	to, err := parse(end)
	if err != nil {
		return nil, nil, err
	}
	if from != nil && to != nil && to.Before(*from) {
		return nil, nil, fmt.Errorf("endTime 需要晚于 startTime")
	}
	return from, to, nil
}

func (a *API) renderExportHTML(r *http.Request, roomName string, msgs []store.Message, from, to *time.Time) string {
	var body strings.Builder
	imageCount, videoCount, audioCount := 0, 0, 0
	for _, m := range msgs {
		timestamp := m.CreatedAt.In(displayLocation()).Format("2006-01-02 15:04:05")
		content := ""
		switch m.MessageType {
		case "image":
			imageCount++
			href := escapeHTML(a.absoluteMediaURL(r, m.MediaURL))
			content = fmt.Sprintf(`<img src="%s" alt="%s" class="media-image">`, href, escapeHTML(altOr(m.Content, "Image")))
			if m.Content != "" {
				content += fmt.Sprintf(`<p class="caption">%s</p>`, escapeHTML(m.Content))
			}
		case "video":
			videoCount++
			href := escapeHTML(a.absoluteMediaURL(r, m.MediaURL))
			content = fmt.Sprintf(`<video controls class="media-video"><source src="%s" type="%s"></video>`, href, mediaMIME(m.MediaURL))
			if m.Content != "" {
				content += fmt.Sprintf(`<p class="caption">%s</p>`, escapeHTML(m.Content))
			}
		case "audio":
			audioCount++
			href := escapeHTML(a.absoluteMediaURL(r, m.MediaURL))
			content = fmt.Sprintf(`<audio controls class="media-audio"><source src="%s" type="%s"></audio>`, href, mediaMIME(m.MediaURL))
			if m.Content != "" {
				content += fmt.Sprintf(`<p class="caption">%s</p>`, escapeHTML(m.Content))
			}
		default:
			content = fmt.Sprintf(`<p class="text">%s</p>`, escapeHTML(m.Content))
		}
		body.WriteString(fmt.Sprintf(`
        <div class="message">
          <div class="message-header">
            <span class="sender-name">%s</span>
            <span class="timestamp">%s</span>
          </div>
          <div class="message-content">
            %s
          </div>
        </div>`, escapeHTML(m.SenderName), timestamp, content))
	}

	rangeText := "全部"
	if from != nil || to != nil {
		rangeText = ""
		if from != nil {
			rangeText = from.In(displayLocation()).Format("2006-01-02 15:04") + " 起"
		}
		if to != nil {
			if rangeText != "" {
				rangeText += "，"
			}
			rangeText += to.In(displayLocation()).Format("2006-01-02 15:04") + " 止"
		}
	}
	now := time.Now().In(displayLocation()).Format("2006-01-02 15:04:05")
	if len(msgs) == 0 {
		body.WriteString(`<p style="text-align: center; color: #999;">没有聊天记录</p>`)
	}

	return fmt.Sprintf(`<!DOCTYPE html>
<html lang="zh-CN">
<head>
  <meta charset="UTF-8">
  <meta name="viewport" content="width=device-width, initial-scale=1.0">
  <title>聊天记录 - %s</title>
  <style>%s</style>
</head>
<body>
  <div class="container">
    <div class="header">
      <h1>聊天记录</h1>
      <p>%s</p>
      <p>时间范围：%s</p>
      <p>%s</p>
    </div>
    <div class="messages">
      %s
    </div>
    <div class="footer">
      <p>导出时间: %s</p>
      <p>聊天记录数: %d ｜ 图片: %d ｜ 视频: %d ｜ 语音: %d</p>
    </div>
  </div>
</body>
</html>`, escapeHTML(roomName), exportCSS, escapeHTML(roomName), escapeHTML(rangeText), now, body.String(), now, len(msgs), imageCount, videoCount, audioCount)
}

func altOr(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

func mediaMIME(rel string) string {
	idx := strings.LastIndex(rel, ".")
	if idx < 0 {
		return "application/octet-stream"
	}
	for _, kind := range mediaKinds {
		if mime, ok := kind.exts[strings.ToLower(rel[idx:])]; ok {
			return mime
		}
	}
	return "application/octet-stream"
}

func sanitizeFileName(name string) string {
	name = strings.TrimSpace(name)
	replacer := strings.NewReplacer("/", "_", "\\", "_", ":", "_", " ", "_", "\"", "_")
	name = replacer.Replace(name)
	if name == "" {
		return "room"
	}
	runes := []rune(name)
	if len(runes) > 40 {
		name = string(runes[:40])
	}
	return name
}

func displayLocation() *time.Location {
	if loc, err := time.LoadLocation("Asia/Shanghai"); err == nil {
		return loc
	}
	return time.UTC
}

func escapeHTML(text string) string {
	var b bytes.Buffer
	for _, r := range text {
		switch r {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '"':
			b.WriteString("&quot;")
		case '\'':
			b.WriteString("&#039;")
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// exportCSS 与 guest-chat-platform 的 export-chat 函数同款，保证两边导出观感一致。
const exportCSS = `
    * { margin: 0; padding: 0; box-sizing: border-box; }
    body { font-family: -apple-system, BlinkMacSystemFont, 'Segoe UI', Roboto, 'Helvetica Neue', Arial, sans-serif; background: #f5f5f5; padding: 20px; color: #333; }
    .container { max-width: 800px; margin: 0 auto; background: white; border-radius: 8px; box-shadow: 0 2px 8px rgba(0,0,0,0.1); overflow: hidden; }
    .header { background: linear-gradient(135deg, #667eea 0%, #764ba2 100%); color: white; padding: 30px 20px; text-align: center; }
    .header h1 { font-size: 28px; margin-bottom: 8px; }
    .header p { opacity: 0.9; font-size: 14px; }
    .messages { padding: 20px; }
    .message { margin-bottom: 20px; padding: 12px; background: #f9f9f9; border-left: 3px solid #667eea; border-radius: 4px; }
    .message-header { display: flex; justify-content: space-between; align-items: center; margin-bottom: 8px; font-size: 12px; }
    .sender-name { font-weight: 600; color: #333; }
    .timestamp { color: #999; }
    .message-content { margin-top: 8px; }
    .text { word-break: break-word; line-height: 1.5; white-space: pre-wrap; }
    .media-image { max-width: 100%; height: auto; border-radius: 4px; margin: 8px 0; display: block; }
    .media-video { max-width: 100%; height: auto; border-radius: 4px; margin: 8px 0; display: block; }
    .media-audio { width: 100%; margin: 8px 0; display: block; }
    .caption { font-size: 12px; color: #666; margin-top: 8px; font-style: italic; }
    .footer { background: #f5f5f5; padding: 20px; text-align: center; font-size: 12px; color: #999; border-top: 1px solid #e0e0e0; }
    @media (max-width: 600px) { body { padding: 10px; } .header { padding: 20px 15px; } .header h1 { font-size: 20px; } .messages { padding: 15px; } .message { padding: 10px; } }
`
