package api

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/weijia/onenav-chat/internal/auth"
	"github.com/weijia/onenav-chat/internal/store"
)

// ---------- 发现文档 ----------

func (a *API) handleWellKnown(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                a.Cfg.Issuer,
		"authorization_endpoint":                a.Cfg.BaseURL + "/oauth/authorize",
		"token_endpoint":                        a.Cfg.BaseURL + "/oauth/token",
		"userinfo_endpoint":                     a.Cfg.BaseURL + "/oauth/userinfo",
		"revocation_endpoint":                   a.Cfg.BaseURL + "/oauth/revoke",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token", "urn:guest-chat:invite"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none"},
		"scopes_supported":                      []string{"chat.read", "chat.write", "chat.guest"},
	})
}

// ---------- 授权码流程 ----------

type authorizeParams struct {
	ResponseType string
	ClientID     string
	RedirectURI  string
	Scope        string
	State        string
	Challenge    string
	Method       string
}

func readAuthorizeParams(v func(string) string) authorizeParams {
	return authorizeParams{
		ResponseType: v("response_type"),
		ClientID:     v("client_id"),
		RedirectURI:  v("redirect_uri"),
		Scope:        v("scope"),
		State:        v("state"),
		Challenge:    v("code_challenge"),
		Method:       v("code_challenge_method"),
	}
}

// validateAuthorize 校验 client 与 redirect_uri；返回客户端信息与错误。
func (a *API) validateAuthorize(r *http.Request, p authorizeParams) (store.OAuthClient, string, string, bool) {
	client, err := a.Store.GetClient(r.Context(), p.ClientID)
	if err != nil {
		return store.OAuthClient{}, "", "未知的 client_id", false
	}
	if !containsString(client.RedirectURIs, p.RedirectURI) {
		return client, "", "redirect_uri 与注册值不一致", false
	}
	if p.ResponseType != "code" {
		return client, "invalid_request", "response_type 必须为 code", false
	}
	if p.Challenge == "" || p.Method != "S256" {
		return client, "invalid_request", "缺少 PKCE（code_challenge + S256）", false
	}
	return client, "", "", true
}

func (a *API) handleAuthorizePage(w http.ResponseWriter, r *http.Request) {
	p := readAuthorizeParams(r.URL.Query().Get)
	client, errCode, errMsg, ok := a.validateAuthorize(r, p)
	if !ok {
		if errCode == "" {
			http.Error(w, errMsg, http.StatusBadRequest)
			return
		}
		redirectOAuthError(w, r, p.RedirectURI, errCode, errMsg, p.State)
		return
	}
	_ = client
	renderLoginPage(w, http.StatusOK, p, "")
}

func (a *API) handleAuthorizeSubmit(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "表单解析失败", http.StatusBadRequest)
		return
	}
	p := readAuthorizeParams(r.PostForm.Get)
	_, errCode, errMsg, ok := a.validateAuthorize(r, p)
	if !ok {
		if errCode == "" {
			http.Error(w, errMsg, http.StatusBadRequest)
			return
		}
		redirectOAuthError(w, r, p.RedirectURI, errCode, errMsg, p.State)
		return
	}

	login := strings.TrimSpace(r.PostForm.Get("username"))
	password := r.PostForm.Get("password")
	if login == "" || password == "" {
		renderLoginPage(w, http.StatusUnauthorized, p, "请填写邮箱（或用户名）与密码")
		return
	}

	user, err := a.Store.FindUserByEmail(r.Context(), login)
	if errors.Is(err, store.ErrNotFound) {
		user, err = a.Store.FindUserByUsername(r.Context(), login)
	}
	if err != nil || !auth.VerifyPassword(user.PasswordHash, password) {
		renderLoginPage(w, http.StatusUnauthorized, p, "账号或密码不正确")
		return
	}

	scope := p.Scope
	if strings.TrimSpace(scope) == "" {
		scope = "chat.read chat.write"
	}
	code := auth.RandomToken()
	if err := a.Store.InsertAuthCode(r.Context(), auth.HashToken(code), p.ClientID, p.RedirectURI,
		user.ID, scope, p.Challenge, time.Now().Add(a.Cfg.CodeTTL)); err != nil {
		renderLoginPage(w, http.StatusInternalServerError, p, "签发授权码失败")
		return
	}
	redirectWithCode(w, r, p.RedirectURI, code, p.State)
}

