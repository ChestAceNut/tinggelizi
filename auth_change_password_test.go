package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Stateful mock of the lxserver account APIs used for password changes:
// POST /api/login, POST /api/user/login, PUT /api/users (admin header),
// POST /api/config (admin header, admin.password).
type mockLXAccounts struct {
	adminPassword string
	users         map[string]string
}

func (m *mockLXAccounts) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/login" && r.Method == http.MethodPost:
			var in struct{ Password string }
			_ = json.NewDecoder(r.Body).Decode(&in)
			if in.Password == m.adminPassword {
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
			} else {
				w.WriteHeader(401)
				_ = json.NewEncoder(w).Encode(map[string]any{"success": false})
			}
		case r.URL.Path == "/api/user/login" && r.Method == http.MethodPost:
			var in struct{ Username, Password string }
			_ = json.NewDecoder(r.Body).Decode(&in)
			if pw, ok := m.users[in.Username]; ok && pw == in.Password {
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "username": in.Username})
			} else {
				w.WriteHeader(401)
				_ = json.NewEncoder(w).Encode(map[string]any{"success": false})
			}
		case r.URL.Path == "/api/users" && r.Method == http.MethodPut:
			if r.Header.Get("x-frontend-auth") != m.adminPassword {
				w.WriteHeader(401)
				return
			}
			var in struct{ Name, Password string }
			_ = json.NewDecoder(r.Body).Decode(&in)
			if _, ok := m.users[in.Name]; !ok || in.Password == "" {
				w.WriteHeader(404)
				return
			}
			m.users[in.Name] = in.Password
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
		case r.URL.Path == "/api/config" && r.Method == http.MethodPost:
			if r.Header.Get("x-frontend-auth") != m.adminPassword {
				w.WriteHeader(401)
				return
			}
			var in map[string]string
			_ = json.NewDecoder(r.Body).Decode(&in)
			if in["admin.password"] != "" {
				m.adminPassword = in["admin.password"]
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "warning": ""})
		default:
			w.WriteHeader(404)
		}
	})
}

func changePasswordApp(t *testing.T, mock *mockLXAccounts, savedAdmin string) (*app, *httptest.Server) {
	t.Helper()
	server := httptest.NewServer(mock.handler())
	t.Cleanup(server.Close)
	lx, err := newLXClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	store := &lxAddressStore{path: filepath.Join(t.TempDir(), ".sound-isle-lx-address")}
	return &app{lx: lx, lxPasswordDefault: savedAdmin, lxStore: store}, server
}

func loginCookie(t *testing.T, a *app, username, password string) *http.Cookie {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/api/auth/login",
		strings.NewReader(`{"username":"`+username+`","password":"`+password+`"}`))
	w := httptest.NewRecorder()
	a.authLogin(w, r)
	if w.Code != 200 {
		t.Fatalf("login %s: %d %s", username, w.Code, w.Body.String())
	}
	return w.Result().Cookies()[0]
}

func tryLogin(a *app, username, password string) int {
	r := httptest.NewRequest(http.MethodPost, "/api/auth/login",
		strings.NewReader(`{"username":"`+username+`","password":"`+password+`"}`))
	w := httptest.NewRecorder()
	a.authLogin(w, r)
	return w.Code
}

