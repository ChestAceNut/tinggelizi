package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDecodeVoiceRequests(t *testing.T) {
	nlp := `{"meta":{"request_id":"voice-1","timestamp":1760000000000},"response":{"answer":[{"domain":"music","action":"play","intention":{"query":"播放山外"}}]}}`
	info, _ := json.Marshal(map[string]any{"result": []any{map[string]any{"nlp": nlp}}})
	data, _ := json.Marshal(map[string]any{"code": 0, "info": string(info)})
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.FormValue("method") != "nlp_result_get" || r.FormValue("path") != "mibrain" {
			t.Errorf("unexpected voice request")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"data":` + string(data) + `}`))
	}))
	defer server.Close()
	x := xiaomi{transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		r.URL.Scheme = "http"
		r.URL.Host = strings.TrimPrefix(server.URL, "http://")
		return http.DefaultTransport.RoundTrip(r)
	})}
	requests, err := x.voiceRequests(context.Background(), &authorization{userID: "u", serviceToken: "t", deviceID: "d"}, "speaker", "M01")
	if err != nil || len(requests) != 1 || calls != 1 {
		t.Fatalf("requests=%+v err=%v calls=%d", requests, err, calls)
	}
	if requests[0].ID != "voice-1" || requests[0].Query != "播放山外" {
		t.Fatalf("unexpected request: %+v", requests[0])
	}
	if query, ok := voiceSongQuery(requests[0]); !ok || query != "山外" {
		t.Fatalf("query=%q ok=%v", query, ok)
	}
}

func TestVoiceSongQueryRejectsOtherDomains(t *testing.T) {
	for _, request := range []voiceRequest{{Query: "今天天气怎么样", Domain: "weather", Action: "answer"}, {Query: "暂停", Domain: "music", Action: "pause"}, {Query: "播放山外", Domain: "music", Action: "play"}} {
		query, ok := voiceSongQuery(request)
		if request.Action == "play" {
			if !ok || query != "山外" {
				t.Errorf("expected music, got %q %v", query, ok)
			}
		} else if ok {
			t.Errorf("unexpected takeover: %+v", request)
		}
	}
}

func TestVoiceLoopEndToEnd(t *testing.T) {
	originalNLP := `{"meta":{"request_id":"old","timestamp":1760000000000},"response":{"answer":[{"domain":"music","action":"play","intention":{"query":"播放旧歌"}}]}}`
	newNLP := `{"meta":{"request_id":"new","timestamp":1760000001000},"response":{"answer":[{"domain":"music","action":"play","intention":{"query":"播放山外"}}]}}`
	var current atomic.Value
	current.Store(originalNLP)
	var played atomic.Int32
	x := xiaomi{transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		_ = r.ParseForm()
		var payload []byte
		if r.FormValue("method") == "nlp_result_get" {
			info, _ := json.Marshal(map[string]any{"result": []any{map[string]any{"nlp": current.Load().(string)}}})
			data, _ := json.Marshal(map[string]any{"code": 0, "info": string(info)})
			payload, _ = json.Marshal(map[string]any{"code": 0, "data": json.RawMessage(data)})
		} else if r.FormValue("method") == "player_play_music" {
			played.Add(1)
			payload = []byte(`{"code":0,"data":{"code":0}}`)
		} else {
			payload = []byte(`{"code":0,"data":{"code":0}}`)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewReader(payload)), Request: r}, nil
	})}
	lxServer := newPreviewLXServer()
	defer lxServer.Close()
	lx, err := newLXClient(lxServer.URL)
	if err != nil {
		t.Fatal(err)
	}
	a := &app{xiaomi: x, lx: lx, remoteTitles: map[string]string{}, remoteRequests: map[string]time.Time{}}
	session := &browserSession{auth: &authorization{userID: "u", serviceToken: "t", deviceID: "d"}, state: accountState{Stage: "connected", Selected: "speaker"}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session.voiceCancel = cancel
	go a.voiceLoop(ctx, session, session.auth, "speaker", "M01")
	time.Sleep(3500 * time.Millisecond)
	current.Store(newNLP)
	deadline := time.Now().Add(5 * time.Second)
	for played.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(500 * time.Millisecond)
	cancel()
	session.mu.Lock()
	message := session.state.VoiceMessage
	session.mu.Unlock()
	if played.Load() != 1 {
		t.Fatalf("new voice request was not played exactly once: %d (%s)", played.Load(), message)
	}
}

func TestVoiceEnableAndPreviewFallback(t *testing.T) {
	lxServer := newPreviewLXServer()
	defer lxServer.Close()
	lx, err := newLXClient(lxServer.URL)
	if err != nil {
		t.Fatal(err)
	}
	a := &app{lx: lx, remoteTitles: map[string]string{}, remoteRequests: map[string]time.Time{}}
	session := &browserSession{auth: &authorization{userID: "u", serviceToken: "t", deviceID: "d"}, state: accountState{Stage: "connected", Selected: "speaker"}}
	a.startVoice(session)
	if !session.state.Voice || session.voiceCancel == nil {
		t.Fatal("voice was not enabled")
	}
	session.stopVoice()
	if session.state.Voice {
		t.Fatal("voice was not disabled")
	}
	entry, address, err := a.resolveBestSong(context.Background(), "山外")
	if err != nil || entry.duration != 210000 || address != "http://music.example/full.mp3" {
		t.Fatalf("entry=%+v address=%q err=%v", entry, address, err)
	}
}

func newPreviewLXServer() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/music/search" {
			interval := "01:00"
			if r.URL.Query().Get("source") == "kw" {
				interval = "03:30"
			}
			_, _ = w.Write([]byte(`{"list":[{"songmid":"` + r.URL.Query().Get("source") + `","name":"山外","singer":"苏朴文","interval":"` + interval + `"}]}`))
			return
		}
		if r.URL.Path == "/api/music/url" {
			_, _ = w.Write([]byte(`{"url":"http://music.example/full.mp3"}`))
			return
		}
		http.NotFound(w, r)
	}))
}

func TestVoiceRequestsConversationForL05C(t *testing.T) {
	records := `{"records":[{"query":"播放老人与海","time":1760000002000,"answers":[{"type":"TTS"}]},{"query":"今天天气怎么样","time":1760000001000,"answers":[]}]}`
	envelope, _ := json.Marshal(map[string]any{"code": 0, "data": records})
	var sawConversation, sawUbus bool
	x := xiaomi{transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "userprofile.mina.mi.com" {
			sawConversation = true
			if r.URL.Query().Get("hardware") != "L05C" || r.URL.Query().Get("source") != "dialogu" {
				t.Errorf("bad conversation query: %s", r.URL.RawQuery)
			}
			for _, name := range []string{"userId", "serviceToken", "deviceId"} {
				if _, err := r.Cookie(name); err != nil {
					t.Errorf("conversation missing %s cookie", name)
				}
			}
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewReader(envelope)), Request: r}, nil
		}
		sawUbus = true
		return &http.Response{StatusCode: 500, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
	})}
	requests, err := x.voiceRequests(context.Background(), &authorization{userID: "u", serviceToken: "t", deviceID: "d"}, "speaker", "L05C")
	if err != nil || len(requests) != 2 || !sawConversation || sawUbus {
		t.Fatalf("requests=%+v err=%v conversation=%v ubus=%v", requests, err, sawConversation, sawUbus)
	}
	if query, ok := voiceSongQuery(requests[0]); !ok || query != "老人与海" {
		t.Fatalf("newest query=%q ok=%v requests=%+v", query, ok, requests)
	}
}

func TestVoiceRequestsFallsBackToUbusWithConcreteError(t *testing.T) {
	nlp := `{"meta":{"request_id":"voice-2","timestamp":1760000000000},"response":{"answer":[{"domain":"music","action":"play","intention":{"query":"播放山外"}}]}}`
	info, _ := json.Marshal(map[string]any{"result": []any{map[string]any{"nlp": nlp}}})
	data, _ := json.Marshal(map[string]any{"code": 0, "info": string(info)})
	x := xiaomi{transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "userprofile.mina.mi.com" {
			return &http.Response{StatusCode: 502, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"code":0,"data":` + string(data) + `}`)), Request: r}, nil
	})}
	requests, err := x.voiceRequests(context.Background(), &authorization{userID: "u", serviceToken: "t", deviceID: "d"}, "speaker", "L05C")
	if err != nil || len(requests) != 1 || requests[0].Query != "播放山外" {
		t.Fatalf("fallback requests=%+v err=%v", requests, err)
	}
	// Both failing surfaces HTTP status/category, never credentials.
	x.transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 502, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
	})
	_, err = x.voiceRequests(context.Background(), &authorization{userID: "u", serviceToken: "secret-token", deviceID: "d"}, "speaker", "L05C")
	if err == nil || !strings.Contains(err.Error(), "HTTP 502") || strings.Contains(err.Error(), "secret-token") {
		t.Fatalf("expected concrete safe error, got %v", err)
	}
}

