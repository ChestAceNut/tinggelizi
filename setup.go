package main

// First-run bootstrap: accounts live in lxserver, so before any login can
// work the lxserver address must be known. When no address is configured
// (saved file or LX_ADDRESS/-lx), the setup page asks for the lxserver URL
// plus the user's own lxserver account, validates the login against that
// server, saves the URL server-side and logs the user in. No admin password
// is required; it is only collected later, when the sharing picker needs
// the lxserver user list (see authAdminPassword) or an admin logs in.
//
// Reconfiguration from the login page (configured but lxserver unreachable)
// is allowed only while the current lxserver really is unreachable, and
// additionally requires the current admin password when one is configured.
// A reachable lxserver can only be repointed by a logged-in admin. This
// keeps an unauthenticated LAN visitor from silently repointing logins at a
// fake lxserver while the real one is up.

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"html"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"time"
)

// lxBootstrap records whether the startup lx address came from an explicit
// LX_ADDRESS/-lx (configured) or is just the built-in default guess.
type lxBootstrap struct {
	addressExplicit bool
}

func (a *app) lxConfigured() bool {
	a.lxMu.RLock()
	defer a.lxMu.RUnlock()
	return a.lxConfiguredFlag
}

func (a *app) lxAdminPassword() string {
	a.lxMu.RLock()
	defer a.lxMu.RUnlock()
	return a.lxPasswordDefault
}

// lxReachable probes the configured lxserver (cached 5s for the login page).
func (a *app) lxReachable(ctx context.Context) bool {
	a.lxMu.RLock()
	if time.Since(a.lxProbeAt) < 5*time.Second && !a.lxProbeAt.IsZero() {
		ok := a.lxProbeOK
		a.lxMu.RUnlock()
		return ok
	}
	client := a.lx
	a.lxMu.RUnlock()
	if client == nil {
		return false
	}
	_, err := client.probe(ctx)
	ok := err == nil
	a.lxMu.Lock()
	a.lxProbeAt, a.lxProbeOK = time.Now(), ok
	a.lxMu.Unlock()
	return ok
}

func (a *app) authLXStatus(w http.ResponseWriter, r *http.Request) {
	configured := a.lxConfigured()
	reachable := false
	if configured {
		reachable = a.lxReachable(r.Context())
	}
	writeJSON(w, 200, map[string]any{
		"configured": configured, "reachable": reachable,
		"needsCurrentAdminPassword": a.lxAdminPassword() != "",
	})
}

// validateLXLogin checks credentials against a specific lxserver client.
// Admin fallback to a locally configured password is NOT applied here: setup
// must prove the new server itself accepts the login.
func validateLXLogin(ctx context.Context, client *lxClient, username, password string) (userIdentity, bool, error) {
	if username == "admin" {
		status, body, err := client.do(ctx, http.MethodPost, "/api/login", nil, map[string]string{"password": password}, "")
		if err != nil {
			return userIdentity{}, false, err
		}
		var res struct {
			Success bool `json:"success"`
		}
		_ = json.Unmarshal(body, &res)
		return userIdentity{Name: "admin", Admin: true}, status == 200 && res.Success, nil
	}
	status, body, err := client.do(ctx, http.MethodPost, "/api/user/login", nil,
		map[string]string{"username": username, "password": password}, "")
	if err != nil {
		return userIdentity{}, false, err
	}
	var res struct {
		Success  bool   `json:"success"`
		Username string `json:"username"`
		Token    string `json:"token"`
	}
	_ = json.Unmarshal(body, &res)
	if status == 200 && res.Success {
		name := res.Username
		if name == "" {
			name = username
		}
		return userIdentity{Name: name, LXToken: res.Token}, true, nil
	}
	return userIdentity{}, false, nil
}

func blockedSetupHost(client *lxClient) bool {
	host := strings.ToLower(client.base.Hostname())
	if host == "metadata.google.internal" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified()
	}
	return false
}

// rememberAdminPassword persists a proven lxserver admin password (admin
// login, or the sharing-picker prompt) so the user list and admin functions
// work later without LX_ADMIN_PASSWORD. Best effort: failure only logs.
func (a *app) rememberAdminPassword(password string) {
	if password == "" {
		return
	}
	a.lxMu.Lock()
	a.lxPasswordDefault = password
	a.lxMu.Unlock()
	if a.lxStore != nil {
		if err := a.lxStore.SavePassword(password); err != nil {
			log.Printf("洛雪管理员密码保存失败: %v", err)
		}
	}
}

