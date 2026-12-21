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

// 管理员删除房间：默认下线（列表里标记 isActive=false），可恢复；?purge=1 才物理删除。
func TestAdminDeleteAndRestoreRoom(t *testing.T) {
	e := newTestEnv(t)
	other := e.newRoom("待删房间", "delrm001")
	ctx := context.Background()
	token := e.newUser("rich3")
	if err := e.st.SetUserRole(ctx, "rich3", store.RoleAdmin); err != nil {
		t.Fatalf("set role: %v", err)
	}

	// 先发一条消息，确保彻底删除时级联清空
	status, raw := e.postJSON("/api/v1/rooms/"+other.ID+"/messages", map[string]any{"content": "留个记录"}, token)
	if status != http.StatusOK {
		t.Fatalf("准备消息失败 %d %s", status, raw)
	}

	// 软删除
	status, _, raw = e.do(http.MethodDelete, "/api/v1/rooms/"+other.ID, nil, token, false)
	if status != http.StatusOK {
		t.Fatalf("软删除应 200，实际 %d %s", status, raw)
	}
	room, err := e.st.FindRoom(ctx, other.ID)
	if err != nil {
		t.Fatalf("软删除后房间应仍在库里: %v", err)
	}
	if room.IsActive {
		t.Fatalf("软删除后 is_active 应为 false")
	}

	// 管理员列表仍能看到它，但标记为下线
	status, _, raw = e.do(http.MethodGet, "/api/v1/rooms", nil, token, false)
	if status != http.StatusOK {
		t.Fatalf("list status %d body %s", status, raw)
	}
	var rooms []map[string]any
	decodeEnvelope(t, raw, &rooms)
	var found bool
	for _, r := range rooms {
		if r["id"] == other.ID {
			found = true
			if r["isActive"] != false {
				t.Fatalf("下线房间在列表里应 isActive=false，实际 %v", r["isActive"])
			}
		}
	}
	if !found {
		t.Fatalf("管理员应仍能看到已下线房间")
	}

	// 恢复
	status, raw = e.postJSON("/api/v1/rooms/"+other.ID+"/restore", map[string]any{}, token)
	if status != http.StatusOK {
		t.Fatalf("恢复应 200，实际 %d %s", status, raw)
	}
	if room, err = e.st.FindRoom(ctx, other.ID); err != nil || !room.IsActive {
		t.Fatalf("恢复后应 is_active=true: %v %+v", err, room)
	}

	// 彻底删除
	status, _, raw = e.do(http.MethodDelete, "/api/v1/rooms/"+other.ID+"?purge=1", nil, token, false)
	if status != http.StatusOK {
		t.Fatalf("彻底删除应 200，实际 %d %s", status, raw)
	}
	if _, err := e.st.FindRoom(ctx, other.ID); err == nil {
		t.Fatalf("彻底删除后房间不应存在")
	}
	if n, err := e.st.CountRoomMessages(ctx, other.ID); err != nil || n != 0 {
		t.Fatalf("彻底删除后消息应清空，实际 n=%d err=%v", n, err)
	}
}

// 普通用户既不能删别人的房间，也不能彻底删除。
func TestNormalUserCannotDeleteRoom(t *testing.T) {
	e := newTestEnv(t)
	other := e.newRoom("别人的房间", "delrm002")
	bob := e.newUser("bob2")

	status, _, raw := e.do(http.MethodDelete, "/api/v1/rooms/"+other.ID, nil, bob, false)
	if status != http.StatusForbidden || errCode(t, raw) != "NOT_ROOM_OWNER" {
		t.Fatalf("bob 删房应 403 NOT_ROOM_OWNER，实际 %d %s", status, raw)
	}

	// 即使是创建者，也不能 purge
	creator := e.newUser("carol")
	room := store.Room{ID: store.NewID(), Name: "carol 的房间", InviteCode: "carol001", IsActive: true, Status: "active", CreatedAt: time.Now()}
	user, err := e.st.FindUserByUsername(context.Background(), "carol")
	if err != nil {
		t.Fatalf("find carol: %v", err)
	}
	room.CreatorID = user.ID
	if err := e.st.CreateRoom(context.Background(), room); err != nil {
		t.Fatalf("create room: %v", err)
	}
	status, _, raw = e.do(http.MethodDelete, "/api/v1/rooms/"+room.ID+"?purge=1", nil, creator, false)
	if status != http.StatusForbidden || errCode(t, raw) != "INSUFFICIENT_SCOPE" {
		t.Fatalf("创建者 purge 应 403 INSUFFICIENT_SCOPE，实际 %d %s", status, raw)
	}
	// 但软删除可以
	status, _, raw = e.do(http.MethodDelete, "/api/v1/rooms/"+room.ID, nil, creator, false)
	if status != http.StatusOK {
		t.Fatalf("创建者软删除自己房间应 200，实际 %d %s", status, raw)
	}
}