func TestTrialPlaybackDetection(t *testing.T) {
	for _, tc := range []struct {
		status *playback
		want   bool
	}{
		{&playback{Status: 1, Duration: 60029}, true},
		{&playback{Status: 1, Duration: 60000}, true},
		{&playback{Status: 2, Duration: 60029}, false},
		{&playback{Status: 1, Duration: 269000}, false},
		{nil, false},
	} {
		if got := isTrialPlayback(tc.status); got != tc.want {
			t.Errorf("isTrialPlayback(%+v)=%v want %v", tc.status, got, tc.want)
		}
	}
}

func TestVoiceTakeoverDefaultsOnAndExplicitOffPersists(t *testing.T) {
	if !signedOut().Voice {
		t.Fatal("fresh install must default voice takeover on")
	}
	a := &app{remoteTitles: map[string]string{}, remoteRequests: map[string]time.Time{}}
	session := &browserSession{
		owner: "alice",
		auth:  &authorization{userID: "u", serviceToken: "t", deviceID: "d"},
		state: accountState{Stage: "connected", Selected: "speaker", Voice: true},
	}
	if !session.voiceWanted() {
		t.Fatal("no saved preference must mean takeover on")
	}
	a.maybeStartVoice(session)
	if session.voiceCancel == nil || !session.state.Voice || !session.state.VoiceRunning {
		t.Fatal("default-on takeover did not auto-start with a selected speaker")
	}
	// Explicit off: stops now and auto-start must not override it.
	session.setVoiceDesired(false)
	session.stopVoiceLoop()
	a.maybeStartVoice(session)
	if session.voiceCancel != nil || session.state.Voice || session.state.VoiceRunning {
		t.Fatal("explicit off was overridden by auto-start")
	}
	// The explicit off survives a credential save/load round-trip.
	store := newMemoryCredentialStore()
	a.credentials = store
	a.saveCredentials(session)
	byUser, _, err := loadCredentialsMap(store)
	loaded := byUser["alice"]
	if err != nil || loaded.Voice == nil || *loaded.Voice {
		t.Fatalf("explicit off not persisted: %+v %v", loaded, err)
	}
	// No saved choice persists as nil (still default on next start).
	session.voiceDesired = nil
	a.saveCredentials(session)
	byUser, _, err = loadCredentialsMap(store)
	loaded = byUser["alice"]
	if err != nil || loaded.Voice != nil {
		t.Fatalf("unset preference must stay unset: %+v %v", loaded, err)
	}
	// Internal stops (expiry/logout) do not become an explicit off.
	session.setVoiceDesired(true)
	a.maybeStartVoice(session)
	session.stopVoiceLoop()
	if !session.voiceWanted() || session.state.VoiceRunning {
		t.Fatal("internal stop must keep the preference on")
	}
}