// ---------- token ----------

func (a *API) handleToken(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := r.ParseForm(); err != nil {
		oauthTokenError(w, http.StatusBadRequest, "invalid_request", "表单解析失败")
		return
	}
	grant := r.PostForm.Get("grant_type")
	clientID := r.PostForm.Get("client_id")
	if clientID == "" {
		oauthTokenError(w, http.StatusBadRequest, "invalid_request", "缺少 client_id")
		return
	}
	if _, err := a.Store.GetClient(r.Context(), clientID); err != nil {
		oauthTokenError(w, http.StatusBadRequest, "invalid_client", "client_id 未注册")
		return
	}
	if !a.limiter.Allow(tokenLimitKey(r, clientID)) {
		oauthTokenError(w, http.StatusTooManyRequests, "RATE_LIMIT_EXCEEDED", "请求过于频繁，请稍后再试")
		return
	}

	switch grant {
	case "authorization_code":
		a.grantAuthorizationCode(w, r, clientID)
	case "refresh_token":
		a.grantRefreshToken(w, r, clientID)
	case "urn:guest-chat:invite":
		a.grantGuest(w, r, clientID)
	default:
		oauthTokenError(w, http.StatusBadRequest, "unsupported_grant_type", "不支持的 grant_type")
	}
}

func (a *API) grantAuthorizationCode(w http.ResponseWriter, r *http.Request, clientID string) {
	code := r.PostForm.Get("code")
	verifier := r.PostForm.Get("code_verifier")
	redirectURI := r.PostForm.Get("redirect_uri")
	if code == "" || verifier == "" || redirectURI == "" {
		oauthTokenError(w, http.StatusBadRequest, "invalid_request", "缺少 code / code_verifier / redirect_uri")
		return
	}

	rec, err := a.Store.GetAuthCode(r.Context(), auth.HashToken(code))
	if err != nil {
		oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "授权码无效")
		return
	}
	if !rec.ConsumedAt.IsZero() {
		oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "授权码已被使用")
		return
	}
	if time.Now().After(rec.ExpiresAt) {
		oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "授权码已过期")
		return
	}
	if rec.ClientID != clientID || rec.RedirectURI != redirectURI {
		oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "授权码与 client_id / redirect_uri 不匹配")
		return
	}
	if err := auth.VerifyPKCE(verifier, rec.CodeChallenge); err != nil {
		oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "PKCE 校验失败")
		return
	}
	if err := a.Store.ConsumeAuthCode(r.Context(), rec.CodeHash); err != nil {
		oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "授权码已被使用")
		return
	}

	a.issueUserTokens(w, r, clientID, rec.Sub, rec.Scope)
}

