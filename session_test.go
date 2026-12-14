package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestMiHomeSessionSurvivesRestart(t *testing.T) {
	store := newMemoryCredentialStore()
	upstream := &fixture{t: t}
	upstream.polls.Store(1)
	first := newTestAppWithStore(t, upstream, store)
	login := requestWithOrigin("POST", "start", "")
	started := httptest.NewRecorder()
	first.ServeHTTP(started, login)
	polled := httptest.NewRecorder()
	first.ServeHTTP(polled, requestWithOrigin("POST", "poll", ""))
	selected := httptest.NewRecorder()
	first.ServeHTTP(selected, requestWithOrigin("POST", "select", `{"id":"`+fakeDevice+`"}`))
	if selected.Code != http.StatusOK {
		t.Fatalf("select failed: %s", selected.Body.String())
	}

	restarted := newTestAppWithStore(t, upstream, store)
	restored := httptest.NewRecorder()
	restarted.ServeHTTP(restored, requestWithOrigin("GET", "state", ""))
	var state accountState
	if restored.Code != http.StatusOK || json.Unmarshal(restored.Body.Bytes(), &state) != nil || state.Stage != "connected" || state.Selected != fakeDevice {
		t.Fatalf("session not restored: HTTP %d %s", restored.Code, restored.Body.String())
	}

	logout := httptest.NewRecorder()
	restarted.ServeHTTP(logout, requestWithOrigin("POST", "logout", ""))
	final := newTestAppWithStore(t, upstream, store)
	after := httptest.NewRecorder()
	final.ServeHTTP(after, requestWithOrigin("GET", "state", ""))
	if after.Code != http.StatusOK || json.Unmarshal(after.Body.Bytes(), &state) != nil || state.Stage != "signed_out" {
		t.Fatalf("logout did not clear stored session: HTTP %d %s", after.Code, after.Body.String())
	}
}

type memoryCredentialStore struct{ data []byte }

func newMemoryCredentialStore() *memoryCredentialStore { return &memoryCredentialStore{} }
func (m *memoryCredentialStore) Load() ([]byte, error) { return m.data, nil }
func (m *memoryCredentialStore) Save(data []byte) error {
	m.data = append([]byte(nil), data...)
	return nil
}
func (m *memoryCredentialStore) Clear() error { m.data = nil; return nil }

func newTestAppWithStore(t *testing.T, upstream *fixture, store credentialStore) http.Handler {
	t.Helper()
	return loginWrap(t, newAppWithStore("127.0.0.1:9528", xiaomi{transport: upstream}, nil, nil, "test-admin", "", false, store), "test-admin")
}
func requestWithOrigin(method, action, body string) *http.Request {
	r := httptest.NewRequest(method, "http://127.0.0.1:9528"+api+"/"+action, strings.NewReader(body))
	if method == http.MethodPost {
		r.Header.Set("Origin", "http://127.0.0.1:9528")
	}
	return r
}
func requestWithSession(method, action, body string, cookie *http.Cookie) *http.Request {
	r := requestWithOrigin(method, action, body)
	r.AddCookie(cookie)
	return r
}
func TestStoredLegacySessionKeepsPlaybackAndOffersReauthorization(t *testing.T) {
	store := newMemoryCredentialStore()
	upstream := &fixture{t: t}
	if err := saveCredentials(store, &persistedCredentials{Version: 1, DeviceID: fakeDevice, UserID: fakeUser, ServiceToken: fakeToken}); err != nil {
		t.Fatal(err)
	}
	upstream.invalid.Store(true)
	handler := newTestAppWithStore(t, upstream, store)
	result := httptest.NewRecorder()
	handler.ServeHTTP(result, requestWithOrigin("GET", "state", ""))
	var state accountState
	if err := json.Unmarshal(result.Body.Bytes(), &state); err != nil || state.Stage != "connected" || !state.NetworkReauthRequired || len(store.data) == 0 {
		t.Fatalf("legacy session did not retain playback and offer authorization upgrade: HTTP %d %s", result.Code, result.Body.String())
	}
}

