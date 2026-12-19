package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type sourceDeleteTransport func(*http.Request) (*http.Response, error)

func (f sourceDeleteTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type sourceDeleteFixture struct {
	handler      http.Handler
	cookie       *http.Cookie
	adminChecks  int
	deleteCalls  int
	deleteStatus int
	deleteBody   string
	deleteErr    error
	deleted      bool
}

func newSourceDeleteFixture(t *testing.T) *sourceDeleteFixture {
	t.Helper()
	f := &sourceDeleteFixture{deleteStatus: http.StatusOK, deleteBody: `{"success":true}`}
	lx, err := newLXClient("http://lx.fixture.invalid")
	if err != nil {
		t.Fatal(err)
	}
	lx.http = &http.Client{Transport: sourceDeleteTransport(func(r *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, ""
		switch r.URL.Path {
		case "/api/user/login":
			body = `{"success":true,"username":"listener","token":"fixture-user-token"}`
		case "/api/login":
			f.adminChecks++
			var input map[string]string
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Fatal(err)
			}
			body = fmt.Sprintf(`{"success":%t}`, input["password"] == "fixture-admin")
		case "/api/custom-source/delete":
			f.deleteCalls++
			if r.Method != http.MethodPost {
				t.Errorf("delete method = %s, want POST", r.Method)
			}
			if r.Header.Get("x-frontend-auth") != "fixture-admin" {
				t.Error("delete did not use the verified admin password")
			}
			if r.Header.Get("x-user-name") != "" || r.Header.Get("x-user-token") != "" {
				t.Error("public source delete forwarded a user identity")
			}
			var input map[string]string
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Fatal(err)
			}
			id := input["id"]
			if id == "" {
				id = input["sourceId"]
			}
			if id != "remove.js" || input["username"] != "default" || len(input) != 2 {
				t.Errorf("delete body = %v, want remove.js in default scope", input)
			}
			if f.deleteErr != nil {
				return nil, f.deleteErr
			}
			status, body = f.deleteStatus, f.deleteBody
			if status == http.StatusOK && body == `{"success":true}` {
				f.deleted = true
			}
		case "/api/custom-source/list":
			if r.Method != http.MethodGet || r.URL.Query().Get("username") != "default" {
				t.Errorf("source list scope = %s", r.URL)
			}
			body = `[{"id":"keep.js","name":"Keep","owner":"open","isPublic":true,"enabled":true}]`
			if !f.deleted {
				body = `[{"id":"remove.js","name":"Remove","owner":"open","isPublic":true,"enabled":true},{"id":"keep.js","name":"Keep","owner":"open","isPublic":true,"enabled":true}]`
			}
		default:
			t.Errorf("unexpected external request: %s %s", r.Method, r.URL)
			status, body = http.StatusNotFound, `{}`
		}
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
	// Nil stores keep account/session state in memory and avoid runtime data files.
	f.handler = newApp("app.fixture.invalid", xiaomi{}, nil, lx, "", "", false)
	login := f.request(http.MethodPost, "/api/auth/login", `{"username":"listener","password":"fixture-user-password"}`, "", false)
	if login.Code != http.StatusOK {
		t.Fatalf("fixture login status = %d, body = %s", login.Code, login.Body.String())
	}
	for _, cookie := range login.Result().Cookies() {
		if cookie.Name == userCookie {
			f.cookie = cookie
		}
	}
	if f.cookie == nil {
		t.Fatal("fixture login did not issue a session cookie")
	}
	return f
}

func (f *sourceDeleteFixture) request(method, path, body, password string, loggedIn bool) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://app.fixture.invalid"+path, strings.NewReader(body))
	r.Header.Set("Origin", "http://app.fixture.invalid")
	r.Header.Set("Content-Type", "application/json")
	if password != "" {
		r.Header.Set("X-LX-Password", password)
	}
	if loggedIn && f.cookie != nil {
		r.AddCookie(f.cookie)
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w
}

func TestSourceDeleteRemovesPublicSource(t *testing.T) {
	f := newSourceDeleteFixture(t)
	w := f.request(http.MethodPost, "/api/mihome/source/delete", `{"id":"  remove.js  "}`, "fixture-admin", true)
	var result struct {
		OK bool   `json:"ok"`
		ID string `json:"id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || !result.OK || result.ID != "remove.js" {
		t.Fatalf("delete = %d %s; want ok and removed ID", w.Code, w.Body.String())
	}
	if f.deleteCalls != 1 || f.adminChecks != 1 {
		t.Fatalf("delete calls/checks = %d/%d, want 1/1", f.deleteCalls, f.adminChecks)
	}
	listed := f.request(http.MethodGet, "/api/mihome/sources", "", "", true)
	var list struct {
		Sources []lxSource `json:"sources"`
	}
	if err := json.Unmarshal(listed.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if listed.Code != http.StatusOK || len(list.Sources) != 1 || list.Sources[0].ID != "keep.js" {
		t.Fatalf("sources after delete = %d %s", listed.Code, listed.Body.String())
	}
}

func TestSourceDeleteRejectsInvalidInput(t *testing.T) {
	for name, body := range map[string]string{
		"malformed":     `{`,
		"missing":       `{}`,
		"blank":         `{"id":"  "}`,
		"null":          `null`,
		"wrong type":    `{"id":12}`,
		"trailing":      `{"id":"remove.js"}{}`,
		"unknown field": `{"id":"remove.js","username":"other"}`,
		"unsafe flag":   `{"id":"remove.js","allowUnsafe":true}`,
		"long id":       `{"id":"` + strings.Repeat("a", 201) + `"}`,
		"oversize body": `{"id":"` + strings.Repeat("a", 4096) + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newSourceDeleteFixture(t)
			w := f.request(http.MethodPost, "/api/mihome/source/delete", body, "fixture-admin", true)
			if w.Code != http.StatusBadRequest || f.deleteCalls != 0 || f.adminChecks != 0 {
				t.Fatalf("invalid input = %d %s, calls/checks = %d/%d", w.Code, w.Body.String(), f.deleteCalls, f.adminChecks)
			}
		})
	}
}

func TestSourceDeleteRequiresLoginAndAdminPassword(t *testing.T) {
	for _, test := range []struct {
		name, password string
		loggedIn       bool
		status         int
		needsPassword  bool
	}{
		{"logged out", "fixture-admin", false, http.StatusUnauthorized, false},
		{"missing password", "", true, http.StatusForbidden, true},
		{"wrong password", "wrong", true, http.StatusForbidden, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newSourceDeleteFixture(t)
			w := f.request(http.MethodPost, "/api/mihome/source/delete", `{"id":"remove.js"}`, test.password, test.loggedIn)
			var result struct {
				NeedsAdminPassword bool `json:"needsAdminPassword"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if w.Code != test.status || result.NeedsAdminPassword != test.needsPassword || f.deleteCalls != 0 {
				t.Fatalf("auth = %d %s, delete calls = %d", w.Code, w.Body.String(), f.deleteCalls)
			}
		})
	}
}

func TestSourceDeletePropagatesUpstreamFailure(t *testing.T) {
	for _, test := range []struct {
		name          string
		status        int
		body          string
		err           error
		want          int
		needsPassword bool
	}{
		{"unauthorized", 401, `{"error":"rejected"}`, nil, 403, true},
		{"forbidden", 403, `{"error":"rejected"}`, nil, 403, true},
		{"missing source", 500, "源不存在", nil, 502, false},
		{"rejected result", 200, `{"success":false,"error":"rejected"}`, nil, 502, false},
		{"empty result", 200, `{}`, nil, 502, false},
		{"malformed reply", 200, `{`, nil, 502, false},
		{"network failure", 0, "", fmt.Errorf("fixture unavailable"), 502, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newSourceDeleteFixture(t)
			f.deleteStatus, f.deleteBody, f.deleteErr = test.status, test.body, test.err
			w := f.request(http.MethodPost, "/api/mihome/source/delete", `{"id":"remove.js"}`, "fixture-admin", true)
			var result struct {
				OK                 bool `json:"ok"`
				NeedsAdminPassword bool `json:"needsAdminPassword"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if w.Code != test.want || result.OK || result.NeedsAdminPassword != test.needsPassword || f.deleteCalls != 1 {
				t.Fatalf("upstream failure = %d %s, delete calls = %d", w.Code, w.Body.String(), f.deleteCalls)
			}
		})
	}
}

func TestSourceDeleteRequiresSameOriginPOST(t *testing.T) {
	f := newSourceDeleteFixture(t)
	w := f.request(http.MethodGet, "/api/mihome/source/delete", "", "fixture-admin", true)
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d, want 405", w.Code)
	}
	r := httptest.NewRequest(http.MethodPost, "http://app.fixture.invalid/api/mihome/source/delete", strings.NewReader(`{"id":"remove.js"}`))
	r.Header.Set("Origin", "http://other.fixture.invalid")
	r.Header.Set("X-LX-Password", "fixture-admin")
	r.AddCookie(f.cookie)
	w = httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden || f.deleteCalls != 0 {
		t.Fatalf("cross-origin delete = %d, calls = %d", w.Code, f.deleteCalls)
	}
}

func TestSourceDeleteLimitsRepeatedOperations(t *testing.T) {
	f := newSourceDeleteFixture(t)
	for i := 0; i < 60; i++ {
		w := f.request(http.MethodPost, "/api/mihome/source/delete", `{"id":"remove.js"}`, "fixture-admin", true)
		if w.Code != http.StatusOK {
			t.Fatalf("delete %d = %d %s", i+1, w.Code, w.Body.String())
		}
	}
	w := f.request(http.MethodPost, "/api/mihome/source/delete", `{"id":"remove.js"}`, "fixture-admin", true)
	if w.Code != http.StatusTooManyRequests || f.deleteCalls != 60 || f.adminChecks != 60 {
		t.Fatalf("rate limit = %d, calls/checks = %d/%d", w.Code, f.deleteCalls, f.adminChecks)
	}
}