func (a *API) grantRefreshToken(w http.ResponseWriter, r *http.Request, clientID string) {
	raw := r.PostForm.Get("refresh_token")
	if raw == "" {
		oauthTokenError(w, http.StatusBadRequest, "invalid_request", "缺少 refresh_token")
		return
	}
	rec, err := a.Store.GetRefresh(r.Context(), auth.HashToken(raw))
	if err != nil {
		oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "refresh_token 无效")
		return
	}
	if rec.ClientID != clientID {
		oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "refresh_token 与 client_id 不匹配")
		return
	}
	if !rec.RevokedAt.IsZero() {
		oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "refresh_token 已撤销")
		return
	}
	if time.Now().After(rec.ExpiresAt) {
		oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "refresh_token 已过期")
		return
	}
	if rec.RotatedTo != "" {
		// 旧串被再次使用 → 视为泄露，撤销该用户在该客户端下的全部刷新令牌
		_ = a.Store.RevokeAllForSub(r.Context(), rec.Sub, clientID)
		oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "refresh_token 已被轮换，全部会话已撤销")
		return
	}

	newRaw := auth.RandomToken()
	expires := time.Now().Add(a.Cfg.RefreshTTL)
	if err := a.Store.InsertRefresh(r.Context(), auth.HashToken(newRaw), clientID, rec.Sub, rec.Scope, expires); err != nil {
		oauthTokenError(w, http.StatusInternalServerError, "invalid_request", "写入刷新令牌失败")
		return
	}
	if err := a.Store.RotateRefresh(r.Context(), rec.TokenHash, auth.HashToken(newRaw)); err != nil {
		oauthTokenError(w, http.StatusInternalServerError, "invalid_request", "轮换刷新令牌失败")
		return
	}

	if _, err := a.Store.FindUserByID(r.Context(), rec.Sub); err != nil {
		oauthTokenError(w, http.StatusBadRequest, "invalid_grant", "用户不存在")
		return
	}
	access := auth.Sign(auth.Claims{
		Iss: a.Cfg.Issuer, Sub: rec.Sub, Aud: clientID, Scope: rec.Scope, Kind: "user",
		Iat: time.Now().Unix(), Exp: time.Now().Add(a.Cfg.AccessTTL).Unix(),
	}, a.Cfg.JWTSecret)
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  access,
		"token_type":    "Bearer",
		"expires_in":    int(a.Cfg.AccessTTL.Seconds()),
		"refresh_token": newRaw,
		"scope":         rec.Scope,
	})
}

func (a *API) issueUserTokens(w http.ResponseWriter, r *http.Request, clientID, sub, scope string) {
	refresh := auth.RandomToken()
	if err := a.Store.InsertRefresh(r.Context(), auth.HashToken(refresh), clientID, sub, scope,
		time.Now().Add(a.Cfg.RefreshTTL)); err != nil {
		oauthTokenError(w, http.StatusInternalServerError, "invalid_request", "写入刷新令牌失败")
		return
	}
	access := auth.Sign(auth.Claims{
		Iss: a.Cfg.Issuer, Sub: sub, Aud: clientID, Scope: scope, Kind: "user",
		Iat: time.Now().Unix(), Exp: time.Now().Add(a.Cfg.AccessTTL).Unix(),
	}, a.Cfg.JWTSecret)
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  access,
		"token_type":    "Bearer",
		"expires_in":    int(a.Cfg.AccessTTL.Seconds()),
		"refresh_token": refresh,
		"scope":         scope,
	})
}

// ---------- 访客换 token ----------

func (a *API) grantGuest(w http.ResponseWriter, r *http.Request, clientID string) {
	code := strings.TrimSpace(r.PostForm.Get("invite_code"))
	nickname := strings.TrimSpace(r.PostForm.Get("nickname"))
	visitorID := strings.TrimSpace(r.PostForm.Get("visitor_id"))

	if code == "" || visitorID == "" {
		oauthTokenError(w, http.StatusBadRequest, "INVALID_REQUEST", "缺少 invite_code 或 visitor_id")
		return
	}
	if nickname == "" || len([]rune(nickname)) > 50 {
		oauthTokenError(w, http.StatusBadRequest, "NICKNAME_INVALID", "昵称需为 1–50 字符")
		return
	}
	if strings.HasPrefix(nickname, "访客_") || strings.HasPrefix(nickname, "_") {
		oauthTokenError(w, http.StatusBadRequest, "NICKNAME_INVALID", "昵称不能以 访客_ 或 _ 开头")
		return
	}
	if !a.limiter.Allow(guestLimitKey(r, visitorID)) {
		oauthTokenError(w, http.StatusTooManyRequests, "RATE_LIMIT_EXCEEDED", "换 token 太频繁，请稍后再试")
		return
	}

	room, err := a.Store.FindRoomByInvite(r.Context(), code)
	if err != nil || !room.IsActive {
		oauthTokenError(w, http.StatusBadRequest, "INVALID_INVITE", "邀请码无效或房间已关闭")
		return
	}

	p, err := a.Store.FindGuestParticipant(r.Context(), room.ID, visitorID)
	if err != nil {
		if room.Status == "locked" {
			oauthTokenError(w, http.StatusForbidden, "ROOM_LOCKED", "房间已锁定，仅已加入过的访客可进入")
			return
		}
		p, err = a.Store.CreateGuestParticipant(r.Context(), room.ID, "访客_"+visitorID+"_"+nickname)
		if err != nil {
			oauthTokenError(w, http.StatusInternalServerError, "INTERNAL_ERROR", "创建访客身份失败")
			return
		}
	}

	scope := "chat.guest chat.read chat.write"
	access := auth.Sign(auth.Claims{
		Iss: a.Cfg.Issuer, Sub: visitorID, Aud: clientID, Scope: scope, Kind: "guest",
		RoomID: room.ID, ParticipantID: p.ID, Nickname: p.DisplayName(),
		Iat: time.Now().Unix(), Exp: time.Now().Add(a.Cfg.GuestAccessTTL).Unix(),
	}, a.Cfg.JWTSecret)
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": access,
		"token_type":   "Bearer",
		"expires_in":   int(a.Cfg.GuestAccessTTL.Seconds()),
		"scope":        scope,
	})
}

