package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func seedTestAdmin(a *app) {
	a.userSessions = map[string]userSession{sessionTokenHash("test-admin-token"): {user: userIdentity{Name: "admin", Admin: true}, expires: time.Now().Add(time.Hour)}}
}
func addTestAdminCookie(r *http.Request) {
	r.AddCookie(&http.Cookie{Name: userCookie, Value: "test-admin-token"})
}

// loginWrap logs in as admin (LX_ADMIN_PASSWORD fallback) and injects cookie.
func loginWrap(t *testing.T, h http.Handler, password string) http.Handler {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:9528/api/auth/login",
		strings.NewReader(`{"username":"admin","password":"`+password+`"}`))
	r.Header.Set("Origin", "http://127.0.0.1:9528")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("test admin login failed: %d %s", w.Code, w.Body.String())
	}
	cookies := w.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("no login cookie")
	}
	cookie := cookies[0]
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := r.Cookie(userCookie); err != nil {
			r.AddCookie(cookie)
		}
		h.ServeHTTP(w, r)
	})
}

func TestLXLoginAndBindingSharing(t *testing.T) {
	lxServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/user/login":
			var in struct{ Username, Password string }
			_ = json.NewDecoder(r.Body).Decode(&in)
			if (in.Username == "alice" && in.Password == "pw1") || (in.Username == "bob" && in.Password == "pw2") {
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "token": "x", "username": in.Username})
			} else {
				w.WriteHeader(401)
				_ = json.NewEncoder(w).Encode(map[string]any{"success": false})
			}
		case "/api/users":
			if r.Header.Get("x-frontend-auth") != "adminpw" {
				w.WriteHeader(401)
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{{"name": "admin", "password": "secret0"}, {"name": "alice", "password": "secret"}, {"name": "bob", "password": "secret2"}, {"name": "bob", "password": "secret2"}})
		default:
			w.WriteHeader(404)
		}
	}))
	defer lxServer.Close()
	lx, err := newLXClient(lxServer.URL)
	if err != nil {
		t.Fatal(err)
	}
	s := &browserSession{owner: "alice", state: accountState{Stage: "connected", Devices: []speaker{{ID: "dev1", Name: "客厅"}}}}
	a := &app{lx: lx, lxPasswordDefault: "adminpw", sessions: map[string]*browserSession{"alice": s},
		bindingStore: newBindingStore(t.TempDir() + "/bindings.json")}
	login := func(user, pw string) *http.Cookie {
		r := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"username":"`+user+`","password":"`+pw+`"}`))
		w := httptest.NewRecorder()
		a.authLogin(w, r)
		if w.Code != 200 {
			t.Fatalf("login %s: %d %s", user, w.Code, w.Body.String())
		}
		return w.Result().Cookies()[0]
	}
	alice, bob := login("alice", "pw1"), login("bob", "pw2")
	call := func(cookie *http.Cookie, method, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/api/mihome/bindings", strings.NewReader(body))
		r.AddCookie(cookie)
		w := httptest.NewRecorder()
		a.bindingsEndpoint(w, r)
		return w
	}
	// default unbound: visible for claim, not controllable
	if a.canAccess(userIdentity{Name: "alice"}, "dev1") {
		t.Fatal("unbound speaker must not be controllable")
	}
	if w := call(alice, "POST", `{"action":"bind","deviceId":"dev1"}`); w.Code != 200 {
		t.Fatalf("bind: %d %s", w.Code, w.Body.String())
	}
	if !a.canAccess(userIdentity{Name: "alice"}, "dev1") || a.canAccess(userIdentity{Name: "bob"}, "dev1") {
		t.Fatal("owner-only access failed")
	}
	if got := a.visibleDevices(userIdentity{Name: "bob"}, s.state.Devices); len(got) != 0 {
		t.Fatal("bound speaker must be hidden from unshared user")
	}
	if w := call(bob, "POST", `{"action":"share","deviceId":"dev1","users":["bob"]}`); w.Code != 403 {
		t.Fatalf("non-owner share must 403, got %d", w.Code)
	}
	if w := call(alice, "POST", `{"action":"share","deviceId":"dev1","users":["bob"]}`); w.Code != 200 {
		t.Fatalf("share: %d %s", w.Code, w.Body.String())
	}
	if !a.canAccess(userIdentity{Name: "bob"}, "dev1") {
		t.Fatal("shared access failed")
	}
	// user list strips passwords
	r := httptest.NewRequest(http.MethodGet, "/api/auth/users", nil)
	r.AddCookie(alice)
	w := httptest.NewRecorder()
	a.authUsers(w, r)
	if w.Code != 200 || strings.Contains(w.Body.String(), "secret") {
		t.Fatalf("users list leaks or fails: %d %s", w.Code, w.Body.String())
	}
	// lxserver list containing admin (and dupes) must not duplicate picker rows
	if strings.Count(w.Body.String(), `"admin"`) != 1 || strings.Count(w.Body.String(), `"bob"`) != 1 {
		t.Fatalf("users list not deduped: %s", w.Body.String())
	}
	// persistence
	reloaded := newBindingStore(a.bindingStore.path)
	if b, ok := reloaded.get("dev1"); !ok || b.Owner != "alice" || len(b.Shared) != 1 {
		t.Fatalf("binding not persisted: %+v", b)
	}
}
