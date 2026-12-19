package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// 1x1 透明 PNG，用来验证上传链路
const tinyPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg=="

func (e *testEnv) uploadMedia(token, roomID, kind, filename string, content []byte) (int, map[string]any) {
	e.t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		e.t.Fatalf("create form file: %v", err)
	}
	if _, err := fw.Write(content); err != nil {
		e.t.Fatalf("write form file: %v", err)
	}
	_ = mw.Close()

	req, err := http.NewRequest(http.MethodPost, e.srv.URL+"/api/v1/rooms/"+roomID+"/media?kind="+kind, &buf)
	if err != nil {
		e.t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatalf("upload: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	if data, ok := out["data"].(map[string]any); ok {
		return resp.StatusCode, data
	}
	return resp.StatusCode, out
}

func (e *testEnv) guestToken(nickname, visitorID string) (string, map[string]any) {
	e.t.Helper()
	status, tok := e.joinGuest(testInviteCode, nickname, visitorID)
	if status != http.StatusOK {
		e.t.Fatalf("guest join status=%d token=%v", status, tok)
	}
	token, _ := tok["access_token"].(string)
	return token, tok
}

func TestUploadAndSendImage(t *testing.T) {
	env := newTestEnv(t)
	token, _ := env.guestToken("小明", "visitor-image")

	png, err := base64.StdEncoding.DecodeString(tinyPNG)
	if err != nil {
		t.Fatalf("decode png: %v", err)
	}
	status, data := env.uploadMedia(token, env.room.ID, "image", "cat.png", png)
	if status != http.StatusCreated {
		t.Fatalf("upload status=%d data=%v", status, data)
	}
	mediaURL, _ := data["mediaUrl"].(string)
	if !strings.Contains(mediaURL, "/media/"+env.room.ID+"/") {
		t.Fatalf("unexpected mediaUrl: %q", mediaURL)
	}
	if data["messageType"] != "image" {
		t.Fatalf("messageType=%v", data["messageType"])
	}

	code, raw := env.postJSON("/api/v1/rooms/"+env.room.ID+"/messages", map[string]any{
		"content":     "看这张图",
		"messageType": "image",
		"mediaUrl":    mediaURL,
	}, token)
	if code != http.StatusOK {
		t.Fatalf("post media message status=%d body=%s", code, raw)
	}
	var msg messageJSON
	decodeEnvelope(t, raw, &msg)
	if msg.MessageType != "image" || msg.MediaURL == nil || !strings.Contains(*msg.MediaURL, "/media/") {
		t.Fatalf("bad message json: %+v", msg)
	}

	// 静态下发（不鉴权），Content-Type 必须正确，否则前端和脚本都拿不到正确扩展名
	req, _ := http.NewRequest(http.MethodGet, *msg.MediaURL, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("get media: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("media status=%d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "image/png") {
		t.Fatalf("content-type=%q", ct)
	}
}

func TestPostMediaRejectsForeignURL(t *testing.T) {
	env := newTestEnv(t)
	token, _ := env.guestToken("小红", "visitor-foreign")

	code, raw := env.postJSON("/api/v1/rooms/"+env.room.ID+"/messages", map[string]any{
		"messageType": "image",
		"mediaUrl":    "/media/other-room/evil.png",
	}, token)
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d body=%s", code, raw)
	}
}