func TestParseVoiceIntentArtistAndSong(t *testing.T) {
	cases := []struct {
		query        string
		kind         voiceIntentKind
		artist, song string
		maybe        bool
		ok           bool
	}{
		{"播放周杰伦的歌", voiceArtistIntent, "周杰伦", "", false, true},
		{"播放歌手周杰伦", voiceArtistIntent, "周杰伦", "", false, true},
		{"小爱同学，播放歌手海鸣威的歌", voiceArtistIntent, "海鸣威", "", false, true},
		{"我想听周杰伦", voiceSongIntent, "", "周杰伦", true, true},
		{"我想听周杰伦的热门歌曲", voiceArtistIntent, "周杰伦", "", false, true},
		{"播放周杰伦的晴天", voiceSongIntent, "周杰伦", "晴天", false, true},
		{"播放海鸣威唱的老人与海", voiceSongIntent, "海鸣威", "老人与海", false, true},
		{"播放晴天", voiceSongIntent, "", "晴天", false, true},
		{"来一首老人与海", voiceSongIntent, "", "老人与海", false, true},
		{"暂停", 0, "", "", false, false},
		{"播放下一首", 0, "", "", false, false},
		{"随机播放", 0, "", "", false, false},
		{"音量大一点", 0, "", "", false, false},
		{"今天天气怎么样", 0, "", "", false, false},
	}
	for _, c := range cases {
		intent, ok := parseVoiceIntent(voiceRequest{Query: c.query, Domain: "music", Action: "play"})
		if ok != c.ok {
			t.Errorf("%q ok=%v want %v (%+v)", c.query, ok, c.ok, intent)
			continue
		}
		if !ok {
			continue
		}
		if intent.Kind != c.kind || intent.Artist != c.artist || intent.Song != c.song || intent.MaybeArtist != c.maybe {
			t.Errorf("%q intent=%+v want kind=%v artist=%q song=%q maybe=%v", c.query, intent, c.kind, c.artist, c.song, c.maybe)
		}
	}
}