func changePassword(a *app, cookie *http.Cookie, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/api/auth/change-password", strings.NewReader(body))
	if cookie != nil {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	a.authChangePassword(w, r)
	return w
}

func TestChangePasswordNormalUserNeedsAdminPasswordOnce(t *testing.T) {
	mock := &mockLXAccounts{adminPassword: "adminpw", users: map[string]string{"alice": "pw1-old"}}
	a, _ := changePasswordApp(t, mock, "")
	alice := loginCookie(t, a, "alice", "pw1-old")
	other := loginCookie(t, a, "alice", "pw1-old")

	// Validation errors do not touch lxserver.
	for body, want := range map[string]int{
		`{"oldPassword":"pw1-old","newPassword":"newpass1","confirmPassword":"different"}`:  400,
		`{"oldPassword":"pw1-old","newPassword":"short","confirmPassword":"short"}`:         400,
		`{"oldPassword":"pw1-old","newPassword":"pw1-old","confirmPassword":"pw1-old"}`:     400,
		`{"oldPassword":"wrong-old","newPassword":"newpass1","confirmPassword":"newpass1"}`: 401,
	} {
		if w := changePassword(a, alice, body); w.Code != want {
			t.Fatalf("body %s: got %d want %d (%s)", body, w.Code, want, w.Body.String())
		}
	}
	if mock.users["alice"] != "pw1-old" {
		t.Fatal("password changed despite validation failure")
	}
	// No saved admin password: prompt once.
	w := changePassword(a, alice, `{"oldPassword":"pw1-old","newPassword":"newpass1","confirmPassword":"newpass1"}`)
	if w.Code != 409 || !strings.Contains(w.Body.String(), "needsAdminPassword") {
		t.Fatalf("must prompt admin password: %d %s", w.Code, w.Body.String())
	}
	// Wrong supplied admin password rejected, nothing changes.
	w = changePassword(a, alice, `{"oldPassword":"pw1-old","newPassword":"newpass1","confirmPassword":"newpass1","adminPassword":"nope"}`)
	if w.Code != 401 || mock.users["alice"] != "pw1-old" {
		t.Fatalf("wrong admin password: %d %s", w.Code, w.Body.String())
	}
	// Correct admin password: change succeeds, is remembered server-side,
	// and never appears in the response.
	w = changePassword(a, alice, `{"oldPassword":"pw1-old","newPassword":"newpass1","confirmPassword":"newpass1","adminPassword":"adminpw"}`)
	if w.Code != 200 {
		t.Fatalf("change: %d %s", w.Code, w.Body.String())
	}
	for _, secret := range []string{"pw1-old", "newpass1", "adminpw"} {
		if strings.Contains(w.Body.String(), secret) {
			t.Fatalf("response leaks password %q", secret)
		}
	}
	if a.lxAdminPassword() != "adminpw" {
		t.Fatal("supplied admin password not remembered server-side")
	}
	if saved, err := a.lxStore.LoadPassword(); err != nil || saved != "adminpw" {
		t.Fatalf("admin password not persisted: %q %v", saved, err)
	}
	// Old password dead, new password works.
	if code := tryLogin(a, "alice", "pw1-old"); code != 401 {
		t.Fatalf("old password must fail, got %d", code)
	}
	if code := tryLogin(a, "alice", "newpass1"); code != 200 {
		t.Fatalf("new password must work, got %d", code)
	}
	// Current session kept, other session of same user revoked.
	if _, ok := a.currentUser(mustRequestWithCookie(alice)); !ok {
		t.Fatal("current session must stay logged in")
	}
	if _, ok := a.currentUser(mustRequestWithCookie(other)); ok {
		t.Fatal("other session must be revoked")
	}
	// Second change needs no admin password prompt (saved one is used).
	w = changePassword(a, alice, `{"oldPassword":"newpass1","newPassword":"newpass2","confirmPassword":"newpass2"}`)
	if w.Code != 200 || mock.users["alice"] != "newpass2" {
		t.Fatalf("second change with saved admin password: %d %s", w.Code, w.Body.String())
	}
}

func mustRequestWithCookie(cookie *http.Cookie) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.AddCookie(cookie)
	return r
}

