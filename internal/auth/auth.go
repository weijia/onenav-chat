// Package auth 负责 JWT 签发/校验、PKCE 校验、口令哈希与一次性随机串。
package auth

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// JWT 相关错误。
var (
	ErrTokenExpired = errors.New("token expired")
	ErrInvalidToken = errors.New("invalid token")
)

// Claims 是本项目使用的 JWT 载荷。
type Claims struct {
	Iss           string `json:"iss"`
	Sub           string `json:"sub"`
	Aud           string `json:"aud"`
	Scope         string `json:"scope"`
	Kind          string `json:"kind"` // user / guest
	RoomID        string `json:"room_id,omitempty"`
	ParticipantID string `json:"participant_id,omitempty"`
	Nickname      string `json:"nickname,omitempty"`
	Iat           int64  `json:"iat"`
	Exp           int64  `json:"exp"`
}

// ExpiresAt 返回过期时刻。
func (c Claims) ExpiresAt() time.Time { return time.Unix(c.Exp, 0).UTC() }

// HasScope 判断是否包含某个 scope。
func (c Claims) HasScope(scope string) bool {
	for _, s := range strings.Fields(c.Scope) {
		if s == scope {
			return true
		}
	}
	return false
}

var b64 = base64.RawURLEncoding

// Sign 用 HS256 签发 token。
func Sign(c Claims, secret []byte) string {
	header := b64.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payload, _ := json.Marshal(c)
	body := header + "." + b64.EncodeToString(payload)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(body))
	return body + "." + b64.EncodeToString(mac.Sum(nil))
}

// Verify 校验 HS256 token 的签名、iss 与 exp，并返回载荷。
func Verify(token string, secret []byte, issuer string) (Claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return Claims{}, ErrInvalidToken
	}
	body := parts[0] + "." + parts[1]
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(body))
	want := b64.EncodeToString(mac.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(want), []byte(parts[2])) != 1 {
		return Claims{}, ErrInvalidToken
	}
	raw, err := b64.DecodeString(parts[1])
	if err != nil {
		return Claims{}, ErrInvalidToken
	}
	var c Claims
	if err := json.Unmarshal(raw, &c); err != nil {
		return Claims{}, ErrInvalidToken
	}
	if issuer != "" && c.Iss != issuer {
		return Claims{}, ErrInvalidToken
	}
	if c.Exp > 0 && time.Now().Unix() >= c.Exp {
		return Claims{}, ErrTokenExpired
	}
	return c, nil
}

// RandomToken 返回 32 字节随机串（base64url）。
func RandomToken() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic("auth: cannot read random: " + err.Error())
	}
	return b64.EncodeToString(b)
}

// HashToken 返回 token 的 SHA-256 十六进制串（入库只存这个）。
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// PKCE 相关错误。
var (
	ErrPKCEInvalid = errors.New("pkce: invalid verifier")
)

// VerifyPKCE 校验 S256：base64url(sha256(verifier)) == challenge。
func VerifyPKCE(verifier, challenge string) error {
	if len(verifier) < 43 || len(verifier) > 128 {
		return ErrPKCEInvalid
	}
	for _, r := range verifier {
		if !isVerifierChar(r) {
			return ErrPKCEInvalid
		}
	}
	sum := sha256.Sum256([]byte(verifier))
	got := b64.EncodeToString(sum[:])
	if subtle.ConstantTimeCompare([]byte(got), []byte(challenge)) != 1 {
		return ErrPKCEInvalid
	}
	return nil
}

func isVerifierChar(r rune) bool {
	switch {
	case r >= 'A' && r <= 'Z':
		return true
	case r >= 'a' && r <= 'z':
		return true
	case r >= '0' && r <= '9':
		return true
	case r == '-' || r == '.' || r == '_' || r == '~':
		return true
	}
	return false
}

// 口令哈希：PBKDF2-HMAC-SHA512，10 万轮，格式 `pbkdf2$<iter>$<saltHex>$<keyHex>`。
const (
	pwIterations = 100_000
	pwKeyLength  = 32
	pwSaltLength = 16
)

// HashPassword 生成口令哈希。
func HashPassword(password string) (string, error) {
	salt := make([]byte, pwSaltLength)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := pbkdf2.Key(sha512.New, password, salt, pwIterations, pwKeyLength)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("pbkdf2$%d$%s$%s", pwIterations,
		hex.EncodeToString(salt), hex.EncodeToString(key)), nil
}

// VerifyPassword 校验口令哈希。
func VerifyPassword(stored, password string) bool {
	parts := strings.Split(stored, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2" {
		return false
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter <= 0 {
		return false
	}
	salt, err := hex.DecodeString(parts[2])
	if err != nil {
		return false
	}
	want, err := hex.DecodeString(parts[3])
	if err != nil {
		return false
	}
	got, err := pbkdf2.Key(sha512.New, password, salt, iter, len(want))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(got, want) == 1
}