func TestResumePositionMs(t *testing.T) {
	observed := time.Unix(1000, 0)
	// Trial heard 4s, resolving+dispatch took 5s: resume near 9s.
	if got := resumePositionMs(4000, observed, observed.Add(5*time.Second), 240000); got != 9000 {
		t.Fatalf("resume=%d want 9000", got)
	}
	if got := resumePositionMs(0, observed, observed, 240000); got != 0 {
		t.Fatalf("resume=%d want 0", got)
	}
	// Never seek past (near) the end of the full song.
	if got := resumePositionMs(59000, observed, observed.Add(10*time.Second), 65000); got != 60000 {
		t.Fatalf("resume cap=%d want 60000", got)
	}
	if !singerMatches("海鸣威", "海鸣威") || !singerMatches("海鸣威", "海鸣威、阿宝") || singerMatches("海鸣威", "周杰伦") {
		t.Fatal("singerMatches wrong")
	}
}

func TestVoiceArtistQueueHotSongsFIFO(t *testing.T) {
	var played atomic.Int32
	x := xiaomi{transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		_ = r.ParseForm()
		if r.FormValue("method") == "player_play_music" {
			played.Add(1)
		}
		payload := []byte(`{"code":0,"data":{"code":0}}`)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewReader(payload)), Request: r}, nil
	})}
	lxServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/music/search":
			if r.URL.Query().Get("type") == "singer" && r.URL.Query().Get("source") == "tx" {
				_, _ = w.Write([]byte(`{"list":[{"id":"s1","name":"海鸣威","picUrl":"http://img.example/a.jpg","musicSize":10}],"total":1}`))
				return
			}
			_, _ = w.Write([]byte(`{"list":[],"total":0}`))
		case "/api/music/artistSongs":
			_, _ = w.Write([]byte(`{"list":[{"songmid":"m1","name":"老人与海","singer":"海鸣威","interval":"04:00"},{"songmid":"m2","name":"你的承诺","singer":"海鸣威","interval":"03:30"},{"songmid":"m3","name":"老人与海","singer":"海鸣威","interval":"04:00"}]}`))
		case "/api/music/url":
			_, _ = w.Write([]byte(`{"url":"http://music.example/full.mp3"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer lxServer.Close()
	lx, err := newLXClient(lxServer.URL)
	if err != nil {
		t.Fatal(err)
	}
	a := &app{xiaomi: x, lx: lx, remoteTitles: map[string]string{}, remoteRequests: map[string]time.Time{}}
	session := &browserSession{auth: &authorization{userID: "u", serviceToken: "t", deviceID: "d"}, state: accountState{Stage: "connected", Selected: "speaker"}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session.voiceCancel = cancel
	intent, ok := parseVoiceIntent(voiceRequest{Query: "播放海鸣威的歌", Domain: "music", Action: "play"})
	if !ok {
		t.Fatal("artist intent not parsed")
	}
	a.handleVoiceIntent(ctx, session, session.auth, "speaker", intent)
	session.mu.Lock()
	queue := append([]queueItem{}, session.speakerQueue...)
	message := session.state.VoiceMessage
	session.mu.Unlock()
	if played.Load() != 1 || len(queue) != 2 {
		t.Fatalf("played=%d queue=%d message=%q", played.Load(), len(queue), message)
	}
	if queue[0].Name != "老人与海" || queue[0].URL == "" || queue[0].Status != "ready" {
		t.Fatalf("first item not ready full version: %+v", queue[0])
	}
	if queue[1].Name != "你的承诺" || queue[1].Status == "ready" && queue[1].URL == "" {
		t.Fatalf("second item should be pending FIFO: %+v", queue[1])
	}
	if !strings.Contains(message, "海鸣威") || !strings.Contains(message, "共 2 首") {
		t.Fatalf("message=%q", message)
	}
}

// A platform whose artistSongs returns a single song must not win over a
// platform with a real hot list, and 50 hot songs queue FIFO in full.
func TestVoiceArtistQueueFiftyAndThinPlatformSkipped(t *testing.T) {
	x := xiaomi{transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		payload := []byte(`{"code":0,"data":{"code":0}}`)
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(bytes.NewReader(payload)), Request: r}, nil
	})}
	songs := func(n int) []any {
		list := make([]any, 0, n)
		for i := 0; i < n; i++ {
			list = append(list, map[string]any{"songmid": "m" + strings.Repeat("x", i+1), "name": fmt.Sprintf("热门歌%02d", i), "singer": "周传雄", "interval": "04:00"})
		}
		return list
	}
	lxServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		source := r.URL.Query().Get("source")
		switch r.URL.Path {
		case "/api/music/search":
			if r.URL.Query().Get("type") == "singer" && (source == "tx" || source == "kw") {
				_ = json.NewEncoder(w).Encode(map[string]any{"list": []any{map[string]any{"id": "s-" + source, "name": "周传雄"}}, "total": 1})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"list": []any{}, "total": 0})
		case "/api/music/artistSongs":
			if source == "tx" { // thin: only 青花
				_ = json.NewEncoder(w).Encode(map[string]any{"list": []any{map[string]any{"songmid": "only", "name": "青花", "singer": "周传雄", "interval": "04:00"}}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"list": songs(60)})
		case "/api/music/url":
			_ = json.NewEncoder(w).Encode(map[string]any{"url": "http://music.example/full.mp3"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer lxServer.Close()
	lx, err := newLXClient(lxServer.URL)
	if err != nil {
		t.Fatal(err)
	}
	a := &app{xiaomi: x, lx: lx, remoteTitles: map[string]string{}, remoteRequests: map[string]time.Time{}}
	session := &browserSession{auth: &authorization{userID: "u", serviceToken: "t", deviceID: "d"}, state: accountState{Stage: "connected", Selected: "speaker"}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session.voiceCancel = cancel
	intent, ok := parseVoiceIntent(voiceRequest{Query: "播放周传雄的歌", Domain: "music", Action: "play"})
	if !ok {
		t.Fatal("artist intent not parsed")
	}
	a.handleVoiceIntent(ctx, session, session.auth, "speaker", intent)
	session.mu.Lock()
	queue := append([]queueItem{}, session.speakerQueue...)
	message := session.state.VoiceMessage
	session.mu.Unlock()
	if len(queue) != 50 {
		t.Fatalf("queue=%d message=%q, want 50 hot songs FIFO", len(queue), message)
	}
	if queue[0].Status != "ready" || queue[0].URL == "" {
		t.Fatalf("first not playing: %+v", queue[0])
	}
	if !strings.Contains(message, "共 50 首") {
		t.Fatalf("message=%q", message)
	}
}
