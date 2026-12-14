package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// mockLXServer mimics lxserver account endpoints: alice/pw1 normal user,
// admin/adminpw administrator.
func mockLXServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			_, _ = w.Write([]byte("lxserver"))
		case "/api/login":
			var in struct{ Password string }
			_ = json.NewDecoder(r.Body).Decode(&in)
			if in.Password == "adminpw" {
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true})
			} else {
				w.WriteHeader(401)
				_ = json.NewEncoder(w).Encode(map[string]any{"success": false})
			}
		case "/api/user/login":
			var in struct{ Username, Password string }
			_ = json.NewDecoder(r.Body).Decode(&in)
			if in.Username == "alice" && in.Password == "pw1" {
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "username": "alice"})
			} else {
				w.WriteHeader(401)
				_ = json.NewEncoder(w).Encode(map[string]any{"success": false})
			}
		case "/api/users":
			if r.Header.Get("x-frontend-auth") != "adminpw" {
				w.WriteHeader(401)
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{{"name": "alice", "password": "secret"}})
		default:
			w.WriteHeader(404)
		}
	}))
}

func setupRequest(h http.Handler, method, path, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://127.0.0.1:9528"+path, strings.NewReader(body))
	r.Header.Set("Origin", "http://127.0.0.1:9528")
	if cookie != nil {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestFirstRunSetupWithOwnAccount(t *testing.T) {
	lxServer := mockLXServer(t)
	defer lxServer.Close()
	dir := t.TempDir()
	store := &lxAddressStore{path: filepath.Join(dir, ".sound-isle-lx-address")}
	def, _ := newLXClient("http://127.0.0.1:9527")
	h := newBootstrapApp("127.0.0.1:9528", xiaomi{}, nil, def, "", "", false, nil, store, lxBootstrap{})

	// Unconfigured: setup page, login API blocked with needsSetup.
	if w := setupRequest(h, "GET", "/", "", nil); w.Code != 200 || !strings.Contains(w.Body.String(), "首次配置") {
		t.Fatalf("setup page: %d", w.Code)
	}
	if w := setupRequest(h, "POST", "/api/auth/login", `{"username":"alice","password":"pw1"}`, nil); w.Code != 409 {
		t.Fatalf("login before setup must 409, got %d", w.Code)
	}
	// Wrong account password rejected, still unconfigured.
	bad := `{"address":"` + lxServer.URL + `","username":"alice","password":"wrong"}`
	if w := setupRequest(h, "POST", "/api/setup/lx", bad, nil); w.Code != 401 {
		t.Fatalf("bad setup login: %d %s", w.Code, w.Body.String())
	}
	// Own account (no admin password) validates, saves URL, logs in.
	good := `{"address":"` + lxServer.URL + `","username":"alice","password":"pw1"}`
	w := setupRequest(h, "POST", "/api/setup/lx", good, nil)
	if w.Code != 200 || len(w.Result().Cookies()) == 0 {
		t.Fatalf("setup: %d %s", w.Code, w.Body.String())
	}
	cookie := w.Result().Cookies()[0]
	if saved, err := store.Load(); err != nil || saved != lxServer.URL {
		t.Fatalf("address not saved: %q %v", saved, err)
	}
	if w := setupRequest(h, "GET", "/api/auth/me", "", cookie); w.Code != 200 || !strings.Contains(w.Body.String(), "alice") {
		t.Fatalf("setup must log in: %d %s", w.Code, w.Body.String())
	}
	// Sharing picker needs admin password on demand, then saves server-side.
	if w := setupRequest(h, "GET", "/api/auth/users", "", cookie); w.Code != 409 || !strings.Contains(w.Body.String(), "needsAdminPassword") {
		t.Fatalf("users without admin pw: %d %s", w.Code, w.Body.String())
	}
	if w := setupRequest(h, "POST", "/api/auth/admin-password", `{"password":"nope"}`, cookie); w.Code != 401 {
		t.Fatalf("bad admin pw: %d", w.Code)
	}
	w = setupRequest(h, "POST", "/api/auth/admin-password", `{"password":"adminpw"}`, cookie)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "alice") || strings.Contains(w.Body.String(), "secret") {
		t.Fatalf("admin pw prompt flow: %d %s", w.Code, w.Body.String())
	}
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(store.passwordPath()); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("admin password file mode: %v %v", info, err)
		}
	}
	// Restart with only saved files: configured, login page, alice can login.
	h2 := newBootstrapApp("127.0.0.1:9528", xiaomi{}, nil, def, "", "", false, nil, store, lxBootstrap{})
	if w := setupRequest(h2, "GET", "/", "", nil); !strings.Contains(w.Body.String(), "登录") {
		t.Fatalf("restart must show login, got %s", w.Body.String()[:80])
	}
	if w := setupRequest(h2, "POST", "/api/auth/login", `{"username":"alice","password":"pw1"}`, nil); w.Code != 200 {
		t.Fatalf("restart login: %d %s", w.Code, w.Body.String())
	}
}