func TestExportHTML(t *testing.T) {
	env := newTestEnv(t)
	token, _ := env.guestToken("小刚", "visitor-export")

	status, raw := env.postJSON("/api/v1/rooms/"+env.room.ID+"/messages", map[string]any{"content": "<导出>测试"}, token)
	if status != http.StatusOK {
		t.Fatalf("post status=%d body=%s", status, raw)
	}

	req, _ := http.NewRequest(http.MethodGet, env.srv.URL+"/api/v1/rooms/"+env.room.ID+"/export?format=html", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("export: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("export status=%d body=%s", resp.StatusCode, body)
	}
	text := string(body)
	if !strings.Contains(text, "<h1>聊天记录</h1>") || !strings.Contains(text, "&lt;导出&gt;测试") {
		t.Fatalf("export html missing expected pieces: %s", text[:min(len(text), 200)])
	}
	if cd := resp.Header.Get("Content-Disposition"); !strings.Contains(cd, "attachment") {
		t.Fatalf("content-disposition=%q", cd)
	}
}

func TestPostgrestCompat(t *testing.T) {
	env := newTestEnv(t)
	token, _ := env.guestToken("兼容", "visitor-compat")

	status, raw := env.postJSON("/api/v1/rooms/"+env.room.ID+"/messages", map[string]any{"content": "兼容层消息"}, token)
	if status != http.StatusOK {
		t.Fatalf("post status=%d body=%s", status, raw)
	}

	// 1) rpc join_room_by_code
	code, body := env.postJSON("/rest/v1/rpc/join_room_by_code", map[string]any{"p_code": testInviteCode}, "")
	if code != http.StatusOK {
		t.Fatalf("compat join status=%d body=%s", code, body)
	}
	var rooms []map[string]any
	if err := json.Unmarshal(body, &rooms); err != nil || len(rooms) != 1 {
		t.Fatalf("compat join body=%s err=%v", body, err)
	}
	if rooms[0]["id"] != env.room.ID {
		t.Fatalf("room id=%v want %s", rooms[0]["id"], env.room.ID)
	}

	// 2) /rest/v1/messages，按脚本的参数取值
	params := url.Values{
		"chat_room_id": {"eq." + env.room.ID},
		"select":       {"id,content,message_type,media_url,created_at,deleted_at,sender_id,sender:chat_participants!sender_id(user_id,guest_name)"},
		"order":        {"created_at.desc"},
		"limit":        {"1000"},
		"deleted_at":   {"is.null"},
	}
	resp, err := http.Get(env.srv.URL + "/rest/v1/messages?" + params.Encode())
	if err != nil {
		t.Fatalf("compat messages: %v", err)
	}
	defer resp.Body.Close()
	var rows []map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&rows)
	if resp.StatusCode != http.StatusOK || len(rows) == 0 {
		t.Fatalf("compat messages status=%d rows=%v", resp.StatusCode, rows)
	}
	row := rows[0]
	if row["message_type"] != "text" {
		t.Fatalf("message_type=%v", row["message_type"])
	}
	sender, _ := row["sender"].(map[string]any)
	if sender == nil || sender["guest_name"] == nil {
		t.Fatalf("sender=%v", row["sender"])
	}
	if _, ok := row["created_at"].(string); !ok {
		t.Fatalf("created_at=%v", row["created_at"])
	}
}

func TestCompatTimeFilterAndInviteMiss(t *testing.T) {
	env := newTestEnv(t)

	// 邀请码不存在：返回 200 + 空数组，脚本会据此报「邀请码无效」
	code, body := env.postJSON("/rest/v1/rpc/join_room_by_code", map[string]any{"p_code": "nope1234"}, "")
	if code != http.StatusOK || strings.TrimSpace(string(body)) != "[]" {
		t.Fatalf("compat join miss status=%d body=%s", code, body)
	}

	// 用 lt 过滤到很久以前，应当没有数据
	params := "chat_room_id=eq." + env.room.ID + "&deleted_at=is.null&limit=10&created_at=" + url.QueryEscape("lt.2020-01-01T00:00:00Z")
	resp, err := http.Get(env.srv.URL + "/rest/v1/messages?" + params)
	if err != nil {
		t.Fatalf("compat lt: %v", err)
	}
	defer resp.Body.Close()
	var rows []map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&rows)
	if len(rows) != 0 {
		t.Fatalf("expected empty rows, got %d", len(rows))
	}
}

func TestMediaStaticRejectsTraversal(t *testing.T) {
	env := newTestEnv(t)
	for _, p := range []string{"/media/../etc/passwd", "/media/" + env.room.ID + "/../x.png", "/media/" + env.room.ID + "/evil.exe"} {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		rec := httptest.NewRecorder()
		env.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound && rec.Code != http.StatusMovedPermanently {
			t.Fatalf("%s expected 404/301, got %d", p, rec.Code)
		}
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
