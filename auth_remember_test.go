package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func rememberTestApp(t *testing.T) (*app, string) {
	t.Helper()
	dir := t.TempDir()
	store := &lxAddressStore{path: filepath.Join(dir, ".sound-isle-lx-address")}
	// lxPasswordDefault enables admin fallback login without a live lxserver.
	return &app{lxPasswordDefault: "adminpw", lxStore: store}, dir
}

func doLogin(t *testing.T, a *app, remember bool) *http.Cookie {
	t.Helper()
	body := `{"username":"admin","password":"adminpw","remember":false}`
	if remember {
		body = `{"username":"admin","password":"adminpw","remember":true}`
	}
	r := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(body))
	w := httptest.NewRecorder()
	a.authLogin(w, r)
	if w.Code != 200 {
		t.Fatalf("login remember=%v: %d %s", remember, w.Code, w.Body.String())
	}
	for _, c := range w.Result().Cookies() {
		if c.Name == userCookie {
			return c
		}
	}
	t.Fatal("no session cookie")
	return nil
}

func TestRememberMePersistsAcrossRestart(t *testing.T) {
	a, dir := rememberTestApp(t)
	cookie := doLogin(t, a, true)
	if cookie.MaxAge != int(rememberSessionTTL/time.Second) || cookie.Expires.IsZero() {
		t.Fatalf("remember cookie must be 30d persistent: MaxAge=%d Expires=%v", cookie.MaxAge, cookie.Expires)
	}
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode {
		t.Fatal("remember cookie must stay HttpOnly + SameSite=Strict")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "user-sessions.enc"))
	if err != nil {
		t.Fatalf("remembered session not persisted: %v", err)
	}
	for _, secret := range []string{cookie.Value, "adminpw", "admin"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("persisted session leaks %q (must be hashed token + encrypted)", secret)
		}
	}
	if info, _ := os.Stat(filepath.Join(dir, "user-sessions.enc")); info.Mode().Perm() != 0o600 {
		t.Fatal("session file must be 0600")
	}
	// Simulated restart: fresh app, same data dir.
	a2, _ := rememberTestApp(t)
	a2.lxStore = a.lxStore
	r := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	r.AddCookie(cookie)
	if u, ok := a2.currentUser(r); !ok || u.Name != "admin" || !u.Admin {
		t.Fatalf("remembered login must survive restart: %+v %v", u, ok)
	}
	// Logout revokes persisted session too.
	w := httptest.NewRecorder()
	a2.authLogout(w, r)
	a3, _ := rememberTestApp(t)
	a3.lxStore = a.lxStore
	if _, ok := a3.currentUser(r); ok {
		t.Fatal("logout must revoke persisted remembered session")
	}
}

func TestNoRememberIsBrowserSessionOnly(t *testing.T) {
	a, dir := rememberTestApp(t)
	cookie := doLogin(t, a, false)
	if cookie.MaxAge != 0 || !cookie.Expires.IsZero() {
		t.Fatalf("unchecked must be browser-session cookie: MaxAge=%d Expires=%v", cookie.MaxAge, cookie.Expires)
	}
	if _, err := os.Stat(filepath.Join(dir, "user-sessions.enc")); !os.IsNotExist(err) {
		t.Fatal("unchecked session must not persist to disk")
	}
	a2, _ := rememberTestApp(t)
	a2.lxStore = a.lxStore
	r := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	r.AddCookie(cookie)
	if _, ok := a2.currentUser(r); ok {
		t.Fatal("unchecked session must not survive restart")
	}
	// But it works in the same process.
	if _, ok := a.currentUser(r); !ok {
		t.Fatal("short session must work before restart")
	}
}

func TestLoginPageRememberUI(t *testing.T) {
	w := httptest.NewRecorder()
	serveLoginPage(w)
	body := w.Body.String()
	for _, want := range []string{
		`type="checkbox"`, "记住我",
		`name="username" autocomplete="username"`,
		`name="password" type="password" autocomplete="current-password"`,
		"tinggelizi-username",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("login page missing %q", want)
		}
	}
	// Password must never be written to web storage.
	for _, bad := range []string{"localStorage.setItem('tinggelizi-password", `localStorage.setItem("tinggelizi-password`} {
		if strings.Contains(body, bad) {
			t.Fatal("password stored in localStorage")
		}
	}
	if strings.Count(body, "记住我") != 2 { // login + reconfigure forms
		t.Fatalf("expected remember checkbox on login and reconfigure forms, got %d", strings.Count(body, "记住我"))
	}
}
