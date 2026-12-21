// Package config 从环境变量读取服务配置。
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Config 是服务运行所需的全部配置。
type Config struct {
	Addr           string
	DBPath         string
	Issuer         string
	BaseURL        string
	JWTSecret      []byte
	AllowedOrigins []string

	ClientID     string
	RedirectURIs []string
	ClientName   string

	// WebRoot 非空时，服务同时托管该目录下的静态网页（OneNav 构建产物），
	// 未命中的页面路径回退到 index.html；/api、/oauth、/.well-known 仍走接口。
	WebRoot string

	// MediaDir 是图片/视频/语音的落盘目录，默认放在 DB 同级的 media/ 下，
	// 这样 /data 卷整体持久化时媒体文件跟着走。
	MediaDir string

	// ExportToken 非空时，/rest/v1 兼容层要求 apikey 或 Bearer 等于它；
	// 留空则只凭房间 id 可读（与 Supabase anon 的公开程度一致）。
	ExportToken string

	CodeTTL        time.Duration
	AccessTTL      time.Duration
	RefreshTTL     time.Duration
	GuestAccessTTL time.Duration

	SeedRoomName   string
	SeedInviteCode string
	SeedAdminUser  string
	SeedAdminPass  string

	// AdminUsers 是管理员用户名名单；启动时把他们标成 role=admin。
	// 名单里的人必须已存在（通常由 SEED_ADMIN_USER 建）。
	AdminUsers []string
}

// Load 读取环境变量；缺少关键项时返回错误（进程应拒绝启动）。
func Load() (*Config, error) {
	c := &Config{
		Addr:           ":" + env("PORT", "8080"),
		DBPath:         env("DB_PATH", "./data/onenav-chat.db"),
		Issuer:         strings.TrimRight(env("OAUTH_ISSUER", "http://localhost:"+env("PORT", "8080")), "/"),
		BaseURL:        strings.TrimRight(env("OAUTH_BASE_URL", ""), "/"),
		ClientID:       env("OAUTH_CLIENT_ID", "onenav-chat"),
		ClientName:     env("OAUTH_CLIENT_NAME", "OneNav 聊天"),
		SeedRoomName:   env("SEED_ROOM_NAME", "山间小路"),
		SeedInviteCode: env("SEED_INVITE_CODE", "bsp6vhdg"),
		SeedAdminUser:  env("SEED_ADMIN_USER", ""),
		SeedAdminPass:  env("SEED_ADMIN_PASSWORD", ""),
		AdminUsers:     splitCSV(env("ADMIN_USERS", "")),
		WebRoot:        env("WEB_ROOT", ""),
		ExportToken:    env("EXPORT_TOKEN", ""),
	}

	if dir := env("MEDIA_DIR", ""); dir != "" {
		c.MediaDir = dir
	} else {
		c.MediaDir = filepath.Join(filepath.Dir(c.DBPath), "media")
	}

	secret := os.Getenv("OAUTH_JWT_SECRET")
	if len(secret) < 32 {
		return nil, fmt.Errorf("OAUTH_JWT_SECRET 缺失或短于 32 字节（可用 openssl rand -base64 48 生成）")
	}
	c.JWTSecret = []byte(secret)

	if c.BaseURL == "" {
		c.BaseURL = c.Issuer
	}

	c.AllowedOrigins = splitCSV(env("ALLOWED_ORIGINS",
		"http://localhost:5173,http://localhost:4173,http://localhost:8080"))
	c.RedirectURIs = splitCSV(env("OAUTH_REDIRECT_URIS",
		"http://localhost:5173/apps/chat/index.html,http://localhost:5173/,http://localhost:4173/,http://localhost:8080/"))

	c.CodeTTL = envDuration("OAUTH_CODE_TTL", 60*time.Second)
	c.AccessTTL = envDuration("OAUTH_ACCESS_TTL", 15*time.Minute)
	c.RefreshTTL = envDuration("OAUTH_REFRESH_TTL", 30*24*time.Hour)
	c.GuestAccessTTL = envDuration("OAUTH_GUEST_ACCESS_TTL", 12*time.Hour)

	return c, nil
}

func env(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

func splitCSV(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if v := strings.TrimSpace(p); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func envDuration(key string, def time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	if n, err := strconv.Atoi(raw); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	return def
}
