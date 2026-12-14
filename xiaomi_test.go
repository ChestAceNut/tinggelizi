package main

import (
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const accountHost = "account.xiaomi.com"
const minaHost = "api2.mina.mi.com"
const regionalPollHost = "c3.lp.account.xiaomi.com"

const fakeGrant = "TEST_ONLY_CONFIRMATION"
const fakeToken = "TEST_ONLY_SERVICE_TOKEN"
const fakeDevice = "sandbox-speaker"
const fakeUser = "9007199254740993"
const fakeNonce = "9223372036854775807"

type fixture struct {
	t       *testing.T
	polls   atomic.Int32
	invalid atomic.Bool
	anyURL  bool         // accept remote LX source URLs as well as LAN stream URLs
	lastID  atomic.Value // audio_id handed to the device by the last play_music
}

func (f *fixture) RoundTrip(r *http.Request) (*http.Response, error) {
	reply := func(status int, body string) *http.Response {
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}
	}
	checkCookie := func(name, value string) {
		if c, err := r.Cookie(name); err != nil || c.Value != value {
			f.t.Errorf("upstream %s missing expected %s cookie", r.URL.Path, name)
		}
	}
	if r.URL.Scheme != "https" {
		return nil, fmt.Errorf("unexpected upstream scheme")
	}
	if r.Method != http.MethodGet && !(r.Method == http.MethodPost && (r.URL.Path == "/remote/ubus" || r.URL.Hostname() == "api.mijia.tech")) {
		return nil, fmt.Errorf("unexpected upstream method")
	}
	switch r.URL.Hostname() + r.URL.Path {
	case accountHost + "/pass/serviceLogin":
		if r.URL.Query().Get("sid") == "mijia" {
			res := reply(200, `&&&START&&&{"code":70016,"_sign":"fixture-sign","qs":"fixture-params","callback":"https://api2.mina.mi.com/sts"}`)
			// Xiaomi scopes these cookies to the account domain, so they also reach c3.lp.*.
			res.Header.Add("Set-Cookie", "qrSeed=fixture; Path=/; Domain=account.xiaomi.com; Secure; HttpOnly")
			return res, nil
		}
		if r.URL.Query().Get("sid") != "micoapi" {
			f.t.Error("unexpected service identifier")
		}
		checkCookie("passToken", fakeGrant)
		checkCookie("userId", fakeUser)
		checkCookie("cUserId", "fixture-user")
		return reply(200, `&&&START&&&{"code":0,"userId":`+fakeUser+`,"nonce":`+fakeNonce+`,"ssecurity":"fixture-key","location":"https://api2.mina.mi.com/sts?task=session"}`), nil
	case accountHost + "/longPolling/loginUrl":
		checkCookie("qrSeed", "fixture")
		if r.URL.Query().Get("_sign") != "fixture-sign" {
			f.t.Error("provider parameters were not preserved")
		}
		// Production accounts get a regional poll host; the allowlist must accept it.
		return reply(200, `&&&START&&&{"code":0,"qr":"/qr.png","lp":"https://`+regionalPollHost+`/lp/s?k=fixture","timeout":90}`), nil
	case accountHost + "/qr.png":
		var buf bytes.Buffer
		if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 32, 32))); err != nil {
			return nil, err
		}
		return reply(200, buf.String()), nil
	case regionalPollHost + "/lp/s":
		checkCookie("qrSeed", "fixture")
		if f.polls.Add(1) < 2 {
			return reply(200, `&&&START&&&{"code":0}`), nil
		}
		return reply(200, `&&&START&&&{"code":0,"userId":`+fakeUser+`,"cUserId":"fixture-user","passToken":"`+fakeGrant+`"}`), nil
	case minaHost + "/sts":
		if r.Header.Get("Cookie") != "" {
			f.t.Error("account grant was sent to callback")
		}
		digest := sha1.Sum([]byte("nonce=" + fakeNonce + "&fixture-key"))
		if r.URL.Query().Get("clientSign") != base64.StdEncoding.EncodeToString(digest[:]) {
			f.t.Error("provider nonce was changed")
		}
		res := reply(302, "")
		res.Header.Add("Set-Cookie", "serviceToken="+fakeToken+"; Path=/; Secure; HttpOnly")
		return res, nil
	case minaHost + "/remote/ubus":
		if r.Method != http.MethodPost {
			f.t.Error("ubus must be POST")
		}
		checkCookie("serviceToken", fakeToken)
		checkCookie("userId", fakeUser)
		checkCookie("channel", "MI_APP_STORE")
		if err := r.ParseForm(); err != nil {
			return nil, err
		}
		if r.Form.Get("deviceId") != fakeDevice || (r.Form.Get("path") != "mediaplayer" && r.Form.Get("path") != "mibrain") || r.Form.Get("message") == "" {
			f.t.Errorf("bad ubus form: %v", r.Form)
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(r.Form.Get("message")), &payload); err != nil {
			f.t.Errorf("ubus message is not JSON: %v", err)
		}
		switch r.Form.Get("method") {
		case "nlp_result_get":
			// Voice takeover defaults on, so the listener polls in tests too.
			info, _ := json.Marshal(map[string]any{"result": []any{}})
			body, _ := json.Marshal(map[string]any{"code": 0, "info": string(info)})
			return reply(200, string(body)), nil
		case "player_get_play_status":
			id, _ := f.lastID.Load().(string)
			if id == "" {
				id = "fixture-track"
			}
			info, _ := json.Marshal(map[string]any{
				"status": 1, "volume": 41, "loop_type": 3,
				"play_song_detail": map[string]any{"audio_id": id, "position": 1200, "duration": 60000},
				"track_list":       []string{id},
			})
			body, _ := json.Marshal(map[string]any{"code": 0, "data": map[string]any{"info": string(info)}})
			return reply(200, string(body)), nil
		case "player_play_music":
			music, ok := payload["music"].(string)
			if !ok {
				f.t.Error("music must be a JSON string (double serialized)")
				return reply(200, `{"code":0,"data":{}}`), nil
			}
			var parsed struct {
				Payload struct {
					AudioItems []struct {
						ItemID struct {
							AudioID string `json:"audio_id"`
						} `json:"item_id"`
						Stream struct {
							URL string `json:"url"`
						} `json:"stream"`
					} `json:"audio_items"`
				} `json:"payload"`
			}
			if json.Unmarshal([]byte(music), &parsed) != nil {
				f.t.Error("music payload is not valid JSON")
				return reply(200, `{"code":0,"data":{}}`), nil
			}
			if len(parsed.Payload.AudioItems) == 0 ||
				(!f.anyURL && !strings.HasPrefix(parsed.Payload.AudioItems[0].Stream.URL, "http://192.0.2.10:9529/stream/")) {
				f.t.Errorf("unexpected stream URLs: %+v", parsed.Payload.AudioItems)
			} else {
				f.lastID.Store(parsed.Payload.AudioItems[0].ItemID.AudioID)
			}
			return reply(200, `{"code":0,"data":{}}`), nil
		default:
			return reply(200, `{"code":0,"data":{}}`), nil
		}
	case "userprofile.mina.mi.com/device_profile/v2/conversation":
		checkCookie("serviceToken", fakeToken)
		return reply(200, `{"code":0,"data":{"records":[]}}`), nil
	case "api.mijia.tech/app/home/device_list":
		return reply(401, ""), nil
	case minaHost + "/admin/v3/device_list":
		// Net info buried in a JSON-string field, with gateway/BSSID decoys.
		return reply(200, `{"code":0,"data":[{"deviceID":"`+fakeDevice+`","extra":"{\"wifi\":{\"station\":{\"ipAddr\":\"192.168.1.50\",\"apSsid\":\"HomeWiFi\",\"signalStrength\":-42,\"bssid\":\"11:22:33:44:55:66\",\"gatewayIp\":\"192.168.1.1\"}}}"}]}`), nil
	case minaHost + "/admin/v2/device_list":
		checkCookie("serviceToken", fakeToken)
		checkCookie("userId", fakeUser)
		if f.invalid.Load() {
			return reply(401, ""), nil
		}
		return reply(200, `{"code":0,"data":[{"deviceID":"`+fakeDevice+`","alias":"客厅试听音箱","hardware":"L05C","presence":"online","mac":"AA:BB:CC:DD:EE:FF","serialNumber":"TEST_ONLY_HIDDEN_SERIAL"}]}`), nil
	default:
		return nil, fmt.Errorf("test transport blocked unexpected URL")
	}
}

