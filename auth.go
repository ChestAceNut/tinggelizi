package main

// Login accounts come from lxserver user management (XCQ0607/lxserver):
//   POST /api/user/login {username,password} -> {success,token,username}
//   POST /api/login {password}               -> admin (username "admin")
//   GET  /api/users (x-frontend-auth: admin password) -> user list
// lxserver has no self-service change-password API. Normal users are updated
// through PUT /api/users with the server-side admin password after their old
// password is verified by login; admin uses POST /api/config admin.password.
// No registration here. Speaker bindings are server-side SSOT in DATA_DIR.

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const userCookie = "tinggelizi_user"

type userIdentity struct {
	Name  string `json:"name"`
	Admin bool   `json:"admin"`
	// LXToken is the lxserver user session token from login; it lets this
	// user manage their own custom sources and resolve through them.
	// Server-side only: never serialized to the browser.
	LXToken string `json:"-"`
}
type userSession struct {
	user     userIdentity
	expires  time.Time
	remember bool
	// checkedAt is the last lxserver revalidation attempt (login counts);
	// strikes counts consecutive definitive token rejections.
	checkedAt time.Time
	strikes   int
}

// Persisted form of a remembered session. The map key is SHA-256(token);
// the raw token only ever lives in the browser's HttpOnly cookie.
type persistedUserSession struct {
	User     userIdentity `json:"user"`
	LXToken  string       `json:"lxToken,omitempty"`
	Expires  int64        `json:"expires"`
	Remember bool         `json:"remember"`
}

const (
	rememberSessionTTL = 30 * 24 * time.Hour
	shortSessionTTL    = 12 * time.Hour
)

// Sessions are revalidated against lxserver at most this often, in the
// background, so a deleted/disabled account or a password change logs
// the user out here too without a lxserver round trip per request.
var sessionRevalidateInterval = time.Minute

func sessionTokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func (a *app) userSessionPath() string {
	if a.lxStore == nil || a.lxStore.path == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(a.lxStore.path), "user-sessions.enc")
}

// ensureUserSessionsLocked loads remembered sessions once (restart keeps
// login). Caller holds authMu. SSOT: this map + encrypted file for
// remembered sessions; short sessions are memory-only.
func (a *app) ensureUserSessionsLocked() {
	if a.userSessions == nil {
		a.userSessions = map[string]userSession{}
	}
	if a.userSessionsLoaded {
		return
	}
	a.userSessionsLoaded = true
	path := a.userSessionPath()
	if path == "" {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	plain, err := decryptBytes(filepath.Join(filepath.Dir(path), ".tinggelizi-key"), raw)
	if err != nil {
		log.Printf("记住我会话读取失败: %v", err)
		return
	}
	var saved map[string]persistedUserSession
	if json.Unmarshal(plain, &saved) != nil {
		return
	}
	now := time.Now()
	for hash, s := range saved {
		exp := time.Unix(s.Expires, 0)
		if s.Remember && s.User.Name != "" && now.Before(exp) {
			if _, exists := a.userSessions[hash]; !exists {
				u := s.User
				u.LXToken = s.LXToken
				a.userSessions[hash] = userSession{user: u, expires: exp, remember: true}
			}
		}
	}
}

// saveUserSessionsLocked persists remembered sessions (hashed token keys,
// AES-GCM encrypted file 0600). Caller holds authMu.
func (a *app) saveUserSessionsLocked() {
	path := a.userSessionPath()
	if path == "" {
		return
	}
	saved := map[string]persistedUserSession{}
	now := time.Now()
	for hash, s := range a.userSessions {
		if s.remember && now.Before(s.expires) {
			saved[hash] = persistedUserSession{User: s.user, LXToken: s.user.LXToken, Expires: s.expires.Unix(), Remember: true}
		}
	}
	if len(saved) == 0 {
		_ = os.Remove(path)
		return
	}
	plain, err := json.Marshal(saved)
	if err == nil {
		var enc []byte
		enc, err = encryptBytes(filepath.Join(filepath.Dir(path), ".tinggelizi-key"), plain)
		if err == nil {
			err = fileCredentialStore{path: path}.Save(enc)
		}
	}
	if err != nil {
		log.Printf("记住我会话保存失败: %v", err)
	}
}

func secureRequest(r *http.Request) bool {
	return r != nil && (r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"))
}

type speakerBinding struct {
	Owner  string   `json:"owner"`
	Shared []string `json:"shared,omitempty"`
	// Last-known identity of the bound speaker. Bindings are the durable
	// owner, so the device stays visible (offline) across restarts and
	// Xiaomi outages instead of vanishing until device_list recovers.
	// Live network fields are never persisted here.
	Name     string `json:"name,omitempty"`
	Hardware string `json:"hardware,omitempty"`
	Model    string `json:"model,omitempty"`
	MAC      string `json:"mac,omitempty"`
}
type bindingStore struct {
	mu   sync.Mutex
	path string
	data map[string]speakerBinding
}

func newBindingStore(path string) *bindingStore {
	b := &bindingStore{path: path, data: map[string]speakerBinding{}}
	if raw, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(raw, &b.data)
		if b.data == nil {
			b.data = map[string]speakerBinding{}
		}
	}
	return b
}
func (b *bindingStore) saveLocked() error {
	if b.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(b.path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(b.data, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(b.path), "bindings-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if _, err = tmp.Write(raw); err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	_ = os.Chmod(name, 0o600)
	return os.Rename(name, b.path)
}
func (b *bindingStore) get(id string) (speakerBinding, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	v, ok := b.data[id]
	v.Shared = append([]string(nil), v.Shared...)
	return v, ok
}

func (b *bindingStore) all() map[string]speakerBinding {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]speakerBinding, len(b.data))
	for id, v := range b.data {
		v.Shared = append([]string(nil), v.Shared...)
		out[id] = v
	}
	return out
}

// remember refreshes last-known identity for already-bound speakers from
// a successful device sync. Unbound devices are not persisted.
func (b *bindingStore) remember(devices []speaker) {
	b.mu.Lock()
	defer b.mu.Unlock()
	changed := false
	for _, d := range devices {
		v, ok := b.data[d.ID]
		if !ok {
			continue
		}
		next := v
		if d.Name != "" {
			next.Name = d.Name
		}
		if d.Hardware != "" {
			next.Hardware = d.Hardware
		}
		if d.Model != "" {
			next.Model = d.Model
		}
		if d.MAC != "" {
			next.MAC = d.MAC
		}
		if next.Name != v.Name || next.Hardware != v.Hardware || next.Model != v.Model || next.MAC != v.MAC {
			b.data[d.ID] = next
			changed = true
		}
	}
	if changed {
		if err := b.saveLocked(); err != nil {
			log.Printf("mihome binding identity save failed: %v", err)
		}
	}
}

// placeholders returns bound speakers as unknown-presence identity-only entries.
func (b *bindingStore) placeholders() []speaker {
	all := b.all()
	out := make([]speaker, 0, len(all))
	for id, v := range all {
		name := v.Name
		if name == "" {
			name = "小爱音箱"
		}
		out = append(out, speaker{ID: id, Name: name, Hardware: v.Hardware, Model: v.Model, MAC: v.MAC, Presence: ""})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (b *bindingStore) any() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.data) > 0
}
func (b *bindingStore) userInvolved(name string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, v := range b.data {
		if v.Owner == name {
			return true
		}
		for _, shared := range v.Shared {
			if shared == name {
				return true
			}
		}
	}
	return false
}
func (b *bindingStore) set(id string, v *speakerBinding) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	old, had := b.data[id]
	if v == nil {
		delete(b.data, id)
	} else {
		b.data[id] = *v
	}
	if err := b.saveLocked(); err != nil {
		if had {
			b.data[id] = old
		} else {
			delete(b.data, id)
		}
		return err
	}
	return nil
}