// ---------- userinfo / revoke ----------

func (a *API) handleUserInfo(w http.ResponseWriter, r *http.Request, claims auth.Claims) {
	if claims.Kind != "user" {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		oauthTokenError(w, http.StatusUnauthorized, "invalid_token", "访客 token 不能调用 userinfo")
		return
	}
	user, err := a.Store.FindUserByID(r.Context(), claims.Sub)
	if err != nil {
		oauthTokenError(w, http.StatusUnauthorized, "invalid_token", "用户不存在")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sub":        user.ID,
		"username":   user.Username,
		"role":       user.Role,
		"created_at": store.FormatTime(user.CreatedAt),
	})
}

func (a *API) handleRevoke(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	_ = r.ParseForm()
	token := r.PostForm.Get("token")
	if token != "" {
		_ = a.Store.RevokeRefresh(r.Context(), auth.HashToken(token))
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

// ---------- 工具 ----------

func oauthTokenError(w http.ResponseWriter, status int, code, desc string) {
	writeJSON(w, status, map[string]any{"error": code, "error_description": desc})
}

func redirectOAuthError(w http.ResponseWriter, r *http.Request, redirectURI, code, desc, state string) {
	u, err := url.Parse(redirectURI)
	if err != nil {
		http.Error(w, "redirect_uri 非法", http.StatusBadRequest)
		return
	}
	q := u.Query()
	q.Set("error", code)
	q.Set("error_description", desc)
	if state != "" {
		q.Set("state", state)
	}
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func redirectWithCode(w http.ResponseWriter, r *http.Request, redirectURI, code, state string) {
	u, err := url.Parse(redirectURI)
	if err != nil {
		http.Error(w, "redirect_uri 非法", http.StatusBadRequest)
		return
	}
	q := u.Query()
	q.Set("code", code)
	if state != "" {
		q.Set("state", state)
	}
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func containsString(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

func tokenLimitKey(r *http.Request, clientID string) string {
	return "token|" + clientID + "|" + clientIP(r)
}

func guestLimitKey(r *http.Request, visitorID string) string {
	return "guest|" + clientIP(r) + "|" + visitorID
}

func clientIP(r *http.Request) string {
	if forwarded := r.Header.Get("X-Forwarded-For"); forwarded != "" {
		if idx := strings.Index(forwarded, ","); idx > 0 {
			return strings.TrimSpace(forwarded[:idx])
		}
		return strings.TrimSpace(forwarded)
	}
	// RemoteAddr 形如 1.2.3.4:5678
	addr := r.RemoteAddr
	if idx := strings.LastIndex(addr, ":"); idx > 0 {
		return addr[:idx]
	}
	return addr
}
