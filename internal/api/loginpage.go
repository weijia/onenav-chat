package api

import (
	"html"
	"net/http"
)

// renderLoginPage 渲染最小登录页：表单 POST 回 /oauth/authorize，所有 OAuth 参数以隐藏字段带上。
func renderLoginPage(w http.ResponseWriter, status int, p authorizeParams, message string) {
	msg := ""
	if message != "" {
		msg = `<p class="err">` + html.EscapeString(message) + `</p>`
	}
	body := `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>登录 · OneNav Chat</title>
<style>
  :root{color-scheme:dark}
  body{margin:0;min-height:100vh;display:grid;place-items:center;background:#0b1220;color:#e5e7eb;
       font:14px/1.6 -apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,"Helvetica Neue",Arial,sans-serif}
  form{width:min(92vw,340px);background:#111827;border:1px solid #1f2937;border-radius:14px;padding:24px}
  h1{margin:0 0 4px;font-size:18px;font-weight:600}
  p.sub{margin:0 0 18px;color:#9ca3af;font-size:12px}
  label{display:block;margin:12px 0 6px;color:#9ca3af;font-size:12px}
  input{width:100%;box-sizing:border-box;padding:10px 12px;border-radius:9px;border:1px solid #263244;
        background:#0b1220;color:#e5e7eb;outline:none}
  input:focus{border-color:#3b82f6}
  button{width:100%;margin-top:18px;padding:11px;border:0;border-radius:9px;cursor:pointer;
         background:linear-gradient(135deg,#0ea5e9,#6366f1);color:#fff;font-weight:600}
  .err{margin:0 0 10px;padding:8px 10px;border-radius:8px;background:#7f1d1d55;color:#fecaca;font-size:12px}
</style>
</head>
<body>
<form method="post" action="/oauth/authorize">
  <h1>登录 OneNav Chat</h1>
  <p class="sub">用于创建房间、查看成员与锁房；访客不需要登录。</p>
  ` + msg + `
  <label for="username">邮箱或用户名</label>
  <input id="username" name="username" autocomplete="username" required>
  <label for="password">密码</label>
  <input id="password" name="password" type="password" autocomplete="current-password" required>
  <input type="hidden" name="response_type" value="` + html.EscapeString(p.ResponseType) + `">
  <input type="hidden" name="client_id" value="` + html.EscapeString(p.ClientID) + `">
  <input type="hidden" name="redirect_uri" value="` + html.EscapeString(p.RedirectURI) + `">
  <input type="hidden" name="scope" value="` + html.EscapeString(p.Scope) + `">
  <input type="hidden" name="state" value="` + html.EscapeString(p.State) + `">
  <input type="hidden" name="code_challenge" value="` + html.EscapeString(p.Challenge) + `">
  <input type="hidden" name="code_challenge_method" value="` + html.EscapeString(p.Method) + `">
  <button type="submit">登录并授权</button>
</form>
</body>
</html>`
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}
