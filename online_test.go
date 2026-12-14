package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

const testLXPassword = "test-admin"

// fakeLX is a loopback stand-in for lxserver: no real network, no real sources.
func fakeLX(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/music/search", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Query().Get("type") != "song" {
			t.Error("unexpected LX search request")
		}
		if r.URL.Query().Get("name") == "" || r.URL.Query().Get("limit") == "" {
			t.Error("LX search lost its parameters")
		}
		source := r.URL.Query().Get("source")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"list": []any{
				map[string]any{
					"name": "测试歌曲 A", "singer": "测试歌手", "source": source,
					"songmid": "1001", "albumName": "测试专辑", "interval": "03:20",
					"types": []string{"320k"},
				},
				map[string]any{
					"name": "测试歌曲 B", "singer": "另一位歌手", "source": source,
					"songmid": "1002", "interval": "00:30",
				},
			},
			"total": 2,
		})
	})
	mux.HandleFunc("/api/music/url", func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			SongInfo map[string]any `json:"songInfo"`
			Quality  string         `json:"quality"`
		}
		if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&input) != nil {
			w.WriteHeader(400)
			return
		}
		if input.SongInfo["source"] != "kw" || input.SongInfo["songmid"] == "" || input.Quality == "" {
			t.Errorf("LX resolve got an incomplete songInfo: %+v", input)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"url":     "http://media.example.test/" + input.SongInfo["songmid"].(string) + ".mp3",
			"quality": input.Quality, "source": "kw",
		})
	})
	auth := func(w http.ResponseWriter, r *http.Request) bool {
		if r.Header.Get("x-frontend-auth") != testLXPassword {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"success":false,"error":"需要管理员身份"}`))
			return false
		}
		return true
	}
	mux.HandleFunc("/api/custom-source/list", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		_ = json.NewEncoder(w).Encode([]any{
			map[string]any{"id": "demo.js", "name": "演示音源", "version": "1.0.0", "author": "fixture", "enabled": true, "supportedSources": []string{"kw", "wy"}},
		})
	})
	mux.HandleFunc("/api/custom-source/import", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		var input struct {
			URL      string `json:"url"`
			Username string `json:"username"`
		}
		if json.NewDecoder(r.Body).Decode(&input) != nil || input.URL == "" || input.Username != "open" {
			t.Errorf("LX import body was not forwarded: %+v", input)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "id": "imported.js", "filename": "imported", "supportedSources": []string{"kw"}})
	})
	mux.HandleFunc("/api/custom-source/upload", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		var input struct {
			Filename string `json:"filename"`
			Content  string `json:"content"`
			Username string `json:"username"`
		}
		if json.NewDecoder(r.Body).Decode(&input) != nil || input.Content == "" || input.Username != "open" {
			t.Errorf("LX upload body was not forwarded: %+v", input)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "id": "uploaded.js", "filename": input.Filename})
	})
	mux.HandleFunc("/api/custom-source/toggle", func(w http.ResponseWriter, r *http.Request) {
		if !auth(w, r) {
			return
		}
		var input struct {
			ID      string `json:"id"`
			Enabled bool   `json:"enabled"`
		}
		if json.NewDecoder(r.Body).Decode(&input) != nil || input.ID == "" {
			t.Error("LX toggle body was not forwarded")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "enabled": input.Enabled})
	})
	return httptest.NewServer(mux)
}

func TestOnlineSearchResolveAndSources(t *testing.T) {
	const host = "127.0.0.1:9528"
	upstream := fakeLX(t)
	defer upstream.Close()
	lx, err := newLXClient(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	media, err := newMediaStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store := &lxAddressStore{path: filepath.Join(t.TempDir(), "lx-address")}
	handler := loginWrap(t, newConfiguredApp(host, xiaomi{transport: &fixture{t: t}}, media, lx, testLXPassword, "", false, nil, store), testLXPassword)
	fetch := func(method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://"+host+api+"/"+path, strings.NewReader(body))
		if method == http.MethodPost {
			r.Header.Set("Origin", "http://"+host)
		}
		for key, value := range headers {
			r.Header.Set(key, value)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	search := fetch("GET", "songs?q=测试&source=kw&limit=5", "", nil)
	var found struct {
		Songs  []lxSong `json:"songs"`
		Source string   `json:"source"`
	}
	if search.Code != 200 || json.Unmarshal(search.Body.Bytes(), &found) != nil || len(found.Songs) != 2 || found.Songs[0].Name != "测试歌曲 A" {
		t.Fatalf("search failed: %d %s", search.Code, search.Body.String())
	}
	if found.Songs[0].ID == found.Songs[1].ID || len(found.Songs[0].ID) != 16 {
		t.Fatalf("song ids are not stable opaque keys: %+v", found.Songs)
	}
	if strings.Contains(search.Body.String(), "songmid") || strings.Contains(search.Body.String(), "types") {
		t.Fatal("raw platform fields leaked to the browser")
	}
	resolved := fetch("POST", "song", `{"id":"`+found.Songs[0].ID+`"}`, nil)
	var local struct {
		URL        string `json:"url"`
		Target     string `json:"target"`
		DurationMs int64  `json:"durationMs"`
	}
	if resolved.Code != 200 || json.Unmarshal(resolved.Body.Bytes(), &local) != nil ||
		local.URL != "http://media.example.test/1001.mp3" || local.Target != "local" || local.DurationMs != 200000 {
		t.Fatalf("local resolve failed: %d %s", resolved.Code, resolved.Body.String())
	}
	if w := fetch("POST", "song", `{"id":"missing"}`, nil); w.Code != 404 {
		t.Fatalf("expired id accepted: %d", w.Code)
	}
	if w := fetch("POST", "song", `{"id":"`+found.Songs[0].ID+`","target":"speaker"}`, nil); w.Code != 409 {
		t.Fatalf("speaker target accepted without a bound/shared speaker: %d", w.Code)
	}
	if w := fetch("POST", "song", `{"id":"`+found.Songs[0].ID+`","quality":"384k"}`, nil); w.Code != 400 {
		t.Fatalf("unknown quality accepted: %d", w.Code)
	}
	if w := fetch("GET", "songs?q=", "", nil); w.Code != 400 {
		t.Fatalf("empty query accepted: %d", w.Code)
	}

	if w := fetch("GET", "sources", "", nil); w.Code != 200 {
		t.Fatalf("source list with the default password failed: %d %s", w.Code, w.Body.String())
	}
	if w := fetch("GET", "sources", "", map[string]string{"X-LX-Password": "wrong"}); w.Code != 403 {
		t.Fatalf("wrong lx password accepted: %d", w.Code)
	}
	var sources struct {
		Sources []lxSource `json:"sources"`
	}
	list := fetch("GET", "sources", "", map[string]string{"X-LX-Password": testLXPassword})
	if json.Unmarshal(list.Body.Bytes(), &sources) != nil || len(sources.Sources) != 1 || sources.Sources[0].ID != "demo.js" {
		t.Fatalf("unexpected source list: %s", list.Body.String())
	}
	if w := fetch("POST", "source/import", `{"url":"https://example.test/source.js"}`, map[string]string{"X-LX-Password": testLXPassword}); w.Code != 200 {
		t.Fatalf("URL import failed: %d %s", w.Code, w.Body.String())
	}
	if w := fetch("POST", "source/import", `{"script":"lx.send('inited', {sources:{}})"}`, map[string]string{"X-LX-Password": testLXPassword}); w.Code != 200 {
		t.Fatalf("script import failed: %d %s", w.Code, w.Body.String())
	}
	if w := fetch("POST", "source/import", `{"url":"file:///c:/source.js"}`, nil); w.Code != 400 {
		t.Fatalf("file URL accepted: %d", w.Code)
	}
	if w := fetch("POST", "source/toggle", `{"id":"demo.js","enabled":false}`, map[string]string{"X-LX-Password": testLXPassword}); w.Code != 200 {
		t.Fatalf("toggle failed: %d %s", w.Code, w.Body.String())
	}
}

func TestLXAddressSwitch(t *testing.T) {
	const host = "127.0.0.1:9528"
	first := fakeLX(t)
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/music/search" {
			w.WriteHeader(404)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"list": []any{map[string]any{"name": "迁移后的歌曲", "singer": "另一个服务", "songmid": "b1", "source": "kw"}},
		})
	}))
	defer second.Close()
	lx, err := newLXClient(first.URL)
	if err != nil {
		t.Fatal(err)
	}
	media, err := newMediaStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store := &lxAddressStore{path: filepath.Join(t.TempDir(), "lx-address")}
	handler := loginWrap(t, newConfiguredApp(host, xiaomi{transport: &fixture{t: t}}, media, lx, testLXPassword, "", false, nil, store), testLXPassword)
	fetch := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://"+host+api+"/"+path, strings.NewReader(body))
		if method == http.MethodPost {
			r.Header.Set("Origin", "http://"+host)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}

	var current struct {
		Address string `json:"address"`
	}
	if w := fetch("GET", "lx", ""); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &current) != nil || current.Address != first.URL {
		t.Fatalf("default address not reported: %d %s", w.Code, w.Body.String())
	}
	if w := fetch("POST", "lx", `{"address":"`+second.URL+`"}`); w.Code != 200 {
		t.Fatalf("address switch failed: %d %s", w.Code, w.Body.String())
	}
	search := fetch("GET", "songs?q=测试&source=kw&limit=5", "")
	var found struct {
		Songs []lxSong `json:"songs"`
	}
	if search.Code != 200 || json.Unmarshal(search.Body.Bytes(), &found) != nil || len(found.Songs) != 1 || found.Songs[0].Name != "迁移后的歌曲" {
		t.Fatalf("search did not use the new address: %d %s", search.Code, search.Body.String())
	}
	for _, bad := range []string{`{"address":""}`, `{"address":"ftp://127.0.0.1:9527"}`, `{"address":"http://user@host:9527"}`, `{"address":"not a url"}`} {
		if w := fetch("POST", "lx", bad); w.Code != 400 {
			t.Errorf("invalid address %s accepted: %d", bad, w.Code)
		}
	}
	if w := fetch("GET", "lx", ""); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &current) != nil || current.Address != second.URL {
		t.Fatalf("invalid switch changed the address: %d %s", w.Code, w.Body.String())
	}
	// Rebuild the app with the original command-line address to simulate a restart.
	restarted := loginWrap(t, newConfiguredApp(host, xiaomi{transport: &fixture{t: t}}, media, lx, testLXPassword, "", false, nil, store), testLXPassword)
	r := httptest.NewRequest("GET", "http://"+host+api+"/lx", nil)
	w := httptest.NewRecorder()
	restarted.ServeHTTP(w, r)
	current.Address = ""
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &current) != nil || current.Address != second.URL {
		t.Fatalf("saved address was not restored after restart: %d %s", w.Code, w.Body.String())
	}
}

func TestLXClientValidation(t *testing.T) {
	for _, address := range []string{"", "ftp://127.0.0.1:9527", "http://", "http://user@127.0.0.1:9527"} {
		if _, err := newLXClient(address); err == nil {
			t.Errorf("accepted invalid LX address %q", address)
		}
	}
	if _, err := newLXClient("http://127.0.0.1:9527/"); err != nil {
		t.Fatal(err)
	}
}
