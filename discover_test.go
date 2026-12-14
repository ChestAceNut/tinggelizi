package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeLXDiscover stands in for lxserver's singer/album/leaderboard endpoints.
func fakeLXDiscover(t *testing.T) *httptest.Server {
	t.Helper()
	song := map[string]any{
		"name": "热门歌曲", "singer": "测试歌手", "songmid": "2001",
		"albumName": "测试专辑", "interval": "04:00", "img": "https://img.example.test/a.jpg",
		"types": []any{map[string]any{"type": "128k"}, map[string]any{"type": "flac"}},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/music/search", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("type") {
		case "singer":
			_ = json.NewEncoder(w).Encode(map[string]any{"list": []any{
				map[string]any{"id": 123, "name": "测试歌手", "picUrl": "https://img.example.test/s.jpg", "musicSize": 88, "albumSize": 9},
			}, "total": 1})
		case "album":
			_ = json.NewEncoder(w).Encode(map[string]any{"list": []any{
				map[string]any{"id": "alb1", "name": "测试专辑", "picUrl": "https://img.example.test/al.jpg", "artistName": "测试歌手", "size": 10, "publishTime": "2024-01-02"},
			}, "total": 1})
		default:
			t.Errorf("unexpected search type %q", r.URL.Query().Get("type"))
			w.WriteHeader(500)
		}
	})
	mux.HandleFunc("/api/music/artistSongs", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("id") != "123" {
			t.Errorf("artistSongs id = %q", r.URL.Query().Get("id"))
		}
		_ = json.NewEncoder(w).Encode([]any{song}) // bare array, like lxserver
	})
	mux.HandleFunc("/api/music/albumSongs", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("id") != "alb1" {
			t.Errorf("albumSongs id = %q", r.URL.Query().Get("id"))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"list": []any{song}, "name": "测试专辑", "artistName": "测试歌手", "desc": "简介"})
	})
	mux.HandleFunc("/api/music/leaderboard/boards", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"list": []any{
			map[string]any{"id": "kw__16", "name": "酷我飙升榜", "bangid": "16"},
		}, "source": "kw"})
	})
	mux.HandleFunc("/api/music/leaderboard/list", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("bangid") != "16" {
			t.Errorf("leaderboard bangid = %q", r.URL.Query().Get("bangid"))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"list": []any{song}, "total": 1})
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func discoverApp(t *testing.T) *app {
	t.Helper()
	client, err := newLXClient(fakeLXDiscover(t).URL)
	if err != nil {
		t.Fatal(err)
	}
	return &app{lx: client, songs: map[string]songEntry{}}
}

func getJSON(t *testing.T, handler http.HandlerFunc, target string) (int, map[string]any) {
	t.Helper()
	recorder := httptest.NewRecorder()
	handler(recorder, httptest.NewRequest(http.MethodGet, target, nil))
	var body map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s: invalid JSON %q", target, recorder.Body.String())
	}
	return recorder.Code, body
}

func TestDiscoverSingerAlbumChart(t *testing.T) {
	a := discoverApp(t)

	code, body := getJSON(t, a.discoverSearch, "/api/mihome/discover?type=singer&q=测试&source=kw")
	items, _ := body["items"].([]any)
	if code != 200 || len(items) != 1 {
		t.Fatalf("singer search: %d %+v", code, body)
	}
	singer := items[0].(map[string]any)
	if singer["name"] != "测试歌手" || !strings.Contains(singer["detail"].(string), "88 首歌") {
		t.Fatalf("singer row: %+v", singer)
	}
	if strings.Contains(singer["id"].(string), "123") && len(singer["id"].(string)) < 8 {
		t.Fatalf("raw singer id leaked: %+v", singer)
	}

	code, body = getJSON(t, a.artistDetail, "/api/mihome/artist?id="+singer["id"].(string))
	songs, _ := body["songs"].([]any)
	if code != 200 || len(songs) != 1 {
		t.Fatalf("artist detail: %d %+v", code, body)
	}
	hot := songs[0].(map[string]any)
	if hot["quality"] != "无损" || hot["cover"] == "" {
		t.Fatalf("song quality/cover missing: %+v", hot)
	}
	if _, ok := a.takeSong(hot["id"].(string)); !ok {
		t.Fatal("artist song was not cached for playback")
	}

	_, body = getJSON(t, a.discoverSearch, "/api/mihome/discover?type=album&q=测试&source=kw")
	album := body["items"].([]any)[0].(map[string]any)
	code, body = getJSON(t, a.albumDetail, "/api/mihome/album?id="+album["id"].(string))
	if code != 200 || len(body["songs"].([]any)) != 1 || body["album"].(map[string]any)["detail"] != "简介" {
		t.Fatalf("album detail: %d %+v", code, body)
	}

	_, body = getJSON(t, a.chartBoards, "/api/mihome/charts?source=kw")
	board := body["items"].([]any)[0].(map[string]any)
	code, body = getJSON(t, a.chartSongs, "/api/mihome/chart?id="+board["id"].(string))
	if code != 200 || len(body["songs"].([]any)) != 1 || body["total"].(float64) != 1 {
		t.Fatalf("chart songs: %d %+v", code, body)
	}

	if code, _ := getJSON(t, a.discoverSearch, "/api/mihome/discover?type=playlist&q=x"); code != 400 {
		t.Fatalf("bad type accepted: %d", code)
	}
	if code, _ := getJSON(t, a.artistDetail, "/api/mihome/artist?id=nope"); code != 404 {
		t.Fatalf("unknown artist accepted: %d", code)
	}
}

func TestDecodeSingerFieldVariants(t *testing.T) {
	// Shapes normalised by lxserver extendSearch per platform, plus raw
	// fallbacks if a platform renames fields.
	cases := []struct{ source, raw, name string }{
		{"kw", `{"id":"kw1","name":"酷我歌手","picUrl":"https://img.example.test/kw.jpg","musicSize":10,"albumSize":2}`, "酷我歌手"},
		{"wy", `{"id":456,"name":"网易歌手","picUrl":"https://img.example.test/wy.jpg","alias":["别名"],"albumSize":3}`, "网易歌手"},
		{"tx", `{"id":"txmid","mid":"txmid","name":"QQ歌手","picUrl":"https://img.example.test/tx.jpg","albumSize":4}`, "QQ歌手"},
		{"kg", `{"AuthorId":789,"AuthorName":"酷狗歌手","Avatar":"https://img.example.test/kg.jpg","AudioCount":20,"AlbumCount":5}`, "酷狗歌手"},
		{"mg", `{"id":"mg1","name":"咪咕歌手","singerPicUrl":"https://img.example.test/mg.jpg","songCount":30,"albumCount":6}`, "咪咕歌手"},
	}
	for _, tc := range cases {
		entry, ok := decodeEntity("singer", tc.source, json.RawMessage(tc.raw))
		if !ok || entry.entity.Name != tc.name || entry.rawID == "" || entry.entity.Cover == "" {
			t.Fatalf("%s singer decode: ok=%v %+v", tc.source, ok, entry)
		}
		if tc.source == "wy" && !strings.Contains(entry.entity.Detail, "别名") {
			t.Fatalf("wy alias missing from detail: %+v", entry.entity)
		}
	}
}