func TestMiHomeLifecycle(t *testing.T) {
	const host = "127.0.0.1:9528"
	upstream := &fixture{t: t, anyURL: true}
	upstream.polls.Store(1)
	fakeSources := fakeLX(t)
	defer fakeSources.Close()
	lx, err := newLXClient(fakeSources.URL)
	if err != nil {
		t.Fatal(err)
	}
	media, err := newMediaStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	handler := loginWrap(t, newApp(host, xiaomi{transport: upstream}, media, lx, testLXPassword, "http://192.0.2.10:9529", true), testLXPassword)
	var session *http.Cookie
	call := func(method, path, content string, attach bool) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "http://"+host+api+"/"+path, strings.NewReader(content))
		if method == http.MethodPost {
			r.Header.Set("Origin", "http://"+host)
		}
		if attach && session != nil {
			r.AddCookie(session)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		for _, forbidden := range []string{fakeGrant, fakeToken, fakeUser, "TEST_ONLY_HIDDEN_SERIAL"} {
			if strings.Contains(w.Body.String(), forbidden) {
				t.Fatal("upstream private data returned to browser")
			}
		}
		return w
	}
	state := func(w *httptest.ResponseRecorder, expected string) accountState {
		t.Helper()
		var data accountState
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &data) != nil || data.Stage != expected {
			t.Fatalf("expected %s, got HTTP %d %s", expected, w.Code, w.Body.String())
		}
		return data
	}
	state(call("GET", "state", "", false), "signed_out")
	started := call("POST", "start", "", false)
	state(started, "waiting")
	if len(started.Result().Cookies()) != 0 {
		t.Fatal("MiHome account is per logged-in user; no separate session cookie expected")
	}
	if w := call("GET", "qr", "", true); w.Code != 200 || w.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("QR image response: %d", w.Code)
	}
	if w := call("GET", "qr", "", false); w.Code != 200 {
		t.Fatalf("QR not accessible to its owner, HTTP %d", w.Code)
	}
	data := state(call("POST", "poll", "", true), "connected")
	if len(data.Devices) != 1 || data.Devices[0].Hardware != "L05C" || data.Devices[0].IP != "192.168.1.50" || data.Devices[0].MAC != "AA:BB:CC:DD:EE:FF" || data.Devices[0].SSID != "HomeWiFi" || data.Devices[0].Signal != "-42" {
		t.Fatalf("unexpected speakers: %+v", data.Devices)
	}
	if w := call("POST", "select", `{"id":"outside-current-account"}`, true); w.Code != 404 {
		t.Fatalf("out-of-list device: %d", w.Code)
	}
	data = state(call("POST", "select", `{"id":"`+fakeDevice+`"}`, true), "connected")
	if data.Selected != fakeDevice {
		t.Fatal("target was not stored")
	}
	writeTestWAV(t, media.dir, "Demo Tone.wav")
	if w := call("GET", "tracks", "", false); w.Code != 200 {
		t.Fatalf("tracks not accessible to logged-in user: %d", w.Code)
	}
	var library struct {
		Tracks []track `json:"tracks"`
		Ready  bool    `json:"ready"`
	}
	if w := call("GET", "tracks", "", true); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &library) != nil {
		t.Fatalf("tracks failed: %d %s", w.Code, w.Body.String())
	}
	if len(library.Tracks) != 1 || library.Tracks[0].Name != "Demo Tone" || library.Tracks[0].Duration != 1000 || !library.Ready {
		t.Fatalf("unexpected tracks: %+v", library)
	}
	if strings.Contains(library.Tracks[0].ID, ".wav") {
		t.Fatal("track metadata must not expose the filename pattern")
	}
	if w := call("POST", "play", `{"index":0,"deviceId":"`+fakeDevice+`"}`, true); w.Code != 200 {
		t.Fatalf("play failed: %d %s", w.Code, w.Body.String())
	}
	if w := call("POST", "play", `{"index":5,"deviceId":"`+fakeDevice+`"}`, true); w.Code != 400 {
		t.Fatalf("out-of-range play: %d", w.Code)
	}
	var play struct {
		Status     int                 `json:"status"`
		Volume     int                 `json:"volume"`
		LoopType   int                 `json:"loopType"`
		AudioID    string              `json:"audioId"`
		Title      string              `json:"title"`
		Position   int64               `json:"positionMs"`
		Duration   int64               `json:"durationMs"`
		Queue      []speakerQueueEntry `json:"queue"`
		QueueIndex int                 `json:"queueIndex"`
	}
	if w := call("GET", "playback", "", true); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &play) != nil {
		t.Fatalf("playback failed: %d %s", w.Code, w.Body.String())
	}
	if play.Status != 1 || play.Volume != 41 || play.LoopType != 3 || play.Title != "Demo Tone" || play.Duration != 60000 {
		t.Fatalf("unexpected playback: %+v", play)
	}
	for _, body := range []string{`{"action":"pause"}`, `{"action":"next"}`, `{"action":"seek","value":1500}`, `{"action":"volume","value":23}`, `{"action":"loop","value":3}`} {
		body = strings.TrimSuffix(body, "}") + `,"deviceId":"` + fakeDevice + `"}`
		if w := call("POST", "control", body, true); w.Code != 200 {
			t.Fatalf("control %s failed: %d %s", body, w.Code, w.Body.String())
		}
	}
	if w := call("POST", "control", `{"action":"explode","deviceId":"`+fakeDevice+`"}`, true); w.Code != 400 {
		t.Fatalf("unknown control accepted: %d", w.Code)
	}
	if w := call("POST", "control", `{"action":"loop","value":9,"deviceId":"`+fakeDevice+`"}`, true); w.Code != 400 {
		t.Fatalf("invalid loop type accepted: %d", w.Code)
	}
	var found struct {
		Songs []lxSong `json:"songs"`
	}
	if w := call("GET", "songs?q=test&source=kw&limit=5", "", true); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &found) != nil || len(found.Songs) != 2 {
		t.Fatalf("online search failed: %d %s", w.Code, w.Body.String())
	}
	if w := call("POST", "song", `{"id":"`+found.Songs[0].ID+`","target":"speaker","deviceId":"`+fakeDevice+`"}`, true); w.Code != 200 {
		t.Fatalf("online speaker push failed: %d %s", w.Code, w.Body.String())
	}
	queuedResponse := call("POST", "song", `{"id":"`+found.Songs[1].ID+`","target":"speaker-next","deviceId":"`+fakeDevice+`"}`, true)
	if queuedResponse.Code != 200 {
		t.Fatalf("online speaker next queue failed: %d %s", queuedResponse.Code, queuedResponse.Body.String())
	}
	var queuedSnapshot struct {
		Queue []speakerQueueEntry `json:"queue"`
	}
	if json.Unmarshal(queuedResponse.Body.Bytes(), &queuedSnapshot) != nil || len(queuedSnapshot.Queue) != 2 || queuedSnapshot.Queue[1].QueueID == "" {
		t.Fatalf("speaker queue item ID missing: %s", queuedResponse.Body.String())
	}
	// Playlist panel data: current + XiaoAi pending must both be visible.
	if w := call("GET", "playback", "", true); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &play) != nil {
		t.Fatalf("playback with queue failed: %d %s", w.Code, w.Body.String())
	}
	if len(play.Queue) != 2 || play.QueueIndex != 0 || !play.Queue[0].Current || !play.Queue[1].Pending ||
		!strings.Contains(play.Queue[1].Title, "测试歌曲 B") {
		t.Fatalf("speaker queue snapshot wrong: %+v index=%d", play.Queue, play.QueueIndex)
	}
	if w := call("POST", "queue", `{"action":"remove","index":1,"queueId":"`+queuedSnapshot.Queue[1].QueueID+`","deviceId":"`+fakeDevice+`"}`, true); w.Code != 200 || !strings.Contains(w.Body.String(), `"queueIndex":0`) {
		t.Fatalf("queue remove failed: %d %s", w.Code, w.Body.String())
	}
	if w := call("POST", "song", `{"id":"`+found.Songs[1].ID+`","target":"speaker-append","deviceId":"`+fakeDevice+`"}`, true); w.Code != 200 {
		t.Fatalf("speaker append failed: %d %s", w.Code, w.Body.String())
	}
	if w := call("POST", "queue", `{"action":"clear","deviceId":"`+fakeDevice+`"}`, true); w.Code != 200 {
		t.Fatalf("queue clear failed: %d %s", w.Code, w.Body.String())
	}
	if w := call("GET", "playback", "", true); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &play) != nil || len(play.Queue) != 1 {
		t.Fatalf("queue clear did not keep only current: %d %+v", w.Code, play.Queue)
	}
	if w := call("POST", "song", `{"id":"`+found.Songs[1].ID+`","target":"speaker-append","deviceId":"`+fakeDevice+`"}`, true); w.Code != 200 {
		t.Fatalf("speaker re-append failed: %d %s", w.Code, w.Body.String())
	}
	if w := call("GET", "lx-status", "", true); w.Code != 200 || !strings.Contains(w.Body.String(), `"connected":true`) {
		t.Fatalf("lx status probe failed: %d %s", w.Code, w.Body.String())
	}
	if w := call("POST", "control", `{"action":"next","deviceId":"`+fakeDevice+`"}`, true); w.Code != 200 {
		t.Fatalf("speaker queued next failed: %d %s", w.Code, w.Body.String())
	}
	if w := call("GET", "playback", "", true); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &play) != nil {
		t.Fatalf("playback after queued next failed: %d %s", w.Code, w.Body.String())
	}
	if play.Title != "测试歌曲 B - 另一位歌手" || play.AudioID == "lx1001" {
		t.Fatalf("next did not advance to the queued online song: %+v", play)
	}
	if w := call("GET", "playback", "", true); w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &play) != nil {
		t.Fatalf("playback after online push failed: %d %s", w.Code, w.Body.String())
	}

	if play.Title != "测试歌曲 B - 另一位歌手" || !strings.HasPrefix(play.AudioID, "lx") {
		t.Fatalf("online push title was not mapped back: %+v", play)
	}
	state(call("GET", "state", "", false), "connected")
	upstream.invalid.Store(true)
	// The immediately preceding device refresh is intentionally rate limited.
	time.Sleep(1050 * time.Millisecond)
	// Upstream now rejects the serviceToken, but the persisted passToken
	// refreshes it (or is throttled for retry): login must not drop.
	state(call("POST", "refresh", "", true), "connected")
	state(call("POST", "logout", "", true), "signed_out")
	state(call("GET", "state", "", true), "signed_out")
}