func TestChangePasswordStaleSavedAdminPassword(t *testing.T) {
	mock := &mockLXAccounts{adminPassword: "current-admin", users: map[string]string{"alice": "pw1-old"}}
	a, _ := changePasswordApp(t, mock, "stale-admin")
	alice := loginCookie(t, a, "alice", "pw1-old")
	w := changePassword(a, alice, `{"oldPassword":"pw1-old","newPassword":"newpass1","confirmPassword":"newpass1"}`)
	if w.Code != 409 || !strings.Contains(w.Body.String(), "needsAdminPassword") ||
		strings.Contains(w.Body.String(), "stale-admin") {
		t.Fatalf("stale saved admin password must re-prompt without leaking: %d %s", w.Code, w.Body.String())
	}
	w = changePassword(a, alice, `{"oldPassword":"pw1-old","newPassword":"newpass1","confirmPassword":"newpass1","adminPassword":"current-admin"}`)
	if w.Code != 200 || a.lxAdminPassword() != "current-admin" {
		t.Fatalf("change with current admin password: %d %s", w.Code, w.Body.String())
	}
}

func TestChangePasswordAdmin(t *testing.T) {
	mock := &mockLXAccounts{adminPassword: "admin-old", users: map[string]string{}}
	a, _ := changePasswordApp(t, mock, "admin-old")
	admin := loginCookie(t, a, "admin", "admin-old")
	other := loginCookie(t, a, "admin", "admin-old")

	if w := changePassword(a, admin, `{"oldPassword":"wrong","newPassword":"admin-new","confirmPassword":"admin-new"}`); w.Code != 401 {
		t.Fatalf("wrong old admin password: %d %s", w.Code, w.Body.String())
	}
	w := changePassword(a, admin, `{"oldPassword":"admin-old","newPassword":"admin-new","confirmPassword":"admin-new"}`)
	if w.Code != 200 {
		t.Fatalf("admin change: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "admin-new") || strings.Contains(w.Body.String(), "admin-old") {
		t.Fatal("response leaks admin password")
	}
	if mock.adminPassword != "admin-new" || a.lxAdminPassword() != "admin-new" {
		t.Fatal("lxserver and saved admin password must both update")
	}
	if saved, err := a.lxStore.LoadPassword(); err != nil || saved != "admin-new" {
		t.Fatalf("new admin password not persisted: %q %v", saved, err)
	}
	if code := tryLogin(a, "admin", "admin-old"); code != 401 {
		t.Fatalf("old admin password must fail, got %d", code)
	}
	if code := tryLogin(a, "admin", "admin-new"); code != 200 {
		t.Fatalf("new admin password must work, got %d", code)
	}
	if _, ok := a.currentUser(mustRequestWithCookie(admin)); !ok {
		t.Fatal("current admin session must stay logged in")
	}
	if _, ok := a.currentUser(mustRequestWithCookie(other)); ok {
		t.Fatal("other admin session must be revoked")
	}
}

func TestChangePasswordRequiresLoginAndRateLimits(t *testing.T) {
	mock := &mockLXAccounts{adminPassword: "adminpw", users: map[string]string{"alice": "pw1-old"}}
	a, _ := changePasswordApp(t, mock, "adminpw")
	body := `{"oldPassword":"wrong","newPassword":"newpass1","confirmPassword":"newpass1"}`
	if w := changePassword(a, nil, body); w.Code != 401 {
		t.Fatalf("unauthenticated change must 401, got %d", w.Code)
	}
	alice := loginCookie(t, a, "alice", "pw1-old")
	for i := 0; i < 10; i++ {
		if w := changePassword(a, alice, body); w.Code != 401 {
			t.Fatalf("attempt %d: got %d", i, w.Code)
		}
	}
	if w := changePassword(a, alice, body); w.Code != http.StatusTooManyRequests {
		t.Fatalf("11th attempt must rate-limit, got %d", w.Code)
	}
	// Sessions map sanity: expiry fields untouched by revocation helper.
	a.authMu.Lock()
	for _, s := range a.userSessions {
		if time.Until(s.expires) <= 0 {
			t.Fatal("session unexpectedly expired")
		}
	}
	a.authMu.Unlock()
}
