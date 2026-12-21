// Package store 提供 SQLite 持久化：房间、参与者、消息，以及 OAuth 的客户端/授权码/刷新令牌。
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// ErrNotFound 表示查询目标不存在。
var ErrNotFound = errors.New("store: not found")

// TimeLayout 是库内统一的时间格式（毫秒、UTC、定宽，可直接按字符串比较大小）。
const TimeLayout = "2006-01-02T15:04:05.000Z"

// FormatTime 把时间格式化成库内格式。
func FormatTime(t time.Time) string { return t.UTC().Format(TimeLayout) }

// FormatTimeRFC 是给对外接口（导出、PostgREST 兼容层）用的标准 RFC3339 毫秒格式。
// 库内 TimeLayout 分钟位不补零，Python 的 fromisoformat 会解析失败，所以对外要换一种写法。
func FormatTimeRFC(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

// ParseTime 解析库内时间；空串返回零值。
func ParseTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(TimeLayout, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// Store 是 SQLite 的薄封装。
type Store struct {
	db *sql.DB
}

// Open 打开（必要时创建）数据库并建表。
func Open(path string) (*Store, error) {
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)
	s := &Store{db: db}
	if err := s.migrate(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close 关闭数据库。
func (s *Store) Close() error { return s.db.Close() }

// DB 暴露底层连接，供测试或维护脚本使用。
func (s *Store) DB() *sql.DB { return s.db }

func (s *Store) migrate(ctx context.Context) error {
	stmts := []string{
		`create table if not exists oauth_clients (
			client_id text primary key,
			name text not null,
			redirect_uris text not null,
			is_public integer not null default 1,
			created_at text not null
		)`,
		`create table if not exists oauth_authorization_codes (
			code_hash text primary key,
			client_id text not null,
			redirect_uri text not null,
			sub text not null,
			scope text not null,
			code_challenge text not null,
			created_at text not null,
			expires_at text not null,
			consumed_at text
		)`,
		`create table if not exists oauth_refresh_tokens (
			token_hash text primary key,
			client_id text not null,
			sub text not null,
			scope text not null,
			created_at text not null,
			expires_at text not null,
			revoked_at text,
			rotated_to text
		)`,
		`create index if not exists idx_refresh_sub on oauth_refresh_tokens(sub)`,
		`create table if not exists users (
			id text primary key,
			username text not null unique,
			email text not null unique,
			password_hash text not null,
			created_at text not null
		)`,
		`create table if not exists chat_rooms (
			id text primary key,
			name text not null,
			invite_code text not null unique,
			is_active integer not null default 1,
			status text not null default 'active',
			creator_id text,
			created_at text not null,
			last_message_at text
		)`,
		`create table if not exists chat_participants (
			id text primary key,
			chat_room_id text not null references chat_rooms(id) on delete cascade,
			user_id text references users(id) on delete set null,
			guest_name text not null,
			joined_at text not null
		)`,
		`create index if not exists idx_participants_room on chat_participants(chat_room_id, joined_at)`,
		`create table if not exists messages (
			id text primary key,
			chat_room_id text not null references chat_rooms(id) on delete cascade,
			sender_id text not null references chat_participants(id) on delete cascade,
			content text not null default '',
			message_type text not null default 'text',
			media_url text,
			thumbnail_url text,
			created_at text not null,
			deleted_at text
		)`,
		`create index if not exists idx_messages_room_time on messages(chat_room_id, created_at, id)`,
	}
	for _, stmt := range stmts {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
	}
	// role 列是后加的（admin / user），老库要补一次
	if err := s.ensureColumn(ctx, "users", "role", `text not null default 'user'`); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	return nil
}

// ensureColumn 在缺列时补上。SQLite 的 alter table 不支持 if not exists，只能先查。
func (s *Store) ensureColumn(ctx context.Context, table, column, decl string) error {
	rows, err := s.db.QueryContext(ctx, `select name from pragma_table_info(?)`, table)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		if name == column {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, fmt.Sprintf(`alter table %s add column %s %s`, table, column, decl))
	return err
}

// ---------- 模型 ----------

// Room 是聊天房间。
type Room struct {
	ID            string
	Name          string
	InviteCode    string
	IsActive      bool
	Status        string // active / locked
	CreatorID     string
	CreatedAt     time.Time
	LastMessageAt time.Time
}

// Participant 是房间里的一个成员（注册用户或匿名访客）。
type Participant struct {
	ID        string
	RoomID    string
	UserID    string // 空表示匿名访客
	GuestName string
	JoinedAt  time.Time
}

// DisplayName 剥掉 `访客_<visitorId>_` 前缀。
func (p Participant) DisplayName() string { return StripGuestPrefix(p.GuestName) }

// StripGuestPrefix 去掉访客名前缀；不以该形式开头时原样返回。
func StripGuestPrefix(name string) string {
	if !strings.HasPrefix(name, "访客_") {
		return name
	}
	rest := strings.TrimPrefix(name, "访客_")
	if idx := strings.Index(rest, "_"); idx >= 0 && idx+1 < len(rest) {
		return rest[idx+1:]
	}
	return name
}

// Message 是聊天消息（已拼好发送者展示信息）。
type Message struct {
	ID          string
	RoomID      string
	SenderID    string
	SenderName  string
	SenderKind  string // guest / user
	Content     string
	MessageType string
	MediaURL    string
	CreatedAt   time.Time
}

// User 是注册用户。
type User struct {
	ID           string
	Username     string
	Email        string
	PasswordHash string
	Role         string // admin / user
	CreatedAt    time.Time
}

// IsAdmin 判断用户是否是管理员。
func (u User) IsAdmin() bool { return u.Role == RoleAdmin }

// 用户角色取值。
const (
	RoleUser  = "user"
	RoleAdmin = "admin"
)

// OAuthClient 是注册的 OAuth 客户端。
type OAuthClient struct {
	ClientID     string
	Name         string
	RedirectURIs []string
	IsPublic     bool
	CreatedAt    time.Time
}

// ---------- OAuth ----------

// UpsertClient 注册（或更新）一个 OAuth 客户端。
func (s *Store) UpsertClient(ctx context.Context, c OAuthClient, redirectURIs []string) error {
	raw, err := encodeStrings(redirectURIs)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`insert into oauth_clients (client_id, name, redirect_uris, is_public, created_at)
		 values (?, ?, ?, ?, ?)
		 on conflict(client_id) do update set name=excluded.name, redirect_uris=excluded.redirect_uris`,
		c.ClientID, c.Name, raw, boolToInt(c.IsPublic), FormatTime(time.Now()))
	return err
}

// GetClient 按 client_id 取客户端。
func (s *Store) GetClient(ctx context.Context, clientID string) (OAuthClient, error) {
	var (
		c   OAuthClient
		raw string
		pub int
		at  string
	)
	err := s.db.QueryRowContext(ctx,
		`select client_id, name, redirect_uris, is_public, created_at from oauth_clients where client_id = ?`,
		clientID).Scan(&c.ClientID, &c.Name, &raw, &pub, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return OAuthClient{}, ErrNotFound
	}
	if err != nil {
		return OAuthClient{}, err
	}
	if err := decodeStrings(raw, &c.RedirectURIs); err != nil {
		return OAuthClient{}, err
	}
	c.IsPublic = pub == 1
	c.CreatedAt = ParseTime(at)
	return c, nil
}

// InsertAuthCode 写入一次性授权码（只存哈希）。
func (s *Store) InsertAuthCode(ctx context.Context, codeHash, clientID, redirectURI, sub, scope, challenge string, expiresAt time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`insert into oauth_authorization_codes
		 (code_hash, client_id, redirect_uri, sub, scope, code_challenge, created_at, expires_at)
		 values (?, ?, ?, ?, ?, ?, ?, ?)`,
		codeHash, clientID, redirectURI, sub, scope, challenge, FormatTime(time.Now()), FormatTime(expiresAt))
	return err
}

// AuthCode 是授权码记录。
type AuthCode struct {
	CodeHash      string
	ClientID      string
	RedirectURI   string
	Sub           string
	Scope         string
	CodeChallenge string
	ExpiresAt     time.Time
	ConsumedAt    time.Time
}

// GetAuthCode 取授权码记录。
func (s *Store) GetAuthCode(ctx context.Context, codeHash string) (AuthCode, error) {
	var c AuthCode
	var exp, cons string
	err := s.db.QueryRowContext(ctx,
		`select code_hash, client_id, redirect_uri, sub, scope, code_challenge, expires_at,
		        coalesce(consumed_at, '') from oauth_authorization_codes where code_hash = ?`,
		codeHash).Scan(&c.CodeHash, &c.ClientID, &c.RedirectURI, &c.Sub, &c.Scope, &c.CodeChallenge, &exp, &cons)
	if errors.Is(err, sql.ErrNoRows) {
		return AuthCode{}, ErrNotFound
	}
	if err != nil {
		return AuthCode{}, err
	}
	c.ExpiresAt = ParseTime(exp)
	c.ConsumedAt = ParseTime(cons)
	return c, nil
}

// ConsumeAuthCode 标记授权码已使用；已使用返回 ErrNotFound（等价于重放）。
func (s *Store) ConsumeAuthCode(ctx context.Context, codeHash string) error {
	res, err := s.db.ExecContext(ctx,
		`update oauth_authorization_codes set consumed_at = ? where code_hash = ? and consumed_at is null`,
		FormatTime(time.Now()), codeHash)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// InsertRefresh 写入刷新令牌（只存哈希）。
func (s *Store) InsertRefresh(ctx context.Context, tokenHash, clientID, sub, scope string, expiresAt time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`insert into oauth_refresh_tokens (token_hash, client_id, sub, scope, created_at, expires_at)
		 values (?, ?, ?, ?, ?, ?)`,
		tokenHash, clientID, sub, scope, FormatTime(time.Now()), FormatTime(expiresAt))
	return err
}

// RefreshToken 是刷新令牌记录。
type RefreshToken struct {
	TokenHash string
	ClientID  string
	Sub       string
	Scope     string
	ExpiresAt time.Time
	RevokedAt time.Time
	RotatedTo string
}

// GetRefresh 取刷新令牌记录。
func (s *Store) GetRefresh(ctx context.Context, tokenHash string) (RefreshToken, error) {
	var t RefreshToken
	var exp, rev string
	err := s.db.QueryRowContext(ctx,
		`select token_hash, client_id, sub, scope, expires_at, coalesce(revoked_at, ''), coalesce(rotated_to, '')
		 from oauth_refresh_tokens where token_hash = ?`,
		tokenHash).Scan(&t.TokenHash, &t.ClientID, &t.Sub, &t.Scope, &exp, &rev, &t.RotatedTo)
	if errors.Is(err, sql.ErrNoRows) {
		return RefreshToken{}, ErrNotFound
	}
	if err != nil {
		return RefreshToken{}, err
	}
	t.ExpiresAt = ParseTime(exp)
	t.RevokedAt = ParseTime(rev)
	return t, nil
}

// RotateRefresh 把旧令牌标记为已轮换。
func (s *Store) RotateRefresh(ctx context.Context, oldHash, newHash string) error {
	_, err := s.db.ExecContext(ctx,
		`update oauth_refresh_tokens set rotated_to = ? where token_hash = ? and rotated_to is null`,
		newHash, oldHash)
	return err
}

// RevokeRefresh 撤销单个刷新令牌。
func (s *Store) RevokeRefresh(ctx context.Context, tokenHash string) error {
	_, err := s.db.ExecContext(ctx,
		`update oauth_refresh_tokens set revoked_at = ? where token_hash = ? and revoked_at is null`,
		FormatTime(time.Now()), tokenHash)
	return err
}

// RevokeAllForSub 撤销某用户在某客户端下的全部刷新令牌（旧串重放时使用）。
func (s *Store) RevokeAllForSub(ctx context.Context, sub, clientID string) error {
	_, err := s.db.ExecContext(ctx,
		`update oauth_refresh_tokens set revoked_at = ? where sub = ? and client_id = ? and revoked_at is null`,
		FormatTime(time.Now()), sub, clientID)
	return err
}

// ---------- 用户 ----------

// CreateUser 新建用户。Role 为空时落 'user'。
func (s *Store) CreateUser(ctx context.Context, u User) error {
	role := u.Role
	if role == "" {
		role = RoleUser
	}
	_, err := s.db.ExecContext(ctx,
		`insert into users (id, username, email, password_hash, role, created_at) values (?, ?, ?, ?, ?, ?)`,
		u.ID, u.Username, u.Email, u.PasswordHash, role, FormatTime(u.CreatedAt))
	return err
}

// SetUserRole 按用户名改角色；用户不存在时返回 ErrNotFound。
func (s *Store) SetUserRole(ctx context.Context, username, role string) error {
	res, err := s.db.ExecContext(ctx, `update users set role = ? where username = ?`, role, username)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// FindUserByEmail 按邮箱取用户。
func (s *Store) FindUserByEmail(ctx context.Context, email string) (User, error) {
	return s.findUser(ctx, `select id, username, email, password_hash, role, created_at from users where email = ?`, email)
}

// FindUserByUsername 按用户名取用户。
func (s *Store) FindUserByUsername(ctx context.Context, username string) (User, error) {
	return s.findUser(ctx, `select id, username, email, password_hash, role, created_at from users where username = ?`, username)
}

// FindUserByID 按 id 取用户。
func (s *Store) FindUserByID(ctx context.Context, id string) (User, error) {
	return s.findUser(ctx, `select id, username, email, password_hash, role, created_at from users where id = ?`, id)
}

func (s *Store) findUser(ctx context.Context, query, arg string) (User, error) {
	var u User
	var at string
	err := s.db.QueryRowContext(ctx, query, arg).Scan(&u.ID, &u.Username, &u.Email, &u.PasswordHash, &u.Role, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}
	u.CreatedAt = ParseTime(at)
	return u, nil
}

// ---------- 房间 ----------

// CreateRoom 新建房间。
func (s *Store) CreateRoom(ctx context.Context, room Room) error {
	_, err := s.db.ExecContext(ctx,
		`insert into chat_rooms (id, name, invite_code, is_active, status, creator_id, created_at)
		 values (?, ?, ?, ?, ?, nullif(?, ''), ?)`,
		room.ID, room.Name, room.InviteCode, boolToInt(room.IsActive), room.Status, room.CreatorID, FormatTime(room.CreatedAt))
	return err
}

// FindRoomByInvite 按邀请码取房间。
func (s *Store) FindRoomByInvite(ctx context.Context, code string) (Room, error) {
	return s.findOneRoom(ctx, `select id, name, invite_code, is_active, status, coalesce(creator_id,''), created_at, coalesce(last_message_at,'')
		from chat_rooms where invite_code = ?`, code)
}

// FindRoom 按 id 取房间。
func (s *Store) FindRoom(ctx context.Context, id string) (Room, error) {
	return s.findOneRoom(ctx, `select id, name, invite_code, is_active, status, coalesce(creator_id,''), created_at, coalesce(last_message_at,'')
		from chat_rooms where id = ?`, id)
}

func (s *Store) findOneRoom(ctx context.Context, query, arg string) (Room, error) {
	var (
		r       Room
		active  int
		created string
		lastMsg string
	)
	err := s.db.QueryRowContext(ctx, query, arg).Scan(&r.ID, &r.Name, &r.InviteCode, &active, &r.Status, &r.CreatorID, &created, &lastMsg)
	if errors.Is(err, sql.ErrNoRows) {
		return Room{}, ErrNotFound
	}
	if err != nil {
		return Room{}, err
	}
	r.IsActive = active == 1
	r.CreatedAt = ParseTime(created)
	r.LastMessageAt = ParseTime(lastMsg)
	return r, nil
}

// SetRoomStatus 设置房间状态（active / locked）。
func (s *Store) SetRoomStatus(ctx context.Context, roomID, status string) error {
	_, err := s.db.ExecContext(ctx, `update chat_rooms set status = ? where id = ?`, status, roomID)
	return err
}

// SetLastMessageAt 更新房间的最近消息时间。
func (s *Store) SetLastMessageAt(ctx context.Context, roomID string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `update chat_rooms set last_message_at = ? where id = ?`, FormatTime(at), roomID)
	return err
}

// ListRoomsForUser 列出某用户参与的房间（按最近消息倒序）。
func (s *Store) ListRoomsForUser(ctx context.Context, userID string, limit int) ([]Room, error) {
	rows, err := s.db.QueryContext(ctx,
		`select r.id, r.name, r.invite_code, r.is_active, r.status, coalesce(r.creator_id,''), r.created_at, coalesce(r.last_message_at,'')
		 from chat_rooms r
		 join chat_participants p on p.chat_room_id = r.id
		 where p.user_id = ? and r.is_active = 1
		 order by coalesce(r.last_message_at, r.created_at) desc
		 limit ?`, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Room, 0, limit)
	for rows.Next() {
		var (
			r       Room
			active  int
			created string
			lastMsg string
		)
		if err := rows.Scan(&r.ID, &r.Name, &r.InviteCode, &active, &r.Status, &r.CreatorID, &created, &lastMsg); err != nil {
			return nil, err
		}
		r.IsActive = active == 1
		r.CreatedAt = ParseTime(created)
		r.LastMessageAt = ParseTime(lastMsg)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListAllRooms 列出全部房间（管理员视角，不要求参与记录）。
// includeInactive 为真时把软删除（is_active=0）的房间也带出来，方便恢复。
func (s *Store) ListAllRooms(ctx context.Context, limit int, includeInactive bool) ([]Room, error) {
	where := "where r.is_active = 1"
	if includeInactive {
		where = ""
	}
	rows, err := s.db.QueryContext(ctx,
		`select r.id, r.name, r.invite_code, r.is_active, r.status, coalesce(r.creator_id,''), r.created_at, coalesce(r.last_message_at,'')
		 from chat_rooms r `+where+`
		 order by coalesce(r.last_message_at, r.created_at) desc
		 limit ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Room, 0, limit)
	for rows.Next() {
		var (
			r       Room
			active  int
			created string
			lastMsg string
		)
		if err := rows.Scan(&r.ID, &r.Name, &r.InviteCode, &active, &r.Status, &r.CreatorID, &created, &lastMsg); err != nil {
			return nil, err
		}
		r.IsActive = active == 1
		r.CreatedAt = ParseTime(created)
		r.LastMessageAt = ParseTime(lastMsg)
		out = append(out, r)
	}
	return out, rows.Err()
}

// DeleteRoom 删除房间。
// purge=false 只做下线（is_active=0），数据保留、可 RestoreRoom 恢复；
// purge=true 物理删除房间行，messages / chat_participants 依外键级联清空。
func (s *Store) DeleteRoom(ctx context.Context, roomID string, purge bool) error {
	var (
		res sql.Result
		err error
	)
	if purge {
		res, err = s.db.ExecContext(ctx, `delete from chat_rooms where id = ?`, roomID)
	} else {
		res, err = s.db.ExecContext(ctx, `update chat_rooms set is_active = 0 where id = ?`, roomID)
	}
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// RestoreRoom 把下线的房间重新启用。
func (s *Store) RestoreRoom(ctx context.Context, roomID string) error {
	res, err := s.db.ExecContext(ctx, `update chat_rooms set is_active = 1 where id = ?`, roomID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// CountRoomMessages 返回房间里的消息条数（删除前做提示用）。
func (s *Store) CountRoomMessages(ctx context.Context, roomID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`select count(*) from messages where chat_room_id = ? and deleted_at is null`, roomID).Scan(&n)
	return n, err
}

// ---------- 参与者 ----------

// Participant 相关

// FindGuestParticipant 按「房间 + 访客名前缀」复用最近的参与者。
func (s *Store) FindGuestParticipant(ctx context.Context, roomID, visitorID string) (Participant, error) {
	prefix := "访客_" + escapeLike(visitorID) + `\_%`
	var (
		p      Participant
		userID string
		joined string
	)
	err := s.db.QueryRowContext(ctx,
		`select id, chat_room_id, coalesce(user_id,''), guest_name, joined_at
		 from chat_participants
		 where chat_room_id = ? and guest_name like ? escape '\'
		 order by joined_at desc limit 1`, roomID, prefix).
		Scan(&p.ID, &p.RoomID, &userID, &p.GuestName, &joined)
	if errors.Is(err, sql.ErrNoRows) {
		return Participant{}, ErrNotFound
	}
	if err != nil {
		return Participant{}, err
	}
	p.UserID = userID
	p.JoinedAt = ParseTime(joined)
	return p, nil
}

// CreateGuestParticipant 新建匿名参与者。
func (s *Store) CreateGuestParticipant(ctx context.Context, roomID, guestName string) (Participant, error) {
	p := Participant{ID: NewID(), RoomID: roomID, GuestName: guestName, JoinedAt: time.Now().UTC()}
	_, err := s.db.ExecContext(ctx,
		`insert into chat_participants (id, chat_room_id, user_id, guest_name, joined_at) values (?, ?, null, ?, ?)`,
		p.ID, p.RoomID, p.GuestName, FormatTime(p.JoinedAt))
	if err != nil {
		return Participant{}, err
	}
	return p, nil
}

// EnsureUserParticipant 保证注册用户在该房间有一条参与者记录（用于建房/锁房等场景）。
func (s *Store) EnsureUserParticipant(ctx context.Context, roomID, userID, username string) (Participant, error) {
	if p, err := s.FindUserParticipant(ctx, roomID, userID); err == nil {
		return p, nil
	}
	p := Participant{ID: NewID(), RoomID: roomID, UserID: userID, GuestName: username, JoinedAt: time.Now().UTC()}
	_, err := s.db.ExecContext(ctx,
		`insert into chat_participants (id, chat_room_id, user_id, guest_name, joined_at) values (?, ?, ?, ?, ?)`,
		p.ID, p.RoomID, p.UserID, p.GuestName, FormatTime(p.JoinedAt))
	if err != nil {
		return Participant{}, err
	}
	return p, nil
}

// FindUserParticipant 查注册用户在某房间的参与者记录。
func (s *Store) FindUserParticipant(ctx context.Context, roomID, userID string) (Participant, error) {
	var (
		p      Participant
		joined string
	)
	err := s.db.QueryRowContext(ctx,
		`select id, chat_room_id, coalesce(user_id,''), guest_name, joined_at
		 from chat_participants where chat_room_id = ? and user_id = ? limit 1`, roomID, userID).
		Scan(&p.ID, &p.RoomID, &p.UserID, &p.GuestName, &joined)
	if errors.Is(err, sql.ErrNoRows) {
		return Participant{}, ErrNotFound
	}
	if err != nil {
		return Participant{}, err
	}
	p.JoinedAt = ParseTime(joined)
	return p, nil
}

// FindParticipant 按 id 取参与者。
func (s *Store) FindParticipant(ctx context.Context, id string) (Participant, error) {
	var (
		p      Participant
		userID string
		joined string
	)
	err := s.db.QueryRowContext(ctx,
		`select id, chat_room_id, coalesce(user_id,''), guest_name, joined_at from chat_participants where id = ?`, id).
		Scan(&p.ID, &p.RoomID, &userID, &p.GuestName, &joined)
	if errors.Is(err, sql.ErrNoRows) {
		return Participant{}, ErrNotFound
	}
	if err != nil {
		return Participant{}, err
	}
	p.UserID = userID
	p.JoinedAt = ParseTime(joined)
	return p, nil
}

// ---------- 消息 ----------

// MessageQuery 是消息查询参数。
type MessageQuery struct {
	RoomID string
	After  *Cursor
	Limit  int
}

// Cursor 是「时间 + id」复合游标，用于稳定翻页。
type Cursor struct {
	CreatedAt string
	ID        string
}

// ListMessages 返回消息（升序）与是否还有更多。
func (s *Store) ListMessages(ctx context.Context, q MessageQuery) ([]Message, bool, error) {
	const baseCols = `select m.id, m.chat_room_id, m.sender_id, coalesce(p.user_id, ''), p.guest_name,
		m.content, m.message_type, coalesce(m.media_url, ''), m.created_at
		from messages m left join chat_participants p on p.id = m.sender_id
		where m.chat_room_id = ? and m.deleted_at is null`

	var (
		rows *sql.Rows
		err  error
	)
	if q.After == nil {
		rows, err = s.db.QueryContext(ctx, baseCols+` order by m.created_at desc, m.id desc limit ?`, q.RoomID, q.Limit+1)
	} else {
		rows, err = s.db.QueryContext(ctx,
			baseCols+` and (m.created_at > ? or (m.created_at = ? and m.id > ?))
			 order by m.created_at asc, m.id asc limit ?`,
			q.RoomID, q.After.CreatedAt, q.After.CreatedAt, q.After.ID, q.Limit+1)
	}
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	out := make([]Message, 0, q.Limit+1)
	for rows.Next() {
		var (
			m       Message
			userID  string
			guest   string
			created string
		)
		if err := rows.Scan(&m.ID, &m.RoomID, &m.SenderID, &userID, &guest, &m.Content, &m.MessageType, &m.MediaURL, &created); err != nil {
			return nil, false, err
		}
		m.SenderName = StripGuestPrefix(guest)
		if userID != "" {
			m.SenderKind = "user"
		} else {
			m.SenderKind = "guest"
		}
		m.CreatedAt = ParseTime(created)
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}

	hasMore := len(out) > q.Limit
	if hasMore {
		out = out[:q.Limit]
	}
	if q.After == nil {
		// desc 查询，翻成升序交给前端
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
	}
	return out, hasMore, nil
}

// InsertMessage 写入一条文本消息并更新房间时间。
func (s *Store) InsertMessage(ctx context.Context, roomID, senderID, content string, at time.Time) (Message, error) {
	return s.InsertMessageWithMedia(ctx, roomID, senderID, content, "text", "", at)
}

// InsertMessageWithMedia 写入一条消息（文本 / 图片 / 视频 / 语音）。
// mediaURL 存的是站内相对路径（/media/<roomId>/<file>），换域名/端口不影响已有记录。
func (s *Store) InsertMessageWithMedia(ctx context.Context, roomID, senderID, content, messageType, mediaURL string, at time.Time) (Message, error) {
	if messageType == "" {
		messageType = "text"
	}
	m := Message{
		ID:          NewID(),
		RoomID:      roomID,
		SenderID:    senderID,
		Content:     content,
		MessageType: messageType,
		MediaURL:    mediaURL,
		CreatedAt:   at.UTC().Truncate(time.Millisecond),
	}
	if _, err := s.db.ExecContext(ctx,
		`insert into messages (id, chat_room_id, sender_id, content, message_type, media_url, created_at)
		 values (?, ?, ?, ?, ?, nullif(?, ''), ?)`,
		m.ID, m.RoomID, m.SenderID, m.Content, m.MessageType, m.MediaURL, FormatTime(m.CreatedAt)); err != nil {
		return Message{}, err
	}
	if err := s.SetLastMessageAt(ctx, roomID, m.CreatedAt); err != nil {
		return Message{}, err
	}
	p, err := s.FindParticipant(ctx, senderID)
	if err != nil {
		return Message{}, err
	}
	m.SenderName = p.DisplayName()
	if p.UserID != "" {
		m.SenderKind = "user"
	} else {
		m.SenderKind = "guest"
	}
	return m, nil
}

// SoftDeleteMessage 撤回本人的消息（置 deleted_at）。
func (s *Store) SoftDeleteMessage(ctx context.Context, roomID, senderID, messageID string) error {
	res, err := s.db.ExecContext(ctx,
		`update messages set deleted_at = ? where id = ? and chat_room_id = ? and sender_id = ? and deleted_at is null`,
		FormatTime(time.Now()), messageID, roomID, senderID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// FindMessage 按 id 取消息（含已删）。
func (s *Store) FindMessage(ctx context.Context, id string) (Message, error) {
	var (
		m       Message
		userID  string
		guest   string
		created string
		deleted string
	)
	err := s.db.QueryRowContext(ctx,
		`select m.id, m.chat_room_id, m.sender_id, coalesce(p.user_id,''), p.guest_name, m.content,
		        m.message_type, coalesce(m.media_url,''), m.created_at, coalesce(m.deleted_at,'')
		 from messages m left join chat_participants p on p.id = m.sender_id where m.id = ?`, id).
		Scan(&m.ID, &m.RoomID, &m.SenderID, &userID, &guest, &m.Content, &m.MessageType, &m.MediaURL, &created, &deleted)
	if errors.Is(err, sql.ErrNoRows) {
		return Message{}, ErrNotFound
	}
	if err != nil {
		return Message{}, err
	}
	m.SenderName = StripGuestPrefix(guest)
	if userID != "" {
		m.SenderKind = "user"
	} else {
		m.SenderKind = "guest"
	}
	m.CreatedAt = ParseTime(created)
	return m, nil
}

const messageCols = `select m.id, m.chat_room_id, m.sender_id, coalesce(p.user_id, ''), p.guest_name,
	m.content, m.message_type, coalesce(m.media_url, ''), m.created_at
	from messages m left join chat_participants p on p.id = m.sender_id`

// ListMessagesDescBefore 按 created_at 倒序取消息（before 为空则不限上界）。
// 对外的 PostgREST 兼容层按「last.created_at 作为下一次 lt 上界」翻页，所以要严格 lt。
func (s *Store) ListMessagesDescBefore(ctx context.Context, roomID string, before *time.Time, limit int) ([]Message, error) {
	q := messageCols + ` where m.chat_room_id = ? and m.deleted_at is null`
	args := []any{roomID}
	if before != nil {
		q += ` and m.created_at < ?`
		args = append(args, FormatTime(*before))
	}
	q += ` order by m.created_at desc, m.id desc limit ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

// ListMessagesAscRange 升序取区间内的消息（from/to 为空则不限），供导出使用。
func (s *Store) ListMessagesAscRange(ctx context.Context, roomID string, from, to *time.Time, limit int) ([]Message, error) {
	q := messageCols + ` where m.chat_room_id = ? and m.deleted_at is null`
	args := []any{roomID}
	if from != nil {
		q += ` and m.created_at >= ?`
		args = append(args, FormatTime(*from))
	}
	if to != nil {
		q += ` and m.created_at <= ?`
		args = append(args, FormatTime(*to))
	}
	q += ` order by m.created_at asc, m.id asc limit ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanMessages(rows)
}

func scanMessages(rows *sql.Rows) ([]Message, error) {
	out := make([]Message, 0, 256)
	for rows.Next() {
		var (
			m       Message
			userID  string
			guest   string
			created string
		)
		if err := rows.Scan(&m.ID, &m.RoomID, &m.SenderID, &userID, &guest,
			&m.Content, &m.MessageType, &m.MediaURL, &created); err != nil {
			return nil, err
		}
		m.SenderName = StripGuestPrefix(guest)
		if userID != "" {
			m.SenderKind = "user"
		} else {
			m.SenderKind = "guest"
		}
		m.CreatedAt = ParseTime(created)
		out = append(out, m)
	}
	return out, rows.Err()
}
