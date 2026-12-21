// Package api 实现 api-spec.md 定义的 OAuth 与 /api/v1 聊天接口。
package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/weijia/onenav-chat/internal/auth"
	"github.com/weijia/onenav-chat/internal/config"
	"github.com/weijia/onenav-chat/internal/store"
)

// API 是 HTTP 处理器集合。
type API struct {
	Store         *store.Store
	Cfg           *config.Config
	limiter       *limiter
	compatLimiter *limiter
	mux           *http.ServeMux
}

// New 构造 API 并注册路由。
func New(st *store.Store, cfg *config.Config) *API {
	a := &API{
		Store:         st,
		Cfg:           cfg,
		limiter:       newLimiter(10),
		compatLimiter: newLimiter(120),
		mux:           http.NewServeMux(),
	}
	a.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	a.mux.HandleFunc("GET /.well-known/oauth-authorization-server", a.handleWellKnown)
	a.mux.HandleFunc("GET /oauth/authorize", a.handleAuthorizePage)
	a.mux.HandleFunc("POST /oauth/authorize", a.handleAuthorizeSubmit)
	a.mux.HandleFunc("POST /oauth/token", a.handleToken)
	a.mux.HandleFunc("GET /oauth/userinfo", a.requireAuth(a.handleUserInfo))
	a.mux.HandleFunc("POST /oauth/revoke", a.handleRevoke)

	a.mux.HandleFunc("GET /api/v1/me", a.requireAuth(a.handleMe))
	a.mux.HandleFunc("GET /api/v1/rooms", a.requireAuth(a.handleListRooms))
	// 匿名建房：不要求登录，只用一个房间名换一个随机邀请码
	a.mux.HandleFunc("POST /api/v1/rooms", a.handleCreateRoomPublic)
	a.mux.HandleFunc("GET /api/v1/rooms/{roomId}/messages", a.requireAuth(a.handleListMessages))
	a.mux.HandleFunc("POST /api/v1/rooms/{roomId}/messages", a.requireAuth(a.handlePostMessage))
	// 图片 / 视频 / 语音上传，以及导出聊天记录（HTML / JSON）
	a.mux.HandleFunc("POST /api/v1/rooms/{roomId}/media", a.requireAuth(a.handleUploadMedia))
	a.mux.HandleFunc("GET /api/v1/rooms/{roomId}/export", a.requireAuth(a.handleExportRoom))
	// 媒体静态下发：不鉴权（python 导出脚本是裸 GET），靠不可猜的 uuid 文件名
	a.mux.HandleFunc("/media/", a.handleServeMedia)
	// PostgREST 兼容层，给现成的 python 导出脚本直接用
	a.mux.HandleFunc("POST /rest/v1/rpc/join_room_by_code", a.handleCompatJoinRoom)
	a.mux.HandleFunc("GET /rest/v1/messages", a.handleCompatMessages)
	a.mux.HandleFunc("DELETE /api/v1/rooms/{roomId}/messages/{messageId}", a.requireAuth(a.handleDeleteMessage))
	a.mux.HandleFunc("POST /api/v1/rooms/{roomId}/lock", a.requireAuth(a.handleSetLock(true)))
	a.mux.HandleFunc("POST /api/v1/rooms/{roomId}/unlock", a.requireAuth(a.handleSetLock(false)))
	// 删除房间：默认下线（可恢复），?purge=1 物理删除（仅管理员）；restore 是恢复入口
	a.mux.HandleFunc("DELETE /api/v1/rooms/{roomId}", a.requireAuth(a.handleDeleteRoom))
	a.mux.HandleFunc("POST /api/v1/rooms/{roomId}/restore", a.requireAuth(a.handleRestoreRoom))
	// 配了 WEB_ROOT 时，同一个进程同时托管前端页面（OneNav 构建产物）
	if cfg.WebRoot != "" {
		a.mux.Handle("/", a.handleStatic())
	}
	return a
}

// ServeHTTP 处理 CORS 预检并转发到路由表。
func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if origin := r.Header.Get("Origin"); origin != "" {
		if a.originAllowed(origin) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, apikey, Prefer")
			w.Header().Set("Access-Control-Expose-Headers", "Content-Disposition")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, HEAD, OPTIONS")
			w.Header().Set("Access-Control-Max-Age", "600")
		}
	}
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	a.mux.ServeHTTP(w, r)
}

func (a *API) originAllowed(origin string) bool {
	for _, allowed := range a.Cfg.AllowedOrigins {
		if allowed == origin {
			return true
		}
	}
	return false
}

// ---------- 响应格式 ----------