func (a *app) setupLX(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Address         string `json:"address"`
		Username        string `json:"username"`
		Password        string `json:"password"`
		CurrentPassword string `json:"currentPassword"`
		Remember        bool   `json:"remember"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	dec.DisallowUnknownFields()
	if dec.Decode(&input) != nil || dec.Decode(new(any)) != io.EOF ||
		strings.TrimSpace(input.Address) == "" || strings.TrimSpace(input.Username) == "" ||
		input.Password == "" || len(input.Username) > 128 || len(input.Address) > 2048 {
		rejected(w, 400, "请填写完整。")
		return
	}
	key := "setup|" + clientIP(r)
	if a.loginRateLimited(key) {
		rejected(w, 429, "尝试过多，请 5 分钟后再试。")
		return
	}
	if a.lxConfigured() {
		adminSession := false
		if u, ok := a.currentUser(r); ok && u.Admin {
			adminSession = true
		}
		if !adminSession {
			if a.lxReachable(r.Context()) {
				a.loginFailed(key)
				rejected(w, 403, "请先以管理员登录。")
				return
			}
			if current := a.lxAdminPassword(); current == "" ||
				subtle.ConstantTimeCompare([]byte(input.CurrentPassword), []byte(current)) != 1 {
				a.loginFailed(key)
				rejected(w, 403, "重新配置需要当前洛雪管理员密码。")
				return
			}
		}
	}
	client, err := newLXClient(strings.TrimSpace(input.Address))
	if err != nil || blockedSetupHost(client) {
		rejected(w, 400, "地址无效。")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	user, ok, err := validateLXLogin(ctx, client, strings.TrimSpace(input.Username), input.Password)
	if err != nil {
		a.loginFailed(key)
		rejected(w, 502, "无法连接洛雪服务。")
		return
	}
	if !ok {
		a.loginFailed(key)
		rejected(w, 401, "账号或密码错误。")
		return
	}
	if a.lxStore != nil {
		if err := a.lxStore.Save(client.base.String()); err != nil {
			log.Printf("洛雪地址保存失败: %v", err)
			rejected(w, 500, "地址保存失败。")
			return
		}
	}
	a.lxMu.Lock()
	a.lx = client
	a.lxSaved = true
	a.lxConfiguredFlag = true
	a.lxProbeAt = time.Time{}
	a.lxMu.Unlock()
	a.revokeAllUserSessions()
	if user.Admin {
		a.rememberAdminPassword(input.Password)
	}
	a.createUserSession(w, r, user, input.Remember)
	writeJSON(w, 200, map[string]any{"ok": true, "user": user, "address": client.base.String()})
}

const authPageStyle = `*{box-sizing:border-box}body{font-family:system-ui,sans-serif;background:#f7f2e9;color:#3b2a1e;display:grid;place-items:center;min-height:100vh;margin:0;padding:24px}main{background:#fffdf8;border:1px solid #e5d9c8;border-radius:20px;width:min(920px,94vw);display:grid;grid-template-columns:1fr 1fr;overflow:hidden;box-shadow:0 16px 48px #0002}.brand{background:linear-gradient(160deg,#fdf6ec,#f3e2cd);display:flex;flex-direction:column;align-items:center;justify-content:center;gap:10px;padding:56px 40px;text-align:center}.brand img{width:168px;height:168px;mix-blend-mode:multiply}.brand h1{margin:0;font-size:34px;letter-spacing:.08em}.brand .en{color:#c65a2e;font-size:13px;letter-spacing:.35em;font-weight:600}.form-wrap{padding:52px 48px;display:flex;flex-direction:column;justify-content:center}.form-wrap h2{margin:0 0 8px;font-size:22px}label{display:block;margin:16px 0 6px;font-size:13px}input{width:100%;padding:12px;border:1px solid #d8c9b4;border-radius:9px;font-size:15px;background:#fff}input:focus{outline:2px solid #c65a2e55;border-color:#c65a2e}button{width:100%;margin-top:20px;padding:13px;border:0;border-radius:9px;background:#c65a2e;color:#fff;font-size:15px;cursor:pointer}button:hover{background:#b04e24}.remember{display:flex;align-items:center;gap:8px;margin:16px 0 0;font-size:14px;cursor:pointer}.remember input{width:auto;margin:0;accent-color:#c65a2e}button.ghost{background:none;color:#c65a2e;border:1px solid #e0c9ae}.err{color:#b3261e;min-height:18px;font-size:13px;margin:10px 0 0}.banner{display:none;background:#fdecea;border:1px solid #f2c4c0;color:#8c1d18;border-radius:9px;padding:10px;font-size:13px;margin-bottom:6px}@media(max-width:1023px){main{grid-template-columns:1fr;width:min(520px,94vw)}.brand{padding:36px 24px 8px;background:none}.brand img{width:96px;height:96px}.brand h1{font-size:26px}.form-wrap{padding:20px 36px 36px}}@media(max-width:680px){body{padding:14px}main{width:100%}.brand{padding:28px 20px 4px}.brand img{width:80px;height:80px}.form-wrap{padding:14px 22px 28px}input{font-size:16px}}.pw-wrap{position:relative;display:block}.pw-wrap input{padding-right:48px!important}.pw-eye{position:absolute;right:2px;top:50%;transform:translateY(-50%);width:44px;height:44px;min-height:44px;margin:0;padding:0;border:0;background:none;color:#8a7663;display:grid;place-items:center;cursor:pointer;border-radius:8px;touch-action:manipulation;-webkit-tap-highlight-color:transparent}.pw-eye:hover,.pw-eye:active{color:#c65a2e;background:none}.lx-auth .pw-wrap{flex:1;min-width:0}`

func (a *app) serveSetupPage(w http.ResponseWriter) {
	prefill := ""
	if client := a.lxClient(); client != nil && client.base != nil {
		prefill = html.EscapeString(client.base.String())
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>听个栗子 · 首次配置</title><link rel="icon" href="/icon.png"><style>`+authPageStyle+`</style></head><body><main><section class="brand"><img src="/icon.png" alt=""><h1>听个栗子</h1><div class="en">GEMINI NUT</div></section><section class="form-wrap"><h2>首次配置</h2><form id="f"><label>洛雪服务地址<input id="addr" type="url" value="`+prefill+`" placeholder="http://192.168.1.10:9527" required></label><label>洛雪账号<input id="u" name="username" autocomplete="username" required></label><label>洛雪密码<input id="p" name="password" type="password" autocomplete="current-password" required></label><label class="remember"><input id="rem" type="checkbox">记住我</label><p class="err" id="err"></p><button>验证并登录</button></form></section></main><script>const $=id=>document.getElementById(id);const savedUser=localStorage.getItem('tinggelizi-username')||'';const rememberUser=(u,rem)=>{if(rem)localStorage.setItem('tinggelizi-username',u);else localStorage.removeItem('tinggelizi-username')};if(savedUser){$('u').value=savedUser;$('rem').checked=true;$('p').focus()}$('f').onsubmit=async e=>{e.preventDefault();$('err').textContent='正在验证…';try{const r=await fetch('/api/setup/lx',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({address:$('addr').value,username:$('u').value,password:$('p').value,remember:$('rem').checked})});if(r.ok){rememberUser($('u').value.trim(),$('rem').checked);location.reload()}else $('err').textContent=(await r.json()).message||'配置失败'}catch{$('err').textContent='无法连接听个栗子服务'}};</script><script>(()=>{const eye='<svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M2 12s3.5-7 10-7 10 7 10 7-3.5 7-10 7-10-7-10-7Z"/><circle cx="12" cy="12" r="3"/></svg>',off='<svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M9.9 4.24A9.12 9.12 0 0 1 12 4c6.5 0 10 8 10 8a18.5 18.5 0 0 1-2.16 3.19M6.61 6.61A13.53 13.53 0 0 0 2 12s3.5 8 10 8a9.74 9.74 0 0 0 5.39-1.61"/><line x1="2" y1="2" x2="22" y2="22"/><path d="M9.88 9.88a3 3 0 1 0 4.24 4.24"/></svg>';document.querySelectorAll('input[type="password"]').forEach(inp=>{if(inp.dataset.pwToggle)return;inp.dataset.pwToggle='1';const wrap=document.createElement('span');wrap.className='pw-wrap';inp.parentNode.insertBefore(wrap,inp);wrap.appendChild(inp);const btn=document.createElement('button');btn.type='button';btn.className='pw-eye';btn.innerHTML=eye;btn.setAttribute('aria-label','显示密码');btn.setAttribute('aria-pressed','false');btn.title='显示密码';const set=show=>{inp.type=show?'text':'password';btn.innerHTML=show?off:eye;btn.setAttribute('aria-label',show?'隐藏密码':'显示密码');btn.title=show?'隐藏密码':'显示密码';btn.setAttribute('aria-pressed',String(show))};inp._pwReset=()=>set(false);btn.addEventListener('click',e=>{e.preventDefault();e.stopPropagation();set(inp.type==='password');inp.focus()});wrap.appendChild(btn)})})();</script></body></html>`)
}

func serveLoginPage(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, `<!doctype html><html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>听个栗子 · 登录</title><link rel="icon" href="/icon.png"><style>`+authPageStyle+`</style></head><body><main><section class="brand"><img src="/icon.png" alt=""><h1>听个栗子</h1><div class="en">GEMINI NUT</div></section><section class="form-wrap"><h2>登录</h2><div class="banner" id="banner">无法连接洛雪服务</div><form id="f"><label>账号<input id="u" name="username" autocomplete="username" required></label><label>密码<input id="p" name="password" type="password" autocomplete="current-password" required></label><label class="remember"><input id="rem" type="checkbox">记住我</label><p class="err" id="err"></p><button>登录</button></form><button class="ghost" id="reconf-toggle" type="button">重新配置</button><form id="rf" hidden><label>新的洛雪服务地址<input id="raddr" type="url" placeholder="http://192.168.1.10:9527" required></label><label>洛雪账号<input id="ru" name="username" autocomplete="username" required></label><label>洛雪密码<input id="rp" name="password" type="password" autocomplete="current-password" required></label><label class="remember"><input id="rrem" type="checkbox">记住我</label><label id="rcur-wrap" hidden>当前洛雪管理员密码<input id="rcur" type="password" autocomplete="off"></label><p class="err" id="rerr"></p><button>验证并登录</button></form></section></main><script>const $=id=>document.getElementById(id);const revokedNotice=sessionStorage.getItem('tinggelizi-revoked');if(revokedNotice){sessionStorage.removeItem('tinggelizi-revoked');$('err').textContent=revokedNotice}const savedUser=localStorage.getItem('tinggelizi-username')||'';const rememberUser=(u,rem)=>{if(rem)localStorage.setItem('tinggelizi-username',u);else localStorage.removeItem('tinggelizi-username')};if(savedUser){$('u').value=savedUser;$('ru').value=savedUser;$('rem').checked=true;$('rrem').checked=true;$('p').focus()}let needsCur=false;fetch('/api/auth/lx-status').then(r=>r.json()).then(d=>{needsCur=!!d.needsCurrentAdminPassword;$('rcur-wrap').hidden=!needsCur;if(d.configured&&!d.reachable){$('banner').style.display='block';$('rf').hidden=false}}).catch(()=>{});$('reconf-toggle').onclick=()=>{$('rf').hidden=!$('rf').hidden};$('f').onsubmit=async e=>{e.preventDefault();try{const r=await fetch('/api/auth/login',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({username:$('u').value,password:$('p').value,remember:$('rem').checked})});if(r.ok){rememberUser($('u').value.trim(),$('rem').checked);location.reload()}else{const d=await r.json();$('err').textContent=d.message||'登录失败';if(r.status===502){$('banner').style.display='block';$('rf').hidden=false}}}catch{$('err').textContent='无法连接听个栗子服务'}};$('rf').onsubmit=async e=>{e.preventDefault();$('rerr').textContent='正在验证…';try{const r=await fetch('/api/setup/lx',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({address:$('raddr').value,username:$('ru').value,password:$('rp').value,currentPassword:$('rcur').value,remember:$('rrem').checked})});if(r.ok){rememberUser($('ru').value.trim(),$('rrem').checked);location.reload()}else $('rerr').textContent=(await r.json()).message||'重新配置失败'}catch{$('rerr').textContent='无法连接听个栗子服务'}};</script><script>(()=>{const eye='<svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M2 12s3.5-7 10-7 10 7 10 7-3.5 7-10 7-10-7-10-7Z"/><circle cx="12" cy="12" r="3"/></svg>',off='<svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M9.9 4.24A9.12 9.12 0 0 1 12 4c6.5 0 10 8 10 8a18.5 18.5 0 0 1-2.16 3.19M6.61 6.61A13.53 13.53 0 0 0 2 12s3.5 8 10 8a9.74 9.74 0 0 0 5.39-1.61"/><line x1="2" y1="2" x2="22" y2="22"/><path d="M9.88 9.88a3 3 0 1 0 4.24 4.24"/></svg>';document.querySelectorAll('input[type="password"]').forEach(inp=>{if(inp.dataset.pwToggle)return;inp.dataset.pwToggle='1';const wrap=document.createElement('span');wrap.className='pw-wrap';inp.parentNode.insertBefore(wrap,inp);wrap.appendChild(inp);const btn=document.createElement('button');btn.type='button';btn.className='pw-eye';btn.innerHTML=eye;btn.setAttribute('aria-label','显示密码');btn.setAttribute('aria-pressed','false');btn.title='显示密码';const set=show=>{inp.type=show?'text':'password';btn.innerHTML=show?off:eye;btn.setAttribute('aria-label',show?'隐藏密码':'显示密码');btn.title=show?'隐藏密码':'显示密码';btn.setAttribute('aria-pressed',String(show))};inp._pwReset=()=>set(false);btn.addEventListener('click',e=>{e.preventDefault();e.stopPropagation();set(inp.type==='password');inp.focus()});wrap.appendChild(btn)})})();</script></body></html>`)
}
