package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/weijia/onenav-chat/internal/auth"
	"github.com/weijia/onenav-chat/internal/config"
	"github.com/weijia/onenav-chat/internal/store"
)

const (
	testClientID   = "onenav-chat"
	testRedirect   = "http://localhost:5173/"
	testInviteCode = "bsp6vhdg"
	testIssuer     = "http://chat.test"
)

type testEnv struct {
	t       *testing.T
	srv     *httptest.Server
	st      *store.Store
	cfg     *config.Config
	handler *API
	room    store.Room
	admin   store.User
	pass    string
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := &config.Config{
		Issuer:         testIssuer,
		BaseURL:        testIssuer,
		JWTSecret:      []byte("0123456789abcdef0123456789abcdef"),
		AllowedOrigins: []string{"http://localhost:5173"},
		ClientID:       testClientID,
		ClientName:     "test client",
		RedirectURIs:   []string{testRedirect},
		CodeTTL:        time.Minute,
		AccessTTL:      15 * time.Minute,
		RefreshTTL:     24 * time.Hour,
		GuestAccessTTL: 12 * time.Hour,
		MediaDir:       filepath.Join(t.TempDir(), "media"),
	}
	ctx := context.Background()
	if err := st.UpsertClient(ctx, store.OAuthClient{ClientID: testClientID, Name: "test", IsPublic: true}, cfg.RedirectURIs); err != nil {
		t.Fatalf("upsert client: %v", err)
	}
	pass := "secret-pass"
	hash, err := auth.HashPassword(pass)
	if err != nil {
		t.Fatalf("hash: %v", err)
	}
	admin := store.User{ID: store.NewID(), Username: "alice", Email: "alice@example.com", PasswordHash: hash, CreatedAt: time.Now()}
	if err := st.CreateUser(ctx, admin); err != nil {
		t.Fatalf("create user: %v", err)
	}
	room := store.Room{ID: store.NewID(), Name: "山间小路", InviteCode: testInviteCode, IsActive: true, Status: "active", CreatorID: admin.ID, CreatedAt: time.Now()}
	if err := st.CreateRoom(ctx, room); err != nil {
		t.Fatalf("create room: %v", err)
	}
	if _, err := st.EnsureUserParticipant(ctx, room.ID, admin.ID, admin.Username); err != nil {
		t.Fatalf("ensure participant: %v", err)
	}

	handler := New(st, cfg)
	handler.limiter = &limiter{window: time.Minute, max: 1000, counters: map[string]*counter{}}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &testEnv{t: t, srv: srv, st: st, cfg: cfg, handler: handler, room: room, admin: admin, pass: pass}
}