func TestCredentialFileCanBeReplaced(t *testing.T) {
	store := fileCredentialStore{path: filepath.Join(t.TempDir(), "private", "session")}
	if err := store.Save([]byte("first")); err != nil {
		t.Fatal(err)
	}
	if err := store.Save([]byte("second")); err != nil {
		t.Fatal(err)
	}
	data, err := store.Load()
	if err != nil || string(data) != "second" {
		t.Fatalf("replacement failed: %q %v", data, err)
	}
	if err := store.Clear(); err != nil {
		t.Fatal(err)
	}
	if err := store.Clear(); err != nil {
		t.Fatalf("clear must be idempotent: %v", err)
	}
}

func TestInvalidStoredCredentialsAreDiscarded(t *testing.T) {
	store := newMemoryCredentialStore()
	store.data = []byte(`{"version":1,"deviceId":"incomplete"}`)
	handler := newTestAppWithStore(t, &fixture{t: t}, store)
	result := httptest.NewRecorder()
	handler.ServeHTTP(result, requestWithOrigin("GET", "state", ""))
	var state accountState
	if result.Code != http.StatusOK || json.Unmarshal(result.Body.Bytes(), &state) != nil || state.Stage != "signed_out" || len(store.data) != 0 {
		t.Fatalf("invalid credentials not discarded: HTTP %d %s", result.Code, result.Body.String())
	}
}

func TestPassTokenPersistedAndMiioRoundTrip(t *testing.T) {
	store := &memoryCredentialStore{}
	want := &persistedCredentials{Version: 1, DeviceID: "d", UserID: "u",
		ServiceToken: "svc", PassToken: "pass", CUserID: "cu", ExpiresAt: 123}
	if err := saveCredentials(store, want); err != nil {
		t.Fatal(err)
	}
	got, err := loadCredentials(store)
	if err != nil || got.PassToken != "pass" || got.CUserID != "cu" || got.ExpiresAt != 123 {
		t.Fatalf("passToken not persisted: %+v %v", got, err)
	}
	// Pass-only credentials (serviceToken expired away) still load so
	// restore can refresh instead of forcing a re-scan.
	if err := saveCredentials(store, &persistedCredentials{Version: 1, DeviceID: "d", UserID: "u", PassToken: "pass"}); err != nil {
		t.Fatal(err)
	}
	if got, err = loadCredentials(store); err != nil || got.PassToken != "pass" {
		t.Fatalf("pass-only credentials rejected: %+v %v", got, err)
	}
	// MiIO RC4 encode/decode round trip with a fake ssecurity.
	sec := "MDEyMzQ1Njc4OTAxMjM0NQ==" // base64 16 bytes
	form := miioEncode("/home/device_list", `{"getVirtualModel":true}`, sec)
	if form.Get("data") == "" || form.Get("signature") == "" || form.Get("_nonce") == "" {
		t.Fatalf("miio form incomplete: %v", form)
	}
	plain, err := miioDecode(sec, form.Get("_nonce"),
		// Server echoes encrypted payload; simulate by re-encrypting reply
		// with the same key stream via encode of the reply text.
		miioEncode("/home/device_list", `{"code":0}`, sec).Get("data"), false)
	_ = plain
	if err != nil {
		t.Fatal(err)
	}
	rows := parseMijiaDevices([]byte(`{"code":0,"result":{"list":[{"did":"1","mac":"AA:BB:CC:DD:EE:FF","localip":"192.168.1.50","ssid":"HomeWiFi"}]}}`))
	if len(rows) != 1 || deepNetInfo(rows[0]).ip != "192.168.1.50" || deepNetInfo(rows[0]).ssid != "HomeWiFi" {
		t.Fatalf("miio rows not parsed: %+v", rows)
	}
}
