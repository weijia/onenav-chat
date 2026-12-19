package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/weijia/onenav-chat/internal/config"
	"github.com/weijia/onenav-chat/internal/store"
)

// 准备一个最小前端目录：根 index.html + apps/chat/index.html + assets 里一个哈希文件。
func newStaticEnv(t *testing.T) (*API, string) {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		"index.html":           "<html><body>onenav-home</body></html>",
		"apps/chat/index.html": "<html><body>chat-page</body></html>",
		"assets/app-chat-x.js": "console.log('chat')",
	}
	for name, body := range files {
		full := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(full, []byte(body), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "static.db"))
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
		WebRoot:        root,
	}
	return New(st, cfg), root
}

func doGet(a *API, target string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, target, nil)
	rec := httptest.NewRecorder()
	a.ServeHTTP(rec, req)
	return rec
}

// 根路径返回前端首页，而不是 404。
func TestStaticServesRootIndex(t *testing.T) {
	a, _ := newStaticEnv(t)
	rec := doGet(a, "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "onenav-home") {
		t.Fatalf("unexpected body: %q", rec.Body.String())
	}
}

// 应用子页面（apps/chat/）走目录里的 index.html。
func TestStaticServesAppSubPage(t *testing.T) {
	a, _ := newStaticEnv(t)
	rec := doGet(a, "/apps/chat/")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "chat-page") {
		t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}
}

// 带内容哈希的 /assets 文件给长缓存。
func TestStaticAssetsImmutableCache(t *testing.T) {
	a, _ := newStaticEnv(t)
	rec := doGet(a, "/assets/app-chat-x.js")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Fatalf("cache-control=%q", cc)
	}
}

// 未命中的普通路径回退到 index.html（SPA 路由）。
func TestStaticFallbackToIndex(t *testing.T) {
	a, _ := newStaticEnv(t)
	rec := doGet(a, "/some/deep/route")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "onenav-home") {
		t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
	}
}

// 接口前缀不回退到 index.html，避免前端把错误响应当网页。
func TestStaticDoesNotShadowAPI(t *testing.T) {
	a, _ := newStaticEnv(t)
	if rec := doGet(a, "/api/v1/not-exist"); rec.Code != http.StatusNotFound {
		t.Fatalf("api miss expected 404, got %d", rec.Code)
	}
	if rec := doGet(a, "/api/v1/me"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("api route expected 401, got %d", rec.Code)
	}
}

// 没配 WEB_ROOT 时保持纯后端：根路径仍是 404。
func TestNoWebRootStaysBackendOnly(t *testing.T) {
	a, _ := newStaticEnv(t)
	a.Cfg.WebRoot = ""
	a2 := New(a.Store, a.Cfg)
	if rec := doGet(a2, "/"); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 without WEB_ROOT, got %d", rec.Code)
	}
}
