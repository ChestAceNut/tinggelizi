package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

type favoriteMeta struct {
	SearchID string `json:"searchId"`
	Name     string `json:"name"`
	Singer   string `json:"singer,omitempty"`
	Album    string `json:"album,omitempty"`
	Cover    string `json:"cover,omitempty"`
}

type favoritesStore struct {
	mu   sync.Mutex
	path string
	data map[string][]favoriteMeta
}

func (a *app) favorites() *favoritesStore {
	a.authMu.Lock()
	defer a.authMu.Unlock()
	if a.favoritesStore == nil {
		dir := "."
		if a.lxStore != nil && a.lxStore.path != "" {
			dir = filepath.Dir(a.lxStore.path)
		}
		store := &favoritesStore{path: filepath.Join(dir, "favorites.json"), data: map[string][]favoriteMeta{}}
		if raw, err := os.ReadFile(store.path); err == nil {
			_ = json.Unmarshal(raw, &store.data)
			if store.data == nil {
				store.data = map[string][]favoriteMeta{}
			}
		}
		a.favoritesStore = store
	}
	return a.favoritesStore
}

func (a *app) favoritesEndpoint(w http.ResponseWriter, r *http.Request) {
	user, ok := a.requireUser(w, r)
	if !ok {
		return
	}
	store := a.favorites()
	if r.Method == http.MethodGet {
		store.mu.Lock()
		list := append([]favoriteMeta(nil), store.data[user.Name]...)
		store.mu.Unlock()
		if list == nil {
			list = []favoriteMeta{}
		}
		writeJSON(w, 200, map[string]any{"favorites": list})
		return
	}
	var input struct {
		Favorites []favoriteMeta `json:"favorites"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if dec.Decode(&input) != nil || dec.Decode(new(any)) != io.EOF || len(input.Favorites) > 2000 {
		rejected(w, 400, "收藏参数无效。")
		return
	}
	seen := map[string]bool{}
	list := make([]favoriteMeta, 0, len(input.Favorites))
	for _, item := range input.Favorites {
		item.SearchID = strings.TrimSpace(item.SearchID)
		if item.SearchID == "" || len(item.SearchID) > 128 || seen[item.SearchID] ||
			len(item.Name) > 300 || len(item.Singer) > 300 || len(item.Album) > 300 || len(item.Cover) > 2048 {
			continue
		}
		if item.Cover != "" && !strings.HasPrefix(item.Cover, "/api/") {
			u, err := url.Parse(item.Cover)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
				item.Cover = ""
			}
		}
		seen[item.SearchID] = true
		list = append(list, item)
	}
	store.mu.Lock()
	old, had := store.data[user.Name]
	store.data[user.Name] = list
	raw, err := json.Marshal(store.data)
	if err == nil {
		err = writeFileAtomic(store.path, string(raw), 0o600)
	}
	if err != nil {
		if had {
			store.data[user.Name] = old
		} else {
			delete(store.data, user.Name)
		}
		store.mu.Unlock()
		rejected(w, 500, "收藏保存失败。")
		return
	}
	store.mu.Unlock()
	writeJSON(w, 200, map[string]any{"ok": true, "favorites": list})
}