func TestRejectWrongHostAndOrigin(t *testing.T) {
	const host = "127.0.0.1:9528"
	handler := loginWrap(t, newApp(host, xiaomi{transport: &fixture{t: t}}, nil, nil, testLXPassword, "", false), testLXPassword)
	for _, test := range []struct{ host, origin string }{{host, "https://unrelated.invalid"}, {host, ""}, {"unrelated.invalid", "http://" + host}} {
		r := httptest.NewRequest("POST", "http://"+test.host+api+"/start", nil)
		r.Header.Set("Origin", test.origin)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != 403 || len(w.Result().Cookies()) != 0 {
			t.Fatalf("unexpected request accepted: %d", w.Code)
		}
	}
}

func TestProviderURLRestrictions(t *testing.T) {
	for _, address := range []string{
		"https://example.invalid/qr", "file:///c:/local.txt", "http://account.xiaomi.com/qr",
		"https://account.xiaomi.com:444/qr", "https://user@account.xiaomi.com/qr", "//127.0.0.1/some-path",
		"https://xiaomi.com.evil.invalid/qr", "https://evil-xiaomi.com/qr", "https://xiaomi.com@10.0.0.8/qr",
	} {
		if _, err := fromProvider(accountURL, address); err == nil {
			t.Errorf("accepted disallowed QR destination %s", address)
		}
	}
	if u, err := fromProvider(accountURL, "/qr.png"); err != nil || u.String() != accountURL+"/qr.png" {
		t.Fatal("same-origin relative QR URLs must work")
	}
	// Regression: real accounts receive a regional login-poll host such as c3.lp.account.xiaomi.com.
	if _, err := fromProvider(accountURL, "https://"+regionalPollHost+"/lp/s?k=fixture"); err != nil {
		t.Fatal("regional Xiaomi subdomain must be accepted")
	}
}