// bindUnbound binds every listed device that has no binding yet to
// owner (default unshared), in one save. Devices already bound to
// anyone are left untouched: auto-bind never steals a binding.
func (b *bindingStore) bindUnbound(ids []string, owner string) []string {
	if owner == "" {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var added []string
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, ok := b.data[id]; ok {
			continue
		}
		b.data[id] = speakerBinding{Owner: owner}
		added = append(added, id)
	}
	if len(added) == 0 {
		return nil
	}
	if err := b.saveLocked(); err != nil {
		for _, id := range added {
			delete(b.data, id)
		}
		log.Printf("mihome auto-bind save failed: %v", err)
		return nil
	}
	return added
}

// autoBindOwnSpeakers binds the unbound speakers in this user's own
// MiHome account to that user. Caller holds s.mu (or is initializing
// an unpublished restored session).
func (a *app) autoBindOwnSpeakers(s *browserSession) {
	if s.owner == "" || s.auth == nil {
		return
	}
	ids := make([]string, 0, len(s.state.Devices))
	for _, d := range s.state.Devices {
		ids = append(ids, d.ID)
	}
	if added := a.bindings().bindUnbound(ids, s.owner); len(added) > 0 {
	}
}

func (a *app) bindings() *bindingStore {
	a.authMu.Lock()
	defer a.authMu.Unlock()
	if a.bindingStore == nil {
		dir := "."
		if a.lxStore != nil && a.lxStore.path != "" {
			dir = filepath.Dir(a.lxStore.path)
		}
		a.bindingStore = newBindingStore(filepath.Join(dir, "speaker-bindings.json"))
	}
	return a.bindingStore
}

// canAccess: owner, shared users, admin. Unbound speakers are visible for
// claiming but NOT controllable until bound.
func (a *app) canAccess(u userIdentity, deviceID string) bool {
	if deviceID == "" {
		return false
	}
	b, ok := a.bindings().get(deviceID)
	if !ok {
		return false
	}
	if u.Admin {
		return true
	}
	if b.Owner == u.Name {
		return true
	}
	for _, s := range b.Shared {
		if s == u.Name {
			return true
		}
	}
	return false
}

func (a *app) currentUser(r *http.Request) (userIdentity, bool) {
	c, err := r.Cookie(userCookie)
	if err != nil || c.Value == "" {
		return userIdentity{}, false
	}
	a.authMu.Lock()
	defer a.authMu.Unlock()
	a.ensureUserSessionsLocked()
	hash := sessionTokenHash(c.Value)
	s, ok := a.userSessions[hash]
	if !ok || time.Now().After(s.expires) {
		if ok {
			delete(a.userSessions, hash)
			a.saveUserSessionsLocked()
		}
		return userIdentity{}, false
	}
	if time.Since(s.checkedAt) >= sessionRevalidateInterval {
		// Stamp before unlocking so parallel requests don't stampede
		// lxserver; the check itself runs off the request path.
		s.checkedAt = time.Now()
		a.userSessions[hash] = s
		go a.revalidateUserSession(hash, s.user)
	}
	return s.user, true
}

