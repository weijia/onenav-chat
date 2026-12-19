package api

import (
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// 这些前缀永远属于接口，未命中时返回 404，而不是回退到 index.html——
// 否则前端会把接口错误当成网页内容解析。
var staticBypassPrefixes = []string{"/api/", "/oauth/", "/.well-known/"}

// handleStatic 托管 OneNav 前端构建产物（WEB_ROOT），支持单页应用回退。
//
// 规则：命中真实文件直接返回（/assets 下的哈希文件名给长缓存）；
// 未命中的普通页面路径回 index.html（200），接口前缀回 404。
func (a *API) handleStatic() http.HandlerFunc {
	root := a.Cfg.WebRoot
	indexPath := filepath.Join(root, "index.html")
	fsrv := http.FileServer(http.Dir(root))

	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "405 method not allowed", http.StatusMethodNotAllowed)
			return
		}

		clean := path.Clean("/" + r.URL.Path)
		for _, prefix := range staticBypassPrefixes {
			if strings.HasPrefix(clean, prefix) {
				http.NotFound(w, r)
				return
			}
		}

		if info, err := os.Stat(filepath.Join(root, filepath.FromSlash(clean))); err == nil {
			if info.IsDir() {
				// 目录请求（如 /apps/chat/）优先返回目录里的 index.html
				dirIndex := filepath.Join(root, filepath.FromSlash(clean), "index.html")
				if st, statErr := os.Stat(dirIndex); statErr == nil && !st.IsDir() {
					w.Header().Set("Cache-Control", "no-cache")
					fsrv.ServeHTTP(w, r)
					return
				}
			} else {
				if strings.HasPrefix(clean, "/assets/") {
					// 构建产物带内容哈希，可以长缓存
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				} else {
					w.Header().Set("Cache-Control", "no-cache")
				}
				fsrv.ServeHTTP(w, r)
				return
			}
		}

		serveIndex(w, r, indexPath)
	}
}

// serveIndex 输出 index.html（状态 200），用于 SPA 路由回退。
func serveIndex(w http.ResponseWriter, r *http.Request, indexPath string) {
	f, err := os.Open(indexPath)
	if err != nil {
		http.Error(w, "404 page not found", http.StatusNotFound)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		http.Error(w, "404 page not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, "index.html", info.ModTime(), f)
}
