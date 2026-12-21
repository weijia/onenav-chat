// Command server 启动 OneNav 聊天后端（OAuth + /api/v1 + SQLite）。
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/weijia/onenav-chat/internal/api"
	"github.com/weijia/onenav-chat/internal/auth"
	"github.com/weijia/onenav-chat/internal/config"
	"github.com/weijia/onenav-chat/internal/store"
)

var version = "dev"

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("[onenav-chat] ")
	log.Printf("onenav-chat %s", version)

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("配置错误: %v", err)
	}

	if err := os.MkdirAll(filepath.Dir(cfg.DBPath), 0o755); err != nil && filepath.Dir(cfg.DBPath) != "." {
		log.Fatalf("创建数据目录失败: %v", err)
	}
	// 媒体目录（图片/视频/语音）跟 DB 放在同一卷里，首次启动自动创建
	if err := os.MkdirAll(cfg.MediaDir, 0o755); err != nil {
		log.Fatalf("创建媒体目录失败: %v", err)
	}
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		log.Fatalf("打开数据库失败: %v", err)
	}
	defer st.Close()

	if err := seed(context.Background(), st, cfg); err != nil {
		log.Fatalf("初始化数据失败: %v", err)
	}

	handler := api.New(st, cfg)
	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           logRequests(handler),
		ReadHeaderTimeout: 10 * time.Second,
		// 上传 80MB 视频需要比普通 JSON 请求长得多的超时
		ReadTimeout:  5 * time.Minute,
		WriteTimeout: 5 * time.Minute,
		IdleTimeout:  90 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		log.Printf("监听 %s，issuer=%s，db=%s", cfg.Addr, cfg.Issuer, cfg.DBPath)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("服务启动失败: %v", err)
		}
	}()

	<-ctx.Done()
	log.Print("收到退出信号，正在关闭…")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("优雅关闭失败: %v", err)
	}
}

func seed(ctx context.Context, st *store.Store, cfg *config.Config) error {
	if err := st.UpsertClient(ctx, store.OAuthClient{
		ClientID: cfg.ClientID,
		Name:     cfg.ClientName,
		IsPublic: true,
	}, cfg.RedirectURIs); err != nil {
		return err
	}

	var creator string
	if cfg.SeedAdminUser != "" && cfg.SeedAdminPass != "" {
		user, err := st.FindUserByUsername(ctx, cfg.SeedAdminUser)
		if errors.Is(err, store.ErrNotFound) {
			hash, hashErr := auth.HashPassword(cfg.SeedAdminPass)
			if hashErr != nil {
				return hashErr
			}
			user = store.User{
				ID:           store.NewID(),
				Username:     cfg.SeedAdminUser,
				Email:        cfg.SeedAdminUser + "@local.dev",
				PasswordHash: hash,
				CreatedAt:    time.Now(),
			}
			if err := st.CreateUser(ctx, user); err != nil {
				return err
			}
			log.Printf("已创建种子用户 %s（邮箱 %s）", user.Username, user.Email)
		} else if err != nil {
			return err
		}
		creator = user.ID
	}

	// ADMIN_USERS 名单里的账号统一标成管理员（幂等，每次启动都对齐一次）
	seen := map[string]bool{}
	admins := make([]string, 0, len(cfg.AdminUsers)+1)
	for _, name := range append(append([]string{}, cfg.AdminUsers...), cfg.SeedAdminUser) {
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		admins = append(admins, name)
	}
	for _, name := range admins {
		if err := st.SetUserRole(ctx, name, store.RoleAdmin); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				log.Printf("跳过管理员 %s：账号不存在", name)
				continue
			}
			return err
		}
		log.Printf("管理员已就绪：%s", name)
	}

	if _, err := st.FindRoomByInvite(ctx, cfg.SeedInviteCode); errors.Is(err, store.ErrNotFound) {
		room := store.Room{
			ID:         store.NewID(),
			Name:       cfg.SeedRoomName,
			InviteCode: cfg.SeedInviteCode,
			IsActive:   true,
			Status:     "active",
			CreatorID:  creator,
			CreatedAt:  time.Now(),
		}
		if err := st.CreateRoom(ctx, room); err != nil {
			return err
		}
		log.Printf("已创建种子房间「%s」，邀请码 %s", room.Name, room.InviteCode)
		if creator != "" {
			if _, err := st.EnsureUserParticipant(ctx, room.ID, creator, cfg.SeedAdminUser); err != nil {
				return err
			}
		}
	} else if err != nil {
		return err
	}

	return nil
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		log.Printf("%s %s %s", r.Method, r.URL.Path, time.Since(start).Round(time.Millisecond))
	})
}
