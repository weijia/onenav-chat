package api

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/weijia/onenav-chat/internal/auth"
	"github.com/weijia/onenav-chat/internal/store"
)

// newRoom 在测试库里造一个与现有用户无关的房间。
func (e *testEnv) newRoom(name, code string) store.Room {
	e.t.Helper()
	room := store.Room{ID: store.NewID(), Name: name, InviteCode: code, IsActive: true, Status: "active", CreatedAt: time.Now()}
	if err := e.st.CreateRoom(context.Background(), room); err != nil {
		e.t.Fatalf("create room: %v", err)
	}
	return room
}

// newUser 造一个普通用户并返回它的 access token。
func (e *testEnv) newUser(username string) string {
	e.t.Helper()
	hash, err := auth.HashPassword("pass-" + username)
	if err != nil {
		e.t.Fatalf("hash: %v", err)
	}
	ctx := context.Background()
	u := store.User{
		ID: store.NewID(), Username: username, Email: username + "@example.com",
		PasswordHash: hash, Role: store.RoleUser, CreatedAt: time.Now(),
	}
	if err := e.st.CreateUser(ctx, u); err != nil {
		e.t.Fatalf("create user: %v", err)
	}
	// 直接签一个 access token，省掉完整的 PKCE 流程
	tok := auth.Sign(auth.Claims{
		Iss: testIssuer, Sub: u.ID, Aud: testClientID, Scope: "chat.read chat.write", Kind: "user",
		Iat: time.Now().Unix(), Exp: time.Now().Add(time.Hour).Unix(),
	}, e.cfg.JWTSecret)
	return tok
}

func (e *testEnv) listRoomIDs(t *testing.T, token string) []string {
	t.Helper()
	status, _, raw := e.do(http.MethodGet, "/api/v1/rooms", nil, token, false)
	if status != http.StatusOK {
		t.Fatalf("list rooms status %d body %s", status, raw)
	}
	var rooms []map[string]any
	decodeEnvelope(t, raw, &rooms)
	ids := make([]string, 0, len(rooms))
	for _, room := range rooms {
		ids = append(ids, room["id"].(string))
	}
	return ids
}

func contains(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

// 普通用户只能看到自己参与过的房间，且不能进别人的房间。
func TestNormalUserSeesOwnRoomsOnly(t *testing.T) {
	e := newTestEnv(t)
	other := e.newRoom("别的房间", "other001")
	token := e.newUser("bob")

	ids := e.listRoomIDs(t, token)
	if contains(ids, e.room.ID) || contains(ids, other.ID) {
		t.Fatalf("bob 不应看到任何房间，实际 %v", ids)
	}

	status, raw := e.postJSON("/api/v1/rooms/"+other.ID+"/messages", map[string]any{"content": "hi"}, token)
	if status != http.StatusForbidden || errCode(t, raw) != "NOT_ROOM_MEMBER" {
		t.Fatalf("bob 发消息应 403 NOT_ROOM_MEMBER，实际 %d %s", status, raw)
	}
	status, _, raw = e.do(http.MethodGet, "/api/v1/rooms/"+other.ID+"/messages", nil, token, false)
	if status != http.StatusForbidden {
		t.Fatalf("bob 读消息应 403，实际 %d %s", status, raw)
	}
}

// 管理员能看到所有房间，并且能在自己没参与过的房间里发言。
func TestAdminSeesAllRoomsAndCanSpeak(t *testing.T) {
	e := newTestEnv(t)
	other := e.newRoom("机器人测试间", "botroom1")
	ctx := context.Background()

	token := e.newUser("rich")
	if err := e.st.SetUserRole(ctx, "rich", store.RoleAdmin); err != nil {
		t.Fatalf("set role: %v", err)
	}

	// /api/v1/me 要带上 admin 身份
	status, _, raw := e.do(http.MethodGet, "/api/v1/me", nil, token, false)
	if status != http.StatusOK {
		t.Fatalf("me status %d body %s", status, raw)
	}
	var me struct {
		Username string `json:"username"`
		Role     string `json:"role"`
		IsAdmin  bool   `json:"isAdmin"`
	}
	decodeEnvelope(t, raw, &me)
	if me.Username != "rich" || me.Role != store.RoleAdmin || !me.IsAdmin {
		t.Fatalf("bad me payload: %+v", me)
	}

	// 房间列表应包含两个房间（含从未参与的）
	ids := e.listRoomIDs(t, token)
	if !contains(ids, e.room.ID) || !contains(ids, other.ID) {
		t.Fatalf("admin 应看到全部房间，实际 %v", ids)
	}

	// 读非成员房间的消息
	status, _, raw = e.do(http.MethodGet, "/api/v1/rooms/"+other.ID+"/messages", nil, token, false)
	if status != http.StatusOK {
		t.Fatalf("admin 读消息应 200，实际 %d %s", status, raw)
	}

	// 发消息，并确认落库、参与者记录被自动补上
	status, raw = e.postJSON("/api/v1/rooms/"+other.ID+"/messages", map[string]any{"content": "我是管理员"}, token)
	if status != http.StatusOK {
		t.Fatalf("admin 发消息应 200，实际 %d %s", status, raw)
	}
	var posted struct {
		ID      string `json:"id"`
		Content string `json:"content"`
	}
	decodeEnvelope(t, raw, &posted)
	if posted.Content != "我是管理员" {
		t.Fatalf("bad posted message: %+v", posted)
	}
	user, err := e.st.FindUserByUsername(ctx, "rich")
	if err != nil {
		t.Fatalf("find user: %v", err)
	}
	if _, err := e.st.FindUserParticipant(ctx, other.ID, user.ID); err != nil {
		t.Fatalf("管理员发言后应自动补参与者记录: %v", err)
	}

	// 撤回自己刚发的消息也应放行
	status, _, raw = e.do(http.MethodDelete, "/api/v1/rooms/"+other.ID+"/messages/"+posted.ID, nil, token, false)
	if status != http.StatusOK {
		t.Fatalf("管理员撤回自己的消息应成功，实际 %d %s", status, raw)
	}
}

// 管理员在非成员房间也能锁房。
func TestAdminCanLockAnyRoom(t *testing.T) {
	e := newTestEnv(t)
	other := e.newRoom("锁房测试", "lockrm01")
	token := e.newUser("rich2")
	if err := e.st.SetUserRole(context.Background(), "rich2", store.RoleAdmin); err != nil {
		t.Fatalf("set role: %v", err)
	}
	status, raw := e.postJSON("/api/v1/rooms/"+other.ID+"/lock", map[string]any{}, token)
	if status != http.StatusOK {
		t.Fatalf("admin 锁房应 200，实际 %d %s", status, raw)
	}
}