// revalidateUserSession asks lxserver whether this account still exists
// and is still usable. Only a definitive answer revokes the session:
// lxserver unreachable, a 5xx, or a garbled reply keeps the user logged
// in and the next interval retries.
func (a *app) revalidateUserSession(hash string, user userIdentity) {
	client := a.lxClient()
	if client == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	invalid, strike := a.lxAccountInvalid(ctx, client, user)
	if !invalid && !strike {
		a.authMu.Lock()
		if s, ok := a.userSessions[hash]; ok && s.strikes != 0 {
			s.strikes = 0
			a.userSessions[hash] = s
		}
		a.authMu.Unlock()
		return
	}
	a.authMu.Lock()
	defer a.authMu.Unlock()
	a.ensureUserSessionsLocked()
	if strike && !invalid {
		// A rejected lx token can also mean lxserver restarted (its
		// sessions are in-memory). Require a second rejection one
		// interval later before logging the user out.
		if s, ok := a.userSessions[hash]; ok {
			s.strikes++
			if s.strikes < 2 {
				a.userSessions[hash] = s
				return
			}
		} else {
			return
		}
	}
	// Revoke every session of this account, remembered ones included,
	// and leave a tombstone so the browser gets a clear notice.
	if a.revokedSessions == nil {
		a.revokedSessions = map[string]time.Time{}
	}
	now := time.Now()
	for h, s := range a.userSessions {
		if s.user.Name == user.Name && s.user.Admin == user.Admin {
			delete(a.userSessions, h)
			a.revokedSessions[h] = now.Add(time.Hour)
		}
	}
	for h, exp := range a.revokedSessions {
		if now.After(exp) {
			delete(a.revokedSessions, h)
		}
	}
	a.saveUserSessionsLocked()
	log.Printf("洛雪账号 %s 已失效，自动下线", user.Name)
}

// lxAccountInvalid reports (invalid, strike): invalid is definitive
// (account deleted/disabled, admin password changed); strike is a
// rejected user token (deleted, password changed, or lxserver restart).
// Anything inconclusive returns (false, false).
func (a *app) lxAccountInvalid(ctx context.Context, client *lxClient, user userIdentity) (bool, bool) {
	if user.Admin {
		password := a.lxAdminPassword()
		if password == "" {
			return false, false
		}
		_, ok, err := validateLXLogin(ctx, client, "admin", password)
		return err == nil && !ok, false
	}
	// With the admin password saved, the user list is definitive for
	// deleted/disabled. Without it, fall through to the token check.
	if password := a.lxAdminPassword(); password != "" {
		status, body, err := client.do(ctx, http.MethodGet, "/api/users", nil, nil, password)
		if err == nil && status == 200 {
			var users []struct {
				Name     string `json:"name"`
				Disabled bool   `json:"disabled"`
			}
			if json.Unmarshal(body, &users) == nil {
				for _, u := range users {
					if u.Name == user.Name {
						if u.Disabled {
							return true, false
						}
						goto token
					}
				}
				return true, false // deleted in lxserver
			}
		}
		// Inconclusive list (stale admin password, 5xx): token decides.
	}
token:
	if user.LXToken == "" {
		return false, false
	}
	status, body, err := client.doAs(ctx, http.MethodGet, "/api/user/auth/verify", nil, nil, "", user.Name, user.LXToken)
	if err != nil || status != 200 {
		return false, false
	}
	var res struct {
		Valid    bool   `json:"valid"`
		Username string `json:"username"`
	}
	if json.Unmarshal(body, &res) != nil {
		return false, false
	}
	if res.Valid && res.Username == user.Name {
		return false, false
	}
	return false, true
}

func (a *app) requireUser(w http.ResponseWriter, r *http.Request) (userIdentity, bool) {
	u, ok := a.currentUser(r)
	if !ok {
		rejected(w, http.StatusUnauthorized, "请先登录。")
	}
	return u, ok
}
func (a *app) requireAdmin(w http.ResponseWriter, r *http.Request) (userIdentity, bool) {
	u, ok := a.requireUser(w, r)
	if ok && !u.Admin {
		rejected(w, http.StatusForbidden, "仅管理员可操作。")
		return u, false
	}
	return u, ok
}

// lxValidate checks credentials against the configured lxserver. Admin
// fallback: if an admin password is configured (env or saved) and matches,
// admin login works even when lxserver is unreachable (avoids lockout).
func (a *app) lxValidate(ctx context.Context, username, password string) (userIdentity, bool, error) {
	if username == "admin" {
		if current := a.lxAdminPassword(); current != "" &&
			subtle.ConstantTimeCompare([]byte(password), []byte(current)) == 1 {
			return userIdentity{Name: "admin", Admin: true}, true, nil
		}
	}
	client := a.lxClient()
	if client == nil {
		return userIdentity{}, false, errLXUnconfigured
	}
	return validateLXLogin(ctx, client, username, password)
}

var errLXUnconfigured = &simpleError{"洛雪服务尚未配置。"}