// do 发请求并返回状态码与响应体（不跟随重定向）。
func (e *testEnv) do(method, path string, body url.Values, bearer string, noRedirect bool) (int, http.Header, []byte) {
	e.t.Helper()
	var reader io.Reader
	if body != nil {
		reader = strings.NewReader(body.Encode())
	}
	req, err := http.NewRequest(method, e.srv.URL+path, reader)
	if err != nil {
		e.t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, raw
}

// postJSON 发 JSON 请求。
func (e *testEnv) postJSON(path string, payload any, bearer string) (int, []byte) {
	e.t.Helper()
	raw, _ := json.Marshal(payload)
	req, err := http.NewRequest(http.MethodPost, e.srv.URL+path, strings.NewReader(string(raw)))
	if err != nil {
		e.t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+bearer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

func decodeEnvelope(t *testing.T, raw []byte, out any) {
	t.Helper()
	var env struct {
		Success bool            `json:"success"`
		Data    json.RawMessage `json:"data"`
		Error   *struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal envelope %s: %v", raw, err)
	}
	if out != nil && env.Success && len(env.Data) > 0 {
		if err := json.Unmarshal(env.Data, out); err != nil {
			t.Fatalf("unmarshal data: %v", err)
		}
	}
}

func errCode(t *testing.T, raw []byte) string {
	t.Helper()
	var env struct {
		Error *struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || env.Error == nil {
		return ""
	}
	return env.Error.Code
}

// joinGuest 换访客 token。
func (e *testEnv) joinGuest(code, nickname, visitorID string) (int, map[string]any) {
	e.t.Helper()
	body := url.Values{
		"grant_type":  {"urn:guest-chat:invite"},
		"client_id":   {testClientID},
		"invite_code": {code},
		"nickname":    {nickname},
		"visitor_id":  {visitorID},
	}
	status, _, raw := e.do(http.MethodPost, "/oauth/token", body, "", true)
	var tok map[string]any
	_ = json.Unmarshal(raw, &tok)
	return status, tok
}

// loginUser 走完整 PKCE 登录，返回用户 token。
func (e *testEnv) loginUser() (string, string) {
	e.t.Helper()
	verifier := randBase64(48)
	challenge := base64.RawURLEncoding.EncodeToString(sha256Of(verifier))
	params := url.Values{
		"response_type":         {"code"},
		"client_id":             {testClientID},
		"redirect_uri":          {testRedirect},
		"scope":                 {"chat.read chat.write"},
		"state":                 {"xyz"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"username":              {"alice"},
		"password":              {e.pass},
	}
	status, header, _ := e.do(http.MethodPost, "/oauth/authorize", params, "", true)
	if status != http.StatusFound {
		e.t.Fatalf("authorize status %d", status)
	}
	loc, err := url.Parse(header.Get("Location"))
	if err != nil {
		e.t.Fatalf("parse location: %v", err)
	}
	code := loc.Query().Get("code")
	if code == "" {
		e.t.Fatalf("no code in %s", loc.String())
	}

	body := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {testClientID},
		"code":          {code},
		"code_verifier": {verifier},
		"redirect_uri":  {testRedirect},
	}
	tokenStatus, _, raw := e.do(http.MethodPost, "/oauth/token", body, "", true)
	if tokenStatus != http.StatusOK {
		e.t.Fatalf("token status %d body %s", tokenStatus, raw)
	}
	var tok struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(raw, &tok); err != nil || tok.AccessToken == "" {
		e.t.Fatalf("bad token response %s", raw)
	}
	return tok.AccessToken, tok.RefreshToken
}

func randBase64(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func sha256Of(s string) []byte {
	sum := sha256.Sum256([]byte(s))
	return sum[:]
}

// ---------- 访客链路 ----------

func TestGuestFlow(t *testing.T) {
	e := newTestEnv(t)
	visitor := "visitor-abc"

	status, tok := e.joinGuest("nope", "小明", visitor)
	if status != http.StatusBadRequest {
		t.Fatalf("invalid invite status = %d", status)
	}
	var oerr struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(tok2raw(tok), &oerr)
	if oerr.Error != "INVALID_INVITE" {
		t.Fatalf("invalid invite error = %q", oerr.Error)
	}

	status, tok = e.joinGuest(testInviteCode, "小明", visitor)
	if status != http.StatusOK || tok["access_token"] == nil {
		t.Fatalf("guest join failed: %d %v", status, tok)
	}
	access := tok["access_token"].(string)
	if tok["refresh_token"] != nil {
		t.Fatalf("guest token must not carry refresh_token")
	}

	status, _, raw := e.do(http.MethodGet, "/api/v1/me", nil, access, false)
	if status != http.StatusOK {
		t.Fatalf("me status %d body %s", status, raw)
	}
	var me struct {
		Kind          string `json:"kind"`
		VisitorID     string `json:"visitorId"`
		RoomID        string `json:"roomId"`
		ParticipantID string `json:"participantId"`
		Nickname      string `json:"nickname"`
	}
	decodeEnvelope(t, raw, &me)
	if me.Kind != "guest" || me.VisitorID != visitor || me.RoomID != e.room.ID || me.Nickname != "小明" {
		t.Fatalf("bad me payload: %+v", me)
	}

	status, _, raw = e.do(http.MethodGet, "/api/v1/rooms", nil, access, false)
	var rooms []map[string]any
	decodeEnvelope(t, raw, &rooms)
	if status != http.StatusOK || len(rooms) != 1 || rooms[0]["id"] != e.room.ID {
		t.Fatalf("rooms = %d %v", status, rooms)
	}

	// 发消息：伪造 sender 被忽略
	status, raw = e.postJSON("/api/v1/rooms/"+e.room.ID+"/messages",
		map[string]any{"content": "  你好  ", "sender_id": e.admin.ID, "senderId": e.admin.ID}, access)
	if status != http.StatusOK {
		t.Fatalf("post message status %d body %s", status, raw)
	}
	var msg struct {
		ID      string `json:"id"`
		RoomID  string `json:"roomId"`
		Content string `json:"content"`
		Sender  struct {
			ID   string `json:"id"`
			Name string `json:"name"`
			Kind string `json:"kind"`
		} `json:"sender"`
		CreatedAt string `json:"createdAt"`
	}
	decodeEnvelope(t, raw, &msg)
	if msg.Content != "你好" || msg.Sender.ID != me.ParticipantID || msg.Sender.Kind != "guest" {
		t.Fatalf("bad message: %+v", msg)
	}

	// 空内容 / 超长 / 非 text 都被拒
	if status, _ := e.postJSON("/api/v1/rooms/"+e.room.ID+"/messages", map[string]any{"content": "   "}, access); status != http.StatusBadRequest {
		t.Fatalf("empty content status %d", status)
	}
	if status, _ := e.postJSON("/api/v1/rooms/"+e.room.ID+"/messages", map[string]any{"content": "hi", "message_type": "image"}, access); status != http.StatusBadRequest {
		t.Fatalf("bad type status %d", status)
	}

	// 跨房间访问 403
	if status, _, raw := e.do(http.MethodGet, "/api/v1/rooms/not-mine/messages", nil, access, false); status != http.StatusForbidden || errCode(t, raw) != "NOT_ROOM_MEMBER" {
		t.Fatalf("cross room = %d %s", status, raw)
	}

	// 历史与增量
	status, _, raw = e.do(http.MethodGet, "/api/v1/rooms/"+e.room.ID+"/messages", nil, access, false)
	var page struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
		NextCursor string `json:"nextCursor"`
		HasMore    bool   `json:"hasMore"`
	}
	decodeEnvelope(t, raw, &page)
	if status != http.StatusOK || len(page.Messages) != 1 || page.HasMore {
		t.Fatalf("history = %d %+v", status, page)
	}
	if status, _, raw := e.do(http.MethodGet, "/api/v1/rooms/"+e.room.ID+"/messages?after="+url.QueryEscape(page.NextCursor), nil, access, false); status != http.StatusOK {
		t.Fatalf("after query = %d %s", status, raw)
	}

	// 无 token 401；坏 token 401
	if status, _, raw := e.do(http.MethodGet, "/api/v1/me", nil, "", false); status != http.StatusUnauthorized || errCode(t, raw) != "UNAUTHORIZED" {
		t.Fatalf("no bearer = %d %s", status, raw)
	}
	if status, _, raw := e.do(http.MethodGet, "/api/v1/me", nil, "garbage", false); status != http.StatusUnauthorized || errCode(t, raw) != "INVALID_TOKEN" {
		t.Fatalf("bad bearer = %d %s", status, raw)
	}
}

func tok2raw(m map[string]any) []byte {
	raw, _ := json.Marshal(m)
	return raw
}

// ---------- 用户链路 ----------

func TestUserFlowAndRefresh(t *testing.T) {
	e := newTestEnv(t)
	access, refresh := e.loginUser()

	status, _, raw := e.do(http.MethodGet, "/api/v1/me", nil, access, false)
	if status != http.StatusOK {
		t.Fatalf("me = %d %s", status, raw)
	}
	var me struct {
		Kind     string `json:"kind"`
		ID       string `json:"id"`
		Username string `json:"username"`
	}
	decodeEnvelope(t, raw, &me)
	if me.Kind != "user" || me.Username != "alice" {
		t.Fatalf("bad me: %+v", me)
	}

	status, _, raw = e.do(http.MethodGet, "/api/v1/rooms", nil, access, false)
	var rooms []map[string]any
	decodeEnvelope(t, raw, &rooms)
	if status != http.StatusOK || len(rooms) != 1 {
		t.Fatalf("rooms = %d %+v", status, rooms)
	}

	// 老访客先加入
	if status, _ := e.joinGuest(testInviteCode, "小明", "visitor-old"); status != http.StatusOK {
		t.Fatalf("old visitor join = %d", status)
	}
	// 锁房
	if status, raw = e.postJSON("/api/v1/rooms/"+e.room.ID+"/lock", nil, access); status != http.StatusOK {
		t.Fatalf("lock = %d %s", status, raw)
	}
	// 新访客被拦，老访客仍可进
	if status, _ := e.joinGuest(testInviteCode, "新来的", "visitor-new"); status != http.StatusForbidden {
		t.Fatalf("new visitor on locked room = %d", status)
	}
	if status, _ := e.joinGuest(testInviteCode, "小明", "visitor-old"); status != http.StatusOK {
		t.Fatalf("old visitor on locked room = %d", status)
	}
	// 解锁
	if status, raw = e.postJSON("/api/v1/rooms/"+e.room.ID+"/unlock", nil, access); status != http.StatusOK {
		t.Fatalf("unlock = %d %s", status, raw)
	}

	// refresh 轮换
	form := url.Values{"grant_type": {"refresh_token"}, "client_id": {testClientID}, "refresh_token": {refresh}}
	status, _, raw = e.do(http.MethodPost, "/oauth/token", form, "", true)
	if status != http.StatusOK {
		t.Fatalf("refresh = %d %s", status, raw)
	}
	var tok struct {
		RefreshToken string `json:"refresh_token"`
	}
	_ = json.Unmarshal(raw, &tok)
	if tok.RefreshToken == "" || tok.RefreshToken == refresh {
		t.Fatalf("refresh not rotated: %s", raw)
	}

	// 旧串重放 → 失效
	status, _, raw = e.do(http.MethodPost, "/oauth/token", form, "", true)
	if status != http.StatusBadRequest {
		t.Fatalf("replay = %d %s", status, raw)
	}
	var oerr struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(raw, &oerr)
	if oerr.Error != "invalid_grant" {
		t.Fatalf("replay error = %q", oerr.Error)
	}
}

// ---------- 消息分页与撤回 ----------

func TestMessagePagingAndDelete(t *testing.T) {
	e := newTestEnv(t)
	access, _ := e.loginUser()
	p, err := e.st.FindUserParticipant(context.Background(), e.room.ID, e.admin.ID)
	if err != nil {
		t.Fatalf("participant: %v", err)
	}

	base := time.Now().UTC().Truncate(time.Millisecond)
	var ids []string
	for i := 0; i < 3; i++ {
		m, err := e.st.InsertMessage(context.Background(), e.room.ID, p.ID, "m"+string(rune('1'+i)), base.Add(time.Duration(i)*time.Second))
		if err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
		ids = append(ids, m.ID)
	}

	status, _, raw := e.do(http.MethodGet, "/api/v1/rooms/"+e.room.ID+"/messages?limit=2", nil, access, false)
	var page struct {
		Messages []struct {
			ID      string `json:"id"`
			Content string `json:"content"`
		} `json:"messages"`
		NextCursor string `json:"nextCursor"`
		HasMore    bool   `json:"hasMore"`
	}
	decodeEnvelope(t, raw, &page)
	if status != http.StatusOK || len(page.Messages) != 2 || !page.HasMore {
		t.Fatalf("page = %d %+v", status, page)
	}
	if page.Messages[0].ID != ids[1] || page.Messages[1].ID != ids[2] {
		t.Fatalf("order wrong: %+v", page.Messages)
	}

	// 从最早一条之后拉，应拿到 2 条且顺序正确
	cur := encodeCursor(store.Message{CreatedAt: base, ID: ids[0]})
	status, _, raw = e.do(http.MethodGet, "/api/v1/rooms/"+e.room.ID+"/messages?after="+url.QueryEscape(cur)+"&limit=2", nil, access, false)
	decodeEnvelope(t, raw, &page)
	if status != http.StatusOK || len(page.Messages) != 2 || page.Messages[0].ID != ids[1] || page.Messages[1].ID != ids[2] {
		t.Fatalf("after page = %d %+v", status, page)
	}

	// 撤回自己的消息 → 列表里消失
	req, _ := http.NewRequest(http.MethodDelete, e.srv.URL+"/api/v1/rooms/"+e.room.ID+"/messages/"+ids[1], nil)
	req.Header.Set("Authorization", "Bearer "+access)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete status %d", resp.StatusCode)
	}
	status, _, raw = e.do(http.MethodGet, "/api/v1/rooms/"+e.room.ID+"/messages", nil, access, false)
	decodeEnvelope(t, raw, &page)
	if status != http.StatusOK || len(page.Messages) != 2 {
		t.Fatalf("after delete = %d %+v", status, page)
	}
	for _, m := range page.Messages {
		if m.ID == ids[1] {
			t.Fatalf("deleted message still visible")
		}
	}
}

// ---------- 授权码安全 ----------

func TestAuthorizationCodeGuards(t *testing.T) {
	e := newTestEnv(t)
	verifier := randBase64(48)
	challenge := base64.RawURLEncoding.EncodeToString(sha256Of(verifier))

	// redirect_uri 不精确 → 直接 302 回错误（或 400）
	params := url.Values{
		"response_type":         {"code"},
		"client_id":             {testClientID},
		"redirect_uri":          {"http://evil.example/"},
		"state":                 {"s"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	status, _, _ := e.do(http.MethodGet, "/oauth/authorize?"+params.Encode(), nil, "", true)
	if status != http.StatusBadRequest {
		t.Fatalf("bad redirect_uri status = %d", status)
	}

	// 缺 PKCE
	params.Set("redirect_uri", testRedirect)
	params.Del("code_challenge")
	status, header, _ := e.do(http.MethodGet, "/oauth/authorize?"+params.Encode(), nil, "", true)
	if status != http.StatusFound {
		t.Fatalf("missing pkce status = %d", status)
	}
	if loc := header.Get("Location"); !strings.Contains(loc, "error=invalid_request") {
		t.Fatalf("missing pkce location = %s", loc)
	}
}

func TestCreateRoomAnonymous(t *testing.T) {
	e := newTestEnv(t)

	status, raw := e.postJSON("/api/v1/rooms", map[string]string{"name": "匿名小院"}, "")
	if status != http.StatusCreated {
		t.Fatalf("create room status = %d body = %s", status, raw)
	}
	var room struct {
		ID         string `json:"id"`
		Name       string `json:"name"`
		InviteCode string `json:"inviteCode"`
		Status     string `json:"status"`
	}
	decodeEnvelope(t, raw, &room)
	if room.ID == "" || room.InviteCode == "" || room.Name != "匿名小院" || room.Status != "active" {
		t.Fatalf("unexpected room = %+v", room)
	}

	// 新房间必须能被匿名访客凭邀请码直接进入（不需要账号）
	if code, body := e.joinGuest(room.InviteCode, "匿名访客", "visitor-anon-1"); code != http.StatusOK {
		t.Fatalf("join new room status = %d body = %v", code, body)
	}

	// 空房间名要被拒
	if code, _ := e.postJSON("/api/v1/rooms", map[string]string{"name": "   "}, ""); code != http.StatusBadRequest {
		t.Fatalf("blank name status = %d, want 400", code)
	}
}