func TestEnvConfiguredSkipsSetupAndAdminSetup(t *testing.T) {
	lxServer := mockLXServer(t)
	defer lxServer.Close()
	lx, _ := newLXClient(lxServer.URL)
	store := &lxAddressStore{path: filepath.Join(t.TempDir(), ".sound-isle-lx-address")}
	// LX_ADDRESS env counts as configured even without admin password.
	h := newBootstrapApp("127.0.0.1:9528", xiaomi{}, nil, lx, "", "", false, nil, store, lxBootstrap{addressExplicit: true})
	if w := setupRequest(h, "GET", "/", "", nil); !strings.Contains(w.Body.String(), "登录") {
		t.Fatal("env-configured must skip setup")
	}
	// Admin login also works and remembers admin password for user list.
	w := setupRequest(h, "POST", "/api/auth/login", `{"username":"admin","password":"adminpw"}`, nil)
	if w.Code != 200 {
		t.Fatalf("admin login: %d %s", w.Code, w.Body.String())
	}
	cookie := w.Result().Cookies()[0]
	if w := setupRequest(h, "GET", "/api/auth/users", "", cookie); w.Code != 200 {
		t.Fatalf("users after admin login: %d %s", w.Code, w.Body.String())
	}
}

func TestReconfigureOnlyWhenUnreachable(t *testing.T) {
	lxServer := mockLXServer(t)
	defer lxServer.Close()
	// Configured but unreachable (closed server), admin password known.
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	deadClient, _ := newLXClient(deadURL)
	store := &lxAddressStore{path: filepath.Join(t.TempDir(), ".sound-isle-lx-address")}
	h := newBootstrapApp("127.0.0.1:9528", xiaomi{}, nil, deadClient, "adminpw", "", false, nil, store, lxBootstrap{addressExplicit: true})

	if w := setupRequest(h, "GET", "/api/auth/lx-status", "", nil); !strings.Contains(w.Body.String(), `"reachable":false`) {
		t.Fatalf("status must report unreachable: %s", w.Body.String())
	}
	body := `{"address":"` + lxServer.URL + `","username":"alice","password":"pw1"}`
	if w := setupRequest(h, "POST", "/api/setup/lx", body, nil); w.Code != 403 {
		t.Fatalf("reconfigure without current admin pw must 403, got %d", w.Code)
	}
	body = `{"address":"` + lxServer.URL + `","username":"alice","password":"pw1","currentPassword":"adminpw"}`
	if w := setupRequest(h, "POST", "/api/setup/lx", body, nil); w.Code != 200 {
		t.Fatalf("reconfigure with current admin pw: %d %s", w.Code, w.Body.String())
	}
	// Now reachable: unauthenticated repointing is refused.
	if w := setupRequest(h, "POST", "/api/setup/lx", body, nil); w.Code != 403 {
		t.Fatalf("reconfigure while reachable must 403, got %d", w.Code)
	}
}