// Opt-in browser smoke server. It never makes a network request to Xiaomi.
func TestBrowserFixture(t *testing.T) {
	if os.Getenv("SOUND_ISLE_BROWSER_FIXTURE") != "1" {
		t.Skip("manual browser smoke only")
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:49318")
	if err != nil {
		t.Fatal(err)
	}
	media, err := newMediaStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fakeSources := fakeLX(t)
	defer fakeSources.Close()
	lx, err := newLXClient(fakeSources.URL)
	if err != nil {
		t.Fatal(err)
	}
	upstream := &fixture{t: t, anyURL: true}
	srv := &http.Server{Handler: loginWrap(t, newApp(listener.Addr().String(), xiaomi{transport: upstream}, media, lx, testLXPassword, "", false), testLXPassword), ReadHeaderTimeout: 3 * time.Second}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(listener) }()
	defer srv.Close()
	fmt.Println("Browser fixture at http://" + listener.Addr().String() + "/")
	select {
	case err := <-done:
		t.Fatal(err)
	case <-time.After(2 * time.Minute):
	}
}

func writeTestWAV(t *testing.T, dir, name string) {
	t.Helper()
	const payload = 8000
	data := make([]byte, 44+payload)
	copy(data[0:], "RIFF")
	binary.LittleEndian.PutUint32(data[4:], uint32(36+payload))
	copy(data[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(data[16:], 16)
	binary.LittleEndian.PutUint16(data[20:], 1)
	binary.LittleEndian.PutUint16(data[22:], 1)
	binary.LittleEndian.PutUint32(data[24:], 8000)
	binary.LittleEndian.PutUint32(data[28:], 8000)
	binary.LittleEndian.PutUint16(data[32:], 2)
	binary.LittleEndian.PutUint16(data[34:], 16)
	copy(data[36:], "data")
	binary.LittleEndian.PutUint32(data[40:], payload)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestStreamTokenServing(t *testing.T) {
	dir := t.TempDir()
	writeTestWAV(t, dir, "Demo Tone.wav")
	store, err := newMediaStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	tracks := store.refresh()
	if len(tracks) != 1 || tracks[0].Duration != 1000 {
		t.Fatalf("unexpected tracks: %+v", tracks)
	}
	item, ok := store.urlFor("http://192.0.2.10:9529", 0)
	if !ok || !strings.HasPrefix(item.URL, "http://192.0.2.10:9529/stream/") {
		t.Fatalf("unexpected stream URL %q", item.URL)
	}
	token := strings.TrimPrefix(item.URL, "http://192.0.2.10:9529/stream/")
	if len(token) < 24 || strings.ContainsAny(token, "/.\\") {
		t.Fatalf("token is not opaque: %q", token)
	}
	srv := httptest.NewServer(store.streamHandler())
	defer srv.Close()

	res, err := http.Get(srv.URL + "/stream/" + token)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || len(body) != 8044 || !strings.HasPrefix(res.Header.Get("Content-Type"), "audio/") {
		t.Fatalf("stream response %d %q len=%d", res.StatusCode, res.Header.Get("Content-Type"), len(body))
	}
	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/stream/"+token, nil)
	req.Header.Set("Range", "bytes=0-43")
	rangeRes, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	rangeBody, _ := io.ReadAll(rangeRes.Body)
	rangeRes.Body.Close()
	if rangeRes.StatusCode != http.StatusPartialContent || len(rangeBody) != 44 || rangeRes.Header.Get("Content-Range") == "" {
		t.Fatalf("range response %d len=%d", rangeRes.StatusCode, len(rangeBody))
	}
	for _, path := range []string{"/stream/nope", "/stream/../index.html", "/", "/api/mihome/state"} {
		res, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusNotFound {
			t.Errorf("%s exposed by the stream listener: %d", path, res.StatusCode)
		}
	}
	store.mu.Lock()
	store.tokens[token] = mediaToken{file: filepath.Join(dir, "Demo Tone.wav"), expires: time.Now().Add(-time.Second)}
	store.mu.Unlock()
	res, err = http.Get(srv.URL + "/stream/" + token)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("expired token still served: %d", res.StatusCode)
	}
}

func TestDeepNetInfo(t *testing.T) {
	row := map[string]any{
		"mac": "AA:BB:CC:DD:EE:FF",
		"network": map[string]any{
			"wanIp":     "203.0.113.9",
			"dnsServer": "192.168.1.1",
			"wlan": []any{map[string]any{
				"ipv4Address": "192.168.1.77",
				"wifiSsid":    "DeepWiFi",
				"bssid":       "11:22:33:44:55:66",
				"rssi":        float64(-55),
			}},
		},
		"capabilities": `{"mesh":true}`,
	}
	got := deepNetInfo(row)
	if got.ip != "192.168.1.77" || got.ssid != "DeepWiFi" || got.signal != "-55" {
		t.Fatalf("deepNetInfo = %+v", got)
	}
	keys := strings.Join(keyPaths(row), " ")
	for _, want := range []string{"network.wlan[].ipv4Address", "network.wlan[].wifiSsid", "capabilities.mesh"} {
		if !strings.Contains(keys, want) {
			t.Fatalf("keyPaths missing %s in %s", want, keys)
		}
	}
	if strings.Contains(keys, "192.168") || strings.Contains(keys, "DeepWiFi") {
		t.Fatalf("keyPaths leaked values: %s", keys)
	}
}

func TestParseMijiaDevices(t *testing.T) {
	body := []byte(`{"code":0,"result":{"list":[{"did":"123","name":"speaker","model":"xiaomi.wifispeaker.l05c","localip":"192.168.1.88","mac":"AA:BB:CC:DD:EE:FF","ssid":"MijiaWiFi","rssi":-40},{"did":"124","name":"lamp"}]}}`)
	rows := parseMijiaDevices(body)
	if len(rows) != 1 {
		t.Fatalf("parseMijiaDevices rows=%d", len(rows))
	}
	got := deepNetInfo(rows[0])
	if got.ip != "192.168.1.88" || got.ssid != "MijiaWiFi" || got.signal != "-40" {
		t.Fatalf("mijia net = %+v", got)
	}
}

func TestDeepNetInfoAddressAndProfile(t *testing.T) {
	// Mina v2 row shape from the user's diag log: address/ssid/deviceProfile
	// keys present, no ip key at all.
	for name, row := range map[string]map[string]any{
		"address bare ip":   {"address": "192.168.7.23", "ssid": "HomeWiFi", "mac": "AA:BB:CC:DD:EE:FF"},
		"address host:port": {"address": "192.168.7.24:8080", "ssid": "\"QuotedWiFi\""},
		"address url":       {"address": "http://192.168.7.25:9529/x", "ssid": "UrlWiFi"},
		"profile nested":    {"address": "", "ssid": "", "deviceProfile": map[string]any{"ip": "192.168.7.26", "ssid": "ProfileWiFi", "rssi": float64(-48)}},
		"profile json str":  {"deviceProfile": `{"wifi":{"ip":"192.168.7.27","ssid":"JsonWiFi"}}`, "ssid": "<unknown ssid>"},
		"broker decoy only": {"brokerEndpoint": "203.0.113.7:443", "address": "203.0.113.8", "ssid": ""},
	} {
		got := deepNetInfo(row)
		if name == "broker decoy only" {
			if got.ip != "" || got.ssid != "" {
				t.Errorf("%s: public/broker address must not become LAN ip: %+v", name, got)
			}
			continue
		}
		if got.ip == "" || got.ssid == "" {
			t.Errorf("%s: deepNetInfo = %+v, want ip+ssid", name, got)
		}
		if strings.Contains(got.ssid, "\"") {
			t.Errorf("%s: ssid not unquoted: %q", name, got.ssid)
		}
	}
	if got := deepNetInfo(map[string]any{"deviceProfile": map[string]any{"rssi": float64(-48)}}); got.signal != "-48" {
		t.Errorf("profile signal = %+v", got)
	}
}

func TestMergeDeviceRowsOverwritesEmpty(t *testing.T) {
	rows := []map[string]any{{
		"deviceID": "dev1", "mac": "AA:BB:CC:DD:EE:FF",
		"address": "", "ssid": "", "alias": "客厅音箱",
		"deviceProfile": map[string]any{"ssid": ""},
	}}
	extra := []map[string]any{{
		"deviceID": "dev1", "address": "192.168.7.30", "ssid": "MergedWiFi", "alias": "不应覆盖",
		"deviceProfile": map[string]any{"ssid": "ProfileWiFi", "rssi": float64(-44)},
	}}
	mergeDeviceRows(rows, extra)
	if rows[0]["alias"] != "客厅音箱" {
		t.Fatalf("non-empty alias overwritten: %v", rows[0]["alias"])
	}
	got := deepNetInfo(rows[0])
	if got.ip != "192.168.7.30" || got.ssid == "" || got.signal != "-44" {
		t.Fatalf("merged net = %+v row=%v", got, rows[0])
	}
}

func TestValueShapesNoValues(t *testing.T) {
	row := map[string]any{
		"address": "192.168.7.23", "ssid": "", "deviceProfile": `{"a":1}`,
		"brokerEndpoint": "example.invalid:443", "presence": "online",
	}
	shapes := strings.Join(valueShapes(row, "address", "ssid", "deviceProfile", "brokerEndpoint", "presence", "missing"), " ")
	for _, want := range []string{"address=str:len12:ip", "ssid=str:len0:empty", "deviceProfile=str:len7:jsonish", "presence=str:len6:text", "missing=absent"} {
		if !strings.Contains(shapes, want) {
			t.Errorf("shapes missing %q in %q", want, shapes)
		}
	}
	for _, leak := range []string{"192.168", "online", "example"} {
		if strings.Contains(shapes, leak) {
			t.Errorf("shapes leaked value %q: %q", leak, shapes)
		}
	}
}