func (a *app) lxUserNames(ctx context.Context) ([]string, error) {
	password := a.lxAdminPassword()
	if password == "" {
		return nil, errNoAdminPassword
	}
	status, body, err := a.lxClient().do(ctx, http.MethodGet, "/api/users", nil, nil, password)
	if err != nil {
		return nil, err
	}
	if status != 200 {
		return nil, lxError(status, body)
	}
	var users []struct {
		Name     string `json:"name"`
		Disabled bool   `json:"disabled"`
	}
	if json.Unmarshal(body, &users) != nil {
		return nil, errBadLXReply
	}
	// lxserver's user list may itself contain an "admin" entry; dedupe
	// so the sharing picker never shows the same account twice.
	names := []string{"admin"}
	seen := map[string]bool{"admin": true}
	for _, u := range users {
		name := strings.TrimSpace(u.Name)
		if name != "" && name != "_open" && !u.Disabled && !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	sort.Strings(names[1:])
	return names, nil
}

var errNoAdminPassword = &simpleError{"需要洛雪管理员密码。"}
var errBadLXReply = &simpleError{"洛雪用户列表响应无效。"}

type simpleError struct{ s string }

func (e *simpleError) Error() string { return e.s }

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (a *app) loginRateLimited(key string) bool { return a.rateLimited(key, 10) }
func (a *app) rateLimited(key string, limit int) bool {
	a.authMu.Lock()
	defer a.authMu.Unlock()
	if a.loginAttempts == nil {
		a.loginAttempts = map[string][]time.Time{}
	}
	now := time.Now()
	if len(a.loginAttempts) > 4096 {
		for k, ts := range a.loginAttempts {
			fresh := false
			for _, t := range ts {
				if now.Sub(t) < 5*time.Minute {
					fresh = true
				}
			}
			if !fresh {
				delete(a.loginAttempts, k)
			}
		}
	}
	kept := a.loginAttempts[key][:0]
	for _, t := range a.loginAttempts[key] {
		if now.Sub(t) < 5*time.Minute {
			kept = append(kept, t)
		}
	}
	a.loginAttempts[key] = kept
	return len(kept) >= limit
}
func (a *app) loginFailed(key string) {
	a.authMu.Lock()
	defer a.authMu.Unlock()
	if a.loginAttempts == nil {
		a.loginAttempts = map[string][]time.Time{}
	}
	a.loginAttempts[key] = append(a.loginAttempts[key], time.Now())
}

func (a *app) rateAllowed(key string, limit int) bool {
	a.authMu.Lock()
	defer a.authMu.Unlock()
	if a.loginAttempts == nil {
		a.loginAttempts = map[string][]time.Time{}
	}
	now := time.Now()
	kept := a.loginAttempts[key][:0]
	for _, t := range a.loginAttempts[key] {
		if now.Sub(t) < 5*time.Minute {
			kept = append(kept, t)
		}
	}
	if len(kept) >= limit {
		a.loginAttempts[key] = kept
		return false
	}
	a.loginAttempts[key] = append(kept, now)
	return true
}

func (a *app) authLogin(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Username string `json:"username"`
		Password string `json:"password"`
		Remember bool   `json:"remember"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if dec.Decode(&input) != nil || dec.Decode(new(any)) != io.EOF ||
		strings.TrimSpace(input.Username) == "" || input.Password == "" || len(input.Username) > 128 {
		rejected(w, 400, "请输入洛雪账号和密码。")
		return
	}
	username := strings.TrimSpace(input.Username)
	key := clientIP(r) + "|" + username
	if a.loginRateLimited(key) {
		rejected(w, 429, "登录尝试过多，请 5 分钟后再试。")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	user, ok, err := a.lxValidate(ctx, username, input.Password)
	if err != nil {
		rejected(w, 502, "无法连接洛雪服务。")
		return
	}
	if !ok {
		a.loginFailed(key)
		rejected(w, 401, "账号或密码错误。")
		return
	}
	if user.Admin {
		// Proven admin password: keep server-side for the sharing user
		// list and admin functions, so LX_ADMIN_PASSWORD is optional.
		a.rememberAdminPassword(input.Password)
	}
	a.createUserSession(w, r, user, input.Remember)
	writeJSON(w, 200, map[string]any{"ok": true, "user": user})
}

// createUserSession: remember=true -> 30d persistent cookie + persisted
// (hashed, encrypted) server session surviving restart. remember=false ->
// browser-session cookie (no MaxAge/Expires), 12h server expiry, memory
// only. The password is never stored anywhere by this app.
func (a *app) createUserSession(w http.ResponseWriter, r *http.Request, user userIdentity, remember bool) {
	token := randomHex(32)
	ttl := shortSessionTTL
	if remember {
		ttl = rememberSessionTTL
	}
	expires := time.Now().Add(ttl)
	a.authMu.Lock()
	a.ensureUserSessionsLocked()
	a.userSessions[sessionTokenHash(token)] = userSession{user: user, expires: expires, remember: remember, checkedAt: time.Now()}
	if remember {
		a.saveUserSessionsLocked()
	}
	a.authMu.Unlock()
	cookie := &http.Cookie{Name: userCookie, Value: token, Path: "/",
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: secureRequest(r)}
	if remember {
		cookie.MaxAge = int(rememberSessionTTL / time.Second)
		cookie.Expires = expires
	}
	http.SetCookie(w, cookie)
}

func (a *app) authLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(userCookie); err == nil {
		a.authMu.Lock()
		a.ensureUserSessionsLocked()
		delete(a.userSessions, sessionTokenHash(c.Value))
		a.saveUserSessionsLocked()
		a.authMu.Unlock()
	}
	http.SetCookie(w, &http.Cookie{Name: userCookie, Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: secureRequest(r)})
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (a *app) authMe(w http.ResponseWriter, r *http.Request) {
	u, ok := a.currentUser(r)
	if !ok {
		if c, err := r.Cookie(userCookie); err == nil && c.Value != "" {
			a.authMu.Lock()
			exp, revoked := a.revokedSessions[sessionTokenHash(c.Value)]
			a.authMu.Unlock()
			if revoked && time.Now().Before(exp) {
				http.SetCookie(w, &http.Cookie{Name: userCookie, Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: secureRequest(r)})
				writeJSON(w, 401, map[string]any{"message": "洛雪账号已失效，已自动下线，请重新登录。", "revoked": true})
				return
			}
		}
		rejected(w, 401, "未登录。")
		return
	}
	writeJSON(w, 200, map[string]any{"user": u})
}

func (a *app) authUsers(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.requireUser(w, r); !ok {
		return
	}
	names, err := a.lxUserNames(r.Context())
	if err != nil {
		if err == errNoAdminPassword {
			writeJSON(w, 409, map[string]any{"message": err.Error(), "needsAdminPassword": true})
			return
		}
		rejected(w, 502, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"users": names})
}

// authAdminPassword collects the lxserver admin password on demand (sharing
// picker / admin functions), validates it against lxserver, and saves it
// server-side. Any logged-in user who knows it may supply it.
func (a *app) authAdminPassword(w http.ResponseWriter, r *http.Request) {
	if _, ok := a.requireUser(w, r); !ok {
		return
	}
	var input struct {
		Password string `json:"password"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if dec.Decode(&input) != nil || dec.Decode(new(any)) != io.EOF || input.Password == "" {
		rejected(w, 400, "请输入洛雪管理员密码。")
		return
	}
	key := "adminpw|" + clientIP(r)
	if a.loginRateLimited(key) {
		rejected(w, 429, "尝试过多，请 5 分钟后再试。")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	_, ok, err := validateLXLogin(ctx, a.lxClient(), "admin", input.Password)
	if err != nil {
		a.loginFailed(key)
		rejected(w, 502, "无法连接洛雪服务验证管理员密码。")
		return
	}
	if !ok {
		a.loginFailed(key)
		rejected(w, 401, "洛雪管理员密码错误。")
		return
	}
	a.rememberAdminPassword(input.Password)
	names, err := a.lxUserNames(ctx)
	if err != nil {
		rejected(w, 502, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "users": names})
}

func lxSuccess(status int, body []byte) bool {
	if status != http.StatusOK {
		return false
	}
	var res struct {
		Success *bool `json:"success"`
	}
	if json.Unmarshal(body, &res) != nil || res.Success == nil {
		return true
	}
	return *res.Success
}

func (a *app) revokeOtherUserSessions(currentToken string, user userIdentity) {
	a.authMu.Lock()
	defer a.authMu.Unlock()
	a.ensureUserSessionsLocked()
	currentHash := sessionTokenHash(currentToken)
	for hash, session := range a.userSessions {
		if hash != currentHash && session.user.Name == user.Name && session.user.Admin == user.Admin {
			delete(a.userSessions, hash)
		}
	}
	a.saveUserSessionsLocked()
}

// authChangePassword changes the signed-in lxserver account password. The
// browser never receives the server-side admin password. Normal accounts
// need that password only as the lxserver admin API credential; when it is
// not saved yet the client is asked for it once (needsAdminPassword) and it
// is validated and remembered server-side, exactly like the sharing picker.
func (a *app) revokeAllUserSessions() {
	a.authMu.Lock()
	defer a.authMu.Unlock()
	a.ensureUserSessionsLocked()
	a.userSessions = map[string]userSession{}
	a.saveUserSessionsLocked()
}

func (a *app) authChangePassword(w http.ResponseWriter, r *http.Request) {
	user, ok := a.requireUser(w, r)
	if !ok {
		return
	}
	var input struct {
		OldPassword     string `json:"oldPassword"`
		NewPassword     string `json:"newPassword"`
		ConfirmPassword string `json:"confirmPassword"`
		AdminPassword   string `json:"adminPassword"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	dec.DisallowUnknownFields()
	if dec.Decode(&input) != nil || dec.Decode(new(any)) != io.EOF ||
		input.OldPassword == "" || input.NewPassword == "" || input.ConfirmPassword == "" ||
		len(input.OldPassword) > 256 || len(input.NewPassword) > 256 || len(input.AdminPassword) > 256 {
		rejected(w, 400, "请填写完整。")
		return
	}
	if len([]rune(input.NewPassword)) < 6 {
		rejected(w, 400, "新密码至少 6 位。")
		return
	}
	if input.NewPassword != input.ConfirmPassword {
		rejected(w, 400, "两次新密码不一致。")
		return
	}
	if subtle.ConstantTimeCompare([]byte(input.NewPassword), []byte(input.OldPassword)) == 1 {
		rejected(w, 400, "新密码不能与旧密码相同。")
		return
	}
	key := "changepw|" + clientIP(r) + "|" + user.Name
	if a.loginRateLimited(key) {
		rejected(w, 429, "修改密码尝试过多，请 5 分钟后再试。")
		return
	}
	client := a.lxClient()
	if client == nil {
		rejected(w, 502, "洛雪服务尚未配置。")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	// Always prove the old password against lxserver itself. In particular,
	// the local admin fallback used for login must not authorize a change
	// when lxserver disagrees or is unreachable.
	verified, valid, err := validateLXLogin(ctx, client, user.Name, input.OldPassword)
	if err != nil {
		rejected(w, 502, "无法连接洛雪服务。")
		return
	}
	if !valid || verified.Name != user.Name || verified.Admin != user.Admin {
		a.loginFailed(key)
		rejected(w, 401, "旧密码错误。")
		return
	}

	if user.Admin {
		status, body, err := client.do(ctx, http.MethodPost, "/api/config", nil,
			map[string]string{"admin.password": input.NewPassword}, input.OldPassword)
		if err != nil {
			rejected(w, 502, "无法连接洛雪服务修改管理员密码。")
			return
		}
		if !lxSuccess(status, body) {
			a.loginFailed(key)
			rejected(w, 502, "修改失败。")
			return
		}
		// Keep the single server-side copy in sync (saved file wins over
		// any LX_ADMIN_PASSWORD seed on restart).
		a.rememberAdminPassword(input.NewPassword)
	} else {
		adminPassword := input.AdminPassword
		supplied := adminPassword != ""
		if !supplied {
			adminPassword = a.lxAdminPassword()
		}
		if adminPassword == "" {
			writeJSON(w, http.StatusConflict, map[string]any{
				"message":            "需要洛雪管理员密码。",
				"needsAdminPassword": true,
			})
			return
		}
		if supplied {
			_, validAdmin, err := validateLXLogin(ctx, client, "admin", adminPassword)
			if err != nil {
				rejected(w, 502, "无法连接洛雪服务验证管理员密码。")
				return
			}
			if !validAdmin {
				a.loginFailed(key)
				rejected(w, 401, "洛雪管理员密码错误。")
				return
			}
		}
		status, body, err := client.do(ctx, http.MethodPut, "/api/users", nil,
			map[string]string{"name": user.Name, "password": input.NewPassword}, adminPassword)
		if err != nil {
			rejected(w, 502, "无法连接洛雪服务修改密码。")
			return
		}
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			// Saved admin password is stale (changed elsewhere): ask again
			// instead of failing opaquely. Do not reveal the saved value.
			writeJSON(w, http.StatusConflict, map[string]any{
				"message":            "洛雪管理员密码已失效，请重新输入。",
				"needsAdminPassword": true,
			})
			return
		}
		if !lxSuccess(status, body) {
			a.loginFailed(key)
			rejected(w, 502, "修改失败。")
			return
		}
		if supplied {
			a.rememberAdminPassword(adminPassword)
		}
	}

	// Confirm lxserver accepts the new password before reporting success.
	_, valid, err = validateLXLogin(ctx, client, user.Name, input.NewPassword)
	if err != nil || !valid {
		rejected(w, 502, "新密码验证未通过，请重新登录。")
		return
	}
	currentToken := ""
	if c, err := r.Cookie(userCookie); err == nil {
		currentToken = c.Value
	}
	a.revokeOtherUserSessions(currentToken, user)
	writeJSON(w, 200, map[string]any{"ok": true, "message": "密码已修改。"})
}

// annotate + filter devices for a user: bound speakers only owner/shared/admin
// see full info; unbound visible to all logged-in users for claiming (no
// network details); bound to others are hidden entirely.
func (a *app) visibleDevices(u userIdentity, devices []speaker, ownIDs ...map[string]bool) []speaker {
	out := []speaker{}
	for _, d := range devices {
		b, bound := a.bindings().get(d.ID)
		if !bound {
			d.Owner, d.SharedWith = "", nil
			if !u.Admin && !(len(ownIDs) > 0 && ownIDs[0][d.ID]) {
				d.IP, d.MAC, d.SSID, d.Signal = "", "", "", ""
			}
			out = append(out, d)
			continue
		}
		if !a.canAccess(u, d.ID) {
			continue
		}
		d.Owner = b.Owner
		d.Accessible = true
		if u.Admin || b.Owner == u.Name {
			d.SharedWith = b.Shared
		}
		out = append(out, d)
	}
	return out
}

func (s *browserSession) snapshotFor(a *app, u userIdentity) accountState {
	state := s.accountSnapshot()
	// Merge own MiHome devices with bound speakers from other accounts
	// that are shared with (or owned by) this user.
	a.mu.Lock()
	accounts := make([]*browserSession, 0, len(a.sessions))
	for _, other := range a.sessions {
		if other != s {
			accounts = append(accounts, other)
		}
	}
	a.mu.Unlock()
	merged := append([]speaker(nil), state.Devices...)
	seen := map[string]bool{}
	for _, d := range merged {
		seen[d.ID] = true
	}
	for _, other := range accounts {
		other.mu.Lock()
		devices := freshPresence(other.state.Devices, other.devicesSyncedAt, time.Now())
		other.mu.Unlock()
		for _, d := range devices {
			if seen[d.ID] {
				continue
			}
			if b, bound := a.bindings().get(d.ID); bound && a.canAccess(u, d.ID) {
				_ = b
				merged = append(merged, d)
				seen[d.ID] = true
			}
		}
	}
	// Bound speakers remain visible offline even when no MiHome session
	// currently has a device snapshot (restart, Xiaomi outage, expired
	// login). Binding store owns identity; live state stays server sync.
	for _, d := range a.bindings().placeholders() {
		if !seen[d.ID] && a.canAccess(u, d.ID) {
			merged = append(merged, d)
			seen[d.ID] = true
		}
	}
	ownIDs := map[string]bool{}
	for _, d := range state.Devices {
		ownIDs[d.ID] = true
	}
	state.Devices = a.visibleDevices(u, merged, ownIDs)
	state.Selected = a.selectedDevice(u)
	if state.Selected == "" && s.state.Selected != "" && a.canAccess(u, s.state.Selected) {
		// Last selected (persisted on the owner's session) seeds the
		// per-user selection so both copies agree after a restart.
		state.Selected = s.state.Selected
		a.setSelectedDevice(u, state.Selected)
	}
	// Exactly one accessible (bound + owner/shared/admin) speaker:
	// select it by default, no manual click. Multiple accessible
	// speakers keep the manual/last selection above.
	accessible := []speaker{}
	for _, d := range state.Devices {
		if d.Owner != "" && a.canAccess(u, d.ID) {
			accessible = append(accessible, d)
		}
	}
	if len(accessible) == 1 && state.Selected != accessible[0].ID {
		state.Selected = accessible[0].ID
		a.setSelectedDevice(u, state.Selected)
		if accessible[0].Owner == u.Name && s.owner == u.Name && s.auth != nil && s.state.Selected != state.Selected {
			// Own speaker: apply to the controlling session too, like
			// a manual select, so voice/queue/control work at once.
			// Shared speakers sync on first use (media/online push),
			// without hijacking the owner's session from a snapshot.
			s.selectSpeaker(state.Selected)
			a.maybeStartVoice(s)
			a.mu.Lock()
			a.saveCredentials(s)
			a.mu.Unlock()
		}
	}
	// Shared speaker: voice takeover lives on the binding owner's
	// account, so report that session's voice state, not this user's
	// (possibly signed-out) own MiHome account.
	if state.Selected != "" {
		if b, bound := a.bindings().get(state.Selected); bound && b.Owner != "" && b.Owner != u.Name {
			a.mu.Lock()
			owner := a.sessions[b.Owner]
			a.mu.Unlock()
			if owner != nil && owner != s && owner.mu.TryLock() {
				state.Voice = owner.state.Voice
				state.VoiceRunning = owner.state.VoiceRunning
				state.VoiceMessage = owner.state.VoiceMessage
				owner.mu.Unlock()
			}
		}
	}
	return state
}

func (a *app) knownDevices() []speaker {
	a.mu.Lock()
	accounts := make([]*browserSession, 0, len(a.sessions))
	for _, s := range a.sessions {
		accounts = append(accounts, s)
	}
	a.mu.Unlock()
	seen := map[string]bool{}
	out := []speaker{}
	for _, s := range accounts {
		s.mu.Lock()
		devices := freshPresence(s.state.Devices, s.devicesSyncedAt, time.Now())
		s.mu.Unlock()
		for _, d := range devices {
			if !seen[d.ID] {
				seen[d.ID] = true
				out = append(out, d)
			}
		}
	}
	for _, d := range a.bindings().placeholders() {
		if !seen[d.ID] {
			seen[d.ID] = true
			out = append(out, d)
		}
	}
	return out
}

func (a *app) revokeSpeakerRuntime(deviceID string) {
	a.mu.Lock()
	sessions := make([]*browserSession, 0, len(a.sessions))
	for _, s := range a.sessions {
		sessions = append(sessions, s)
	}
	for name, id := range a.selectedByUser {
		if id == deviceID && !a.canAccess(userIdentity{Name: name}, deviceID) {
			delete(a.selectedByUser, name)
		}
	}
	a.mu.Unlock()
	for _, s := range sessions {
		if !s.mu.TryLock() {
			continue
		}
		if s.state.Selected == deviceID {
			s.stopQueueWatcher()
			s.stopVoiceLoop()
			s.speakerQueue, s.speakerIndex, s.speakerAudioID = nil, -1, ""
			s.speakerQueueStopped, s.speakerQueueFinished = false, false
			s.selectionGeneration++
		}
		s.mu.Unlock()
	}
}

func (a *app) bindingsEndpoint(w http.ResponseWriter, r *http.Request) {
	u, ok := a.requireUser(w, r)
	if !ok {
		return
	}
	if r.Method == http.MethodGet {
		s := a.sessionForUser(r.Context(), u)
		s.mu.Lock()
		devices := s.snapshotFor(a, u).Devices
		s.mu.Unlock()
		writeJSON(w, 200, map[string]any{"devices": devices, "user": u})
		return
	}
	var input struct {
		Action   string   `json:"action"`
		DeviceID string   `json:"deviceId"`
		Users    []string `json:"users"`
		To       string   `json:"to"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	dec.DisallowUnknownFields()
	if dec.Decode(&input) != nil || dec.Decode(new(any)) != io.EOF || input.DeviceID == "" {
		rejected(w, 400, "绑定参数无效。")
		return
	}
	known := false
	for _, d := range a.knownDevices() {
		if d.ID == input.DeviceID {
			known = true
		}
	}
	if !known {
		rejected(w, 404, "音箱不存在。")
		return
	}
	b, bound := a.bindings().get(input.DeviceID)
	ownerOrAdmin := u.Admin || (bound && b.Owner == u.Name)
	cleanUsers := func(in []string) []string {
		seen := map[string]bool{}
		out := []string{}
		for _, name := range in {
			name = strings.TrimSpace(name)
			if name == "" || name == b.Owner || seen[name] || len(name) > 128 {
				continue
			}
			seen[name] = true
			out = append(out, name)
		}
		sort.Strings(out)
		return out
	}
	if input.Action == "share" || input.Action == "transfer" || (input.Action == "bind" && u.Admin && input.To != "") {
		names, err := a.lxUserNames(r.Context())
		if err != nil {
			rejected(w, 409, "无法验证洛雪用户列表。")
			return
		}
		valid := map[string]bool{}
		for _, n := range names {
			valid[n] = true
		}
		targets := input.Users
		if input.Action != "share" {
			targets = []string{strings.TrimSpace(input.To)}
		}
		for _, n := range targets {
			if !valid[strings.TrimSpace(n)] {
				rejected(w, 400, "目标用户不存在。")
				return
			}
		}
		if len(input.Users) > 100 {
			rejected(w, 400, "共享用户太多。")
			return
		}
	}
	switch input.Action {
	case "bind": // claim a speaker from your own MiHome account
		if bound && !u.Admin {
			rejected(w, 409, "这台音箱已被绑定。")
			return
		}
		owner := u.Name
		if u.Admin && input.To != "" {
			owner = strings.TrimSpace(input.To)
		}
		own := a.sessionForOwner(r.Context(), owner)
		own.mu.Lock()
		inOwn := false
		for _, d := range own.state.Devices {
			if d.ID == input.DeviceID {
				inOwn = true
			}
		}
		own.mu.Unlock()
		if !inOwn {
			rejected(w, 403, "只能绑定自己米家账号下的音箱。")
			return
		}
		b = speakerBinding{Owner: owner, Name: b.Name, Hardware: b.Hardware, Model: b.Model, MAC: b.MAC}
		for _, d := range a.knownDevices() {
			if d.ID == input.DeviceID {
				if d.Name != "" {
					b.Name = d.Name
				}
				if d.Hardware != "" {
					b.Hardware = d.Hardware
				}
				if d.Model != "" {
					b.Model = d.Model
				}
				if d.MAC != "" {
					b.MAC = d.MAC
				}
			}
		}
	case "share": // replace shared list (empty = not shared, the default)
		if !bound || !ownerOrAdmin {
			rejected(w, 403, "只有绑定者或管理员可以共享。")
			return
		}
		b.Shared = cleanUsers(input.Users)
	case "unshare":
		if !bound || !ownerOrAdmin {
			rejected(w, 403, "只有绑定者或管理员可以取消共享。")
			return
		}
		remove := map[string]bool{}
		for _, n := range input.Users {
			remove[strings.TrimSpace(n)] = true
		}
		kept := []string{}
		for _, n := range b.Shared {
			if !remove[n] {
				kept = append(kept, n)
			}
		}
		b.Shared = kept
	case "transfer":
		if !bound || !ownerOrAdmin || strings.TrimSpace(input.To) == "" {
			rejected(w, 403, "只有绑定者或管理员可以转让，且需指定接收账号。")
			return
		}
		b.Owner = strings.TrimSpace(input.To)
		b.Shared = cleanUsers(b.Shared)
	case "unbind":
		if !bound || !ownerOrAdmin {
			rejected(w, 403, "只有绑定者或管理员可以解绑。")
			return
		}
		if err := a.bindings().set(input.DeviceID, nil); err != nil {
			rejected(w, 500, "保存绑定失败。")
			return
		}
		a.revokeSpeakerRuntime(input.DeviceID)
		s := a.sessionForUser(r.Context(), u)
		s.mu.Lock()
		devices := s.snapshotFor(a, u).Devices
		s.mu.Unlock()
		writeJSON(w, 200, map[string]any{"ok": true, "devices": devices})
		return
	default:
		rejected(w, 400, "未知绑定操作。")
		return
	}
	if err := a.bindings().set(input.DeviceID, &b); err != nil {
		rejected(w, 500, "保存绑定失败。")
		return
	}
	if input.Action != "bind" {
		a.revokeSpeakerRuntime(input.DeviceID)
	}
	s := a.sessionForUser(r.Context(), u)
	s.mu.Lock()
	devices := s.snapshotFor(a, u).Devices
	s.mu.Unlock()
	writeJSON(w, 200, map[string]any{"ok": true, "devices": devices})
}

var _ = url.Values{}

type userCtxKey struct{}

// withUser carries the logged-in identity (incl. lx token) into background
// work so source resolution uses that user's own custom sources.
func withUser(ctx context.Context, u userIdentity) context.Context {
	return context.WithValue(ctx, userCtxKey{}, u)
}
func userFromCtx(ctx context.Context) (userIdentity, bool) {
	u, ok := ctx.Value(userCtxKey{}).(userIdentity)
	return u, ok && u.Name != ""
}

// lxIdentityForOwner finds a live session identity for background work
// (queue watcher / voice) that only knows the speaker owner username.
func (a *app) lxIdentityForOwner(owner string) (userIdentity, bool) {
	if owner == "" {
		return userIdentity{}, false
	}
	a.authMu.Lock()
	defer a.authMu.Unlock()
	a.ensureUserSessionsLocked()
	now := time.Now()
	for _, s := range a.userSessions {
		if s.user.Name == owner && now.Before(s.expires) {
			return s.user, true
		}
	}
	return userIdentity{Name: owner}, true
}