type envelope struct {
	Success   bool    `json:"success"`
	Data      any     `json:"data,omitempty"`
	Error     *errObj `json:"error,omitempty"`
	Timestamp string  `json:"timestamp"`
}

type errObj struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func nowStamp() string { return time.Now().UTC().Format(store.TimeLayout) }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	_ = enc.Encode(v)
}

func writeData(w http.ResponseWriter, status int, data any) {
	writeJSON(w, status, envelope{Success: true, Data: data, Timestamp: nowStamp()})
}

func writeErr(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, envelope{Success: false, Error: &errObj{Code: code, Message: message}, Timestamp: nowStamp()})
}

// ---------- 鉴权中间件 ----------

type authHandler func(http.ResponseWriter, *http.Request, auth.Claims)

func (a *API) requireAuth(next authHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		header := r.Header.Get("Authorization")
		if !strings.HasPrefix(header, "Bearer ") {
			writeErr(w, http.StatusUnauthorized, "UNAUTHORIZED", "缺少 Bearer token")
			return
		}
		token := strings.TrimSpace(strings.TrimPrefix(header, "Bearer "))
		claims, err := auth.Verify(token, a.Cfg.JWTSecret, a.Cfg.Issuer)
		if err != nil {
			if errors.Is(err, auth.ErrTokenExpired) {
				writeErr(w, http.StatusUnauthorized, "TOKEN_EXPIRED", "token 已过期")
				return
			}
			writeErr(w, http.StatusUnauthorized, "INVALID_TOKEN", "token 无效")
			return
		}
		if claims.Aud == "" {
			writeErr(w, http.StatusUnauthorized, "INVALID_TOKEN", "token 缺少 aud")
			return
		}
		if _, err := a.Store.GetClient(r.Context(), claims.Aud); err != nil {
			writeErr(w, http.StatusUnauthorized, "INVALID_TOKEN", "token 的 aud 未注册")
			return
		}
		next(w, r, claims)
	}
}

// memberParticipant 返回「当前调用者在该房间的参与者记录」。
func (a *API) memberParticipant(r *http.Request, claims auth.Claims, roomID string) (store.Participant, bool) {
	if claims.Kind == "guest" {
		if claims.RoomID != roomID || claims.ParticipantID == "" {
			return store.Participant{}, false
		}
		p, err := a.Store.FindParticipant(r.Context(), claims.ParticipantID)
		if err != nil || p.RoomID != roomID {
			return store.Participant{}, false
		}
		return p, true
	}
	p, err := a.Store.FindUserParticipant(r.Context(), roomID, claims.Sub)
	if err != nil {
		return store.Participant{}, false
	}
	return p, true
}

// currentUser 取 token 对应的注册用户（访客返回 false）。
func (a *API) currentUser(r *http.Request, claims auth.Claims) (store.User, bool) {
	if claims.Kind != "user" || claims.Sub == "" {
		return store.User{}, false
	}
	user, err := a.Store.FindUserByID(r.Context(), claims.Sub)
	if err != nil {
		return store.User{}, false
	}
	return user, true
}

// isAdmin 判断当前调用者是否为管理员账号（role=admin）。
func (a *API) isAdmin(r *http.Request, claims auth.Claims) bool {
	user, ok := a.currentUser(r, claims)
	return ok && user.IsAdmin()
}

// roomParticipant 取当前调用者在该房间的参与者记录。
// 管理员即使没参与过该房间也会自动补一条，从而可以读、可以发言。
func (a *API) roomParticipant(r *http.Request, claims auth.Claims, roomID string) (store.Participant, bool) {
	if p, ok := a.memberParticipant(r, claims, roomID); ok {
		return p, true
	}
	user, ok := a.currentUser(r, claims)
	if !ok || !user.IsAdmin() {
		return store.Participant{}, false
	}
	p, err := a.Store.EnsureUserParticipant(r.Context(), roomID, user.ID, user.Username)
	if err != nil {
		return store.Participant{}, false
	}
	return p, true
}

// ---------- 简易限流 ----------

type limiter struct {
	mu       sync.Mutex
	window   time.Duration
	max      int
	counters map[string]*counter
}

type counter struct {
	count int
	start time.Time
}

func newLimiter(max int) *limiter {
	if max <= 0 {
		max = 10
	}
	return &limiter{window: time.Minute, max: max, counters: make(map[string]*counter)}
}

// Allow 判断某个 key 是否还允许通过。
func (l *limiter) Allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	c, ok := l.counters[key]
	if !ok || now.Sub(c.start) > l.window {
		l.counters[key] = &counter{count: 1, start: now}
		return true
	}
	c.count++
	return c.count <= l.max
}
