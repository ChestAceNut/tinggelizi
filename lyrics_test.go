package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestLyricsUsesCachedSongAndExtractsCover(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/music/lyric" || r.URL.Query().Get("songmid") != "42" {
			t.Errorf("unexpected lyric request: %s", r.URL)
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"lyric": "[00:01.00]第一句"})
	}))
	defer server.Close()
	lx, err := newLXClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	a := &app{lx: lx, songs: map[string]songEntry{}}
	a.storeSong(songEntry{song: lxSong{ID: "cached", Name: "歌名"}, expires: time.Now().Add(time.Hour), raw: json.RawMessage(`{"name":"歌名","songmid":"42","img":"https://example.com/cover.jpg"}`)})
	req := httptest.NewRequest(http.MethodGet, "/api/mihome/lyrics?id=cached", nil)
	rec := httptest.NewRecorder()
	a.lyrics(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "第一句") || !strings.Contains(rec.Body.String(), "/api/mihome/cover?id=cached") {
		t.Fatalf("unexpected response: %d %s", rec.Code, rec.Body.String())
	}
}
func TestLyricsUnknownSongIsNotAnError(t *testing.T) {
	a := &app{songs: map[string]songEntry{}}
	rec := httptest.NewRecorder()
	a.lyrics(rec, httptest.NewRequest(http.MethodGet, "/api/mihome/lyrics?id=missing", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"lyric":""`) {
		t.Fatalf("unexpected response: %d %s", rec.Code, rec.Body.String())
	}
}

func TestLyricsFindsSpeakerTitle(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/music/search":
			if r.URL.Query().Get("name") != "玩就玩派对 - 语音表哥、怀秋" || r.URL.Query().Get("source") != "tx" {
				t.Errorf("search = %s", r.URL)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"list": []map[string]any{{"name": "玩就玩派对", "singer": "语音表哥、怀秋", "songmid": "party", "img": "https://example.com/party.jpg"}}})
		case "/api/music/lyric":
			_ = json.NewEncoder(w).Encode(map[string]string{"lyric": "[00:00.00]测试歌词"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	lx, err := newLXClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	a := &app{lx: lx, songs: map[string]songEntry{}}
	rec := httptest.NewRecorder()
	a.lyrics(rec, httptest.NewRequest(http.MethodGet, "/api/mihome/lyrics?title="+url.QueryEscape("玩就玩派对 - 语音表哥、怀秋"), nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "测试歌词") {
		t.Fatalf("response = %d %s", rec.Code, rec.Body.String())
	}
}

func TestSearchSongsPagination(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") != "2" || r.URL.Query().Get("limit") != "20" {
			t.Errorf("pagination query = %s", r.URL.RawQuery)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"list": []map[string]any{{"name": "第二页歌曲", "singer": "歌手", "songmid": "page-2"}}})
	}))
	defer server.Close()
	lx, err := newLXClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	a := &app{lx: lx, songs: map[string]songEntry{}}
	rec := httptest.NewRecorder()
	a.searchSongs(rec, httptest.NewRequest(http.MethodGet, "/api/mihome/songs?q=test&source=kw&page=2&limit=20", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"page":2`) || !strings.Contains(rec.Body.String(), "第二页歌曲") {
		t.Fatalf("response = %d %s", rec.Code, rec.Body.String())
	}
}

func TestLyricsForwardsCapturedLXParameters(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expected := map[string]string{
			"source": "kw", "songmid": "642929593", "name": "我不难过", "singer": "en (王翊恩)",
			"hash": "", "interval": "04:49", "copyrightId": "", "albumId": "101533891",
			"lrcUrl": "", "mrcUrl": "", "trcUrl": "", "preferLocal": "1",
		}
		for key, want := range expected {
			values, present := r.URL.Query()[key]
			if !present || len(values) != 1 || values[0] != want {
				t.Errorf("query %s = %q, present = %v; want %q", key, values, present, want)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"lyric": "[00:01.00]第一句"})
	}))
	defer server.Close()
	lx, err := newLXClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	raw := json.RawMessage(`{"source":"kw","songmid":"642929593","name":"我不难过","singer":"en (王翊恩)","hash":"","interval":"04:49","copyrightId":"","albumId":"101533891","lrcUrl":"","mrcUrl":"","trcUrl":""}`)
	result, err := lx.lyric(context.Background(), raw)
	if err != nil || result["lyric"] != "[00:01.00]第一句" {
		t.Fatalf("result = %#v, err = %v", result, err)
	}
}

func TestDecodeLyricEnvelopes(t *testing.T) {
	fixtures := []string{
		"[00:01.00]第一句",
		"{\"code\":0,\"data\":{\"lyric\":\"[00:01.00]第一句\"}}",
		"{\"code\":0,\"data\":\"[00:01.00]第一句\"}",
		"{\"code\":0,\"data\":{\"content\":\"{\\\"lyric\\\":\\\"[00:01.00]第一句\\\"}\"}}",
	}
	for _, fixture := range fixtures {
		if got := decodeLyric([]byte(fixture)); got != "[00:01.00]第一句" {
			t.Errorf("decodeLyric(%s) = %q", fixture, got)
		}
	}
}

func TestAudioInfoCoverURLAlias(t *testing.T) {
	body := []byte("{\"code\":0,\"data\":[{\"audioId\":\"42\",\"name\":\"歌名\",\"coverURL\":\"https://example.com/cover.jpg\"}]}")
	item, ok := decodeAudioInfo(body, "42")
	if !ok || item.coverURL() != "https://example.com/cover.jpg" {
		t.Fatalf("cover alias was not decoded: %#v, %v", item, ok)
	}
}

func TestLyricsFallsBackAcrossSources(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/music/search":
			if r.URL.Query().Get("source") == "tx" {
				_ = json.NewEncoder(w).Encode(map[string]any{"list": []any{}})
				return
			}
			if r.URL.Query().Get("source") != "kw" {
				t.Errorf("unexpected source = %q", r.URL.Query().Get("source"))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"list": []map[string]any{{"name": "是表哥吗", "singer": "苏朴文", "songmid": "tx-match"}}})
		case "/api/music/lyric":
			if r.URL.Query().Get("source") != "kw" || r.URL.Query().Get("songmid") != "tx-match" {
				t.Errorf("unexpected lyric request = %s", r.URL)
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"lyric": "[00:00.00]回退歌词"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	lx, err := newLXClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	a := &app{lx: lx, songs: map[string]songEntry{}}
	rec := httptest.NewRecorder()
	a.lyrics(rec, httptest.NewRequest(http.MethodGet, "/api/mihome/lyrics?title="+url.QueryEscape("是表哥吗 - 苏朴文"), nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "回退歌词") {
		t.Fatalf("response = %d %s", rec.Code, rec.Body.String())
	}
}
