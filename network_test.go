package main

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const networkSecurity = "MDEyMzQ1Njc4OTAxMjM0NQ=="

// Exercises speakers(), including SID exchange, encrypted cloud response and
// Mina-to-MiIO identity matching, without accessing a real account or network.
func networkProvider(t *testing.T, signalOnly bool) (xiaomi, *bool) {
	t.Helper()
	queried := false
	return xiaomi{transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		reply := func(status int, body string) *http.Response {
			return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}
		}
		switch r.URL.Hostname() + r.URL.Path {
		case accountHost + "/pass/serviceLogin":
			if r.URL.Query().Get("sid") != "xiaomiio" {
				t.Error("network source must exchange the xiaomiio SID")
			}
			return reply(200, `{"code":0,"userId":"123","nonce":"321","ssecurity":"`+networkSecurity+`","location":"https://api.io.mi.com/sts"}`), nil
		case "api.io.mi.com/sts":
			res := reply(302, "")
			res.Header.Add("Set-Cookie", "serviceToken=network-fixture; Path=/; Secure; HttpOnly")
			return res, nil
		case minaHost + "/admin/v2/device_list":
			netFields := `"address":"unknown","ssid":""`
			if signalOnly {
				netFields = `"address":"192.168.1.50","ssid":"FixtureWiFi"`
			}
			return reply(200, `{"code":0,"data":[{"deviceID":"mina-uuid","miotDID":"123456","mac":"AA:BB:CC:DD:EE:FF","alias":"Fixture speaker","hardware":"L05C","presence":"online",`+netFields+`}]}`), nil
		case minaHost + "/admin/v3/device_list":
			return reply(404, `{}`), nil
		case "api.io.mi.com/app/home/device_list":
			queried = true
			if err := r.ParseForm(); err != nil {
				t.Fatal(err)
			}
			body := `{"code":0,"result":{"list":[{"did":"999999","mac":"AA:BB:CC:DD:EE:FF","localip":"192.168.1.99","ssid":"OtherWiFi","rssi":-10},{"did":"123456","model":"xiaomi.wifispeaker.l05c","localip":"192.168.1.50","ssid":"FixtureWiFi","rssi":-47}]}}`
			key, _ := base64.StdEncoding.DecodeString(miioSignNonce(networkSecurity, r.Form.Get("_nonce")))
			return reply(200, base64.StdEncoding.EncodeToString(miioRC4Drop(key, []byte(body)))), nil
		case "api.mijia.tech/app/home/device_list":
			return reply(401, ""), nil
		default:
			t.Errorf("unexpected network source %s%s", r.URL.Hostname(), r.URL.Path)
			return reply(404, ""), nil
		}
	})}, &queried
}

func TestSpeakerNetworkCloudSupplement(t *testing.T) {
	for _, signalOnly := range []bool{false, true} {
		name := "all fields missing"
		if signalOnly {
			name = "only signal missing"
		}
		t.Run(name, func(t *testing.T) {
			x, queried := networkProvider(t, signalOnly)
			devices, err := x.speakers(context.Background(), &authorization{deviceID: "browser", userID: "123", serviceToken: "mina-fixture", passToken: "fixture-grant"})
			if err != nil || len(devices) != 1 {
				t.Fatalf("speaker snapshot failed: %v (%d devices)", err, len(devices))
			}
			if !*queried {
				t.Fatal("missing signal did not trigger the MiIO supplement")
			}
			d := devices[0]
			if d.IP != "192.168.1.50" || d.SSID != "FixtureWiFi" || d.Signal != "-47" {
				t.Fatalf("missing or mismatched speaker network fields: ip=%q wifi=%q signal=%q", d.IP, d.SSID, d.Signal)
			}
			if d.ID != "mina-uuid" || d.Name != "Fixture speaker" {
				t.Fatal("network supplement changed the speaker identity")
			}
		})
	}
}

func TestSpeakerNetworkLegacyAuthorizationHint(t *testing.T) {
	x, queried := networkProvider(t, false)
	s := &browserSession{auth: &authorization{deviceID: "browser", userID: "123", serviceToken: "legacy-token"}, state: accountState{Stage: "connected"}}
	a := &app{xiaomi: x}
	a.syncSpeakers(context.Background(), s)
	encoded, err := json.Marshal(s.accountSnapshot())
	if err != nil {
		t.Fatal(err)
	}
	var state struct {
		NetworkReauthRequired bool `json:"networkReauthRequired"`
	}
	if json.Unmarshal(encoded, &state) != nil || !state.NetworkReauthRequired {
		t.Fatal("legacy session silently reports missing network fields instead of requesting a grant upgrade")
	}
	if *queried || s.auth == nil || s.state.Stage != "connected" {
		t.Fatal("legacy authorization must retain playback login and skip the uncredentialed cloud request")
	}
}

type expiredDeviceListTransport struct{ http.RoundTripper }

func (e expiredDeviceListTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Hostname() == minaHost && strings.HasSuffix(r.URL.Path, "/device_list") {
		return &http.Response{StatusCode: http.StatusUnauthorized, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"code":401}`)), Request: r}, nil
	}
	return e.RoundTripper.RoundTrip(r)
}

func TestExpiredLegacyDeviceSyncKeepsReauthorizationPath(t *testing.T) {
	base, _ := networkProvider(t, false)
	x := xiaomi{transport: expiredDeviceListTransport{RoundTripper: base.transport}}
	voiceOff := false
	s := &browserSession{
		auth:         &authorization{deviceID: "browser", userID: "123", serviceToken: "expired-legacy-token"},
		state:        accountState{Stage: "connected", Devices: []speaker{{ID: "mina-speaker", IP: "192.168.1.2"}}, Selected: "mina-speaker"},
		speakerQueue: []queueItem{{QueueID: "keep", AudioID: "track"}},
		speakerIndex: 0,
		voiceDesired: &voiceOff,
	}
	a := &app{xiaomi: x}
	a.syncSpeakers(context.Background(), s)
	if s.auth == nil || s.state.Stage != "connected" || s.state.Selected != "mina-speaker" || !s.state.NetworkReauthRequired || len(s.speakerQueue) != 1 {
		t.Fatalf("expired legacy token discarded the upgrade path: state=%+v auth=%v queue=%d", s.state, s.auth != nil, len(s.speakerQueue))
	}
}

type expiredControlTransport struct{ http.RoundTripper }

func (e expiredControlTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Hostname() == minaHost && r.URL.Path == "/remote/ubus" {
		return &http.Response{StatusCode: http.StatusUnauthorized, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"code":401}`)), Request: r}, nil
	}
	return e.RoundTripper.RoundTrip(r)
}

func TestExpiredLegacyPlaybackControlKeepsSession(t *testing.T) {
	upstream := &fixture{t: t}
	media, err := newMediaStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	store := newMemoryCredentialStore()
	s := &browserSession{
		owner:        "admin",
		lastAccess:   time.Now(),
		auth:         &authorization{deviceID: "browser", userID: fakeUser, serviceToken: fakeToken},
		state:        accountState{Stage: "connected", Devices: []speaker{{ID: fakeDevice}}, Selected: fakeDevice},
		speakerQueue: []queueItem{{QueueID: "keep", AudioID: "track"}},
		speakerIndex: 0,
	}
	a := &app{
		xiaomi:      xiaomi{transport: expiredControlTransport{RoundTripper: upstream}},
		media:       media,
		sessions:    map[string]*browserSession{"admin": s},
		credentials: store,
	}
	r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:9528"+api+"/control", strings.NewReader(`{"action":"pause","deviceId":"`+fakeDevice+`"}`))
	seedTestAdmin(a)
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "fixture-session"})
	addTestAdminCookie(r)
	w := httptest.NewRecorder()
	a.mediaEndpoint("control")(w, r)
	if w.Code != http.StatusServiceUnavailable || s.auth == nil || s.state.Stage != "connected" || !s.state.NetworkReauthRequired || s.state.Selected != fakeDevice || len(s.speakerQueue) != 1 {
		t.Fatalf("expired legacy playback control discarded the session: HTTP %d %s state=%+v auth=%v queue=%d", w.Code, w.Body.String(), s.state, s.auth != nil, len(s.speakerQueue))
	}
}

func TestMiIONonceAndIndependentFieldCiphers(t *testing.T) {
	const data = `{"getVirtualModel":true,"getHuamiDevices":1}`
	form := miioEncode("/home/device_list", data, networkSecurity)
	nonce, err := base64.StdEncoding.DecodeString(form.Get("_nonce"))
	if err != nil || len(nonce) != 12 {
		t.Fatal("MiIO nonce must be 12 bytes")
	}
	minute := int64(binary.BigEndian.Uint32(nonce[8:]))
	if delta := time.Now().Unix()/60 - minute; delta < -1 || delta > 1 {
		t.Error("MiIO nonce does not carry the current big-endian minute")
	}
	snonce := miioSignNonce(networkSecurity, form.Get("_nonce"))
	key, _ := base64.StdEncoding.DecodeString(snonce)
	dataBytes, err := base64.StdEncoding.DecodeString(form.Get("data"))
	if err != nil || string(miioRC4Drop(key, dataBytes)) != data {
		t.Fatal("MiIO data is not encrypted with its independent RC4-drop1024 stream")
	}
	hashBytes, err := base64.StdEncoding.DecodeString(form.Get("rc4_hash__"))
	if err != nil {
		t.Fatal(err)
	}
	want := miioRC4Hash("POST", "/home/device_list", map[string]string{"data": data}, snonce)
	if got := string(miioRC4Drop(key, hashBytes)); got != want {
		t.Error("MiIO hash is not encrypted with an independent RC4-drop1024 stream")
	}
	if got := form.Get("signature"); got != miioRC4Hash("POST", "/home/device_list", map[string]string{
		"data":       form.Get("data"),
		"rc4_hash__": form.Get("rc4_hash__"),
	}, snonce) {
		t.Error("MiIO request signature does not cover the independently encrypted fields")
	}
}

func reauthFixtureApp(t *testing.T, upstream http.RoundTripper) (*app, *browserSession, *memoryCredentialStore) {
	t.Helper()
	voiceOff := false
	s := &browserSession{
		owner:                "admin",
		lastAccess:           time.Now(),
		auth:                 &authorization{deviceID: "browser", userID: fakeUser, serviceToken: "legacy-service"},
		state:                accountState{AuthGeneration: 1, Stage: "connected", Devices: []speaker{{ID: fakeDevice}}, Selected: fakeDevice, Voice: false, NetworkReauthRequired: true},
		speakerQueue:         []queueItem{{QueueID: "old-queue-item", AudioID: "old-track"}},
		speakerIndex:         0,
		voiceDesired:         &voiceOff,
		credentialGeneration: 3,
	}
	store := newMemoryCredentialStore()
	a := &app{
		xiaomi:               xiaomi{transport: upstream},
		sessions:             map[string]*browserSession{"admin": s},
		credentials:          store,
		credentialGeneration: 3,
	}
	seedTestAdmin(a)
	return a, s, store
}

func reauthRequest(action string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:9528"+api+"/"+action, nil)
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "fixture-session"})
	addTestAdminCookie(r)
	return r
}

func TestReauthorizationCancellationPreservesSession(t *testing.T) {
	upstream := &fixture{t: t}
	a, s, _ := reauthFixtureApp(t, upstream)
	started := httptest.NewRecorder()
	a.endpoint("reauth")(started, reauthRequest("reauth"))
	var state accountState
	if started.Code != http.StatusOK || json.Unmarshal(started.Body.Bytes(), &state) != nil || state.Stage != "connected" || !state.Reauthorizing {
		t.Fatalf("reauth did not keep the account connected: HTTP %d %s", started.Code, started.Body.String())
	}
	oldAuth := s.auth
	if s.qr == nil || s.state.Selected != fakeDevice || len(s.speakerQueue) != 1 {
		t.Fatal("starting QR upgrade changed the existing speaker session")
	}

	canceled := httptest.NewRecorder()
	a.endpoint("cancel-reauth")(canceled, reauthRequest("cancel-reauth"))
	state = accountState{}
	if canceled.Code != http.StatusOK || json.Unmarshal(canceled.Body.Bytes(), &state) != nil || state.Stage != "connected" || state.Reauthorizing {
		t.Fatalf("cancel did not return to connected state: HTTP %d %s", canceled.Code, canceled.Body.String())
	}
	if s.auth != oldAuth || s.state.Selected != fakeDevice || len(s.speakerQueue) != 1 || !s.state.NetworkReauthRequired {
		t.Fatal("canceling the QR upgrade changed the active account, target or queue")
	}
	qr := httptest.NewRecorder()
	func() {
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:9528"+api+"/qr", nil)
		addTestAdminCookie(r)
		a.endpoint("qr")(qr, r)
	}()
	if qr.Code != http.StatusNotFound {
		t.Fatalf("QR endpoint after cancel returned %d, want 404 (no active QR for own account)", qr.Code)
	}
}

func TestSuccessfulReauthorizationKeepsTargetAndQueue(t *testing.T) {
	upstream := &fixture{t: t}
	upstream.polls.Store(1)
	a, s, _ := reauthFixtureApp(t, upstream)
	started := httptest.NewRecorder()
	a.endpoint("reauth")(started, reauthRequest("reauth"))
	if started.Code != http.StatusOK {
		t.Fatalf("reauth start failed: HTTP %d %s", started.Code, started.Body.String())
	}
	polled := httptest.NewRecorder()
	a.endpoint("poll")(polled, reauthRequest("poll"))
	var state accountState
	if polled.Code != http.StatusOK || json.Unmarshal(polled.Body.Bytes(), &state) != nil {
		t.Fatalf("reauth poll failed: HTTP %d %s", polled.Code, polled.Body.String())
	}
	if state.Stage != "connected" || state.Reauthorizing || state.NetworkReauthRequired || state.AuthGeneration != 2 || state.Selected != fakeDevice {
		t.Fatalf("reauth did not publish upgraded account state: %+v", state)
	}
	if s.auth == nil || s.auth.passToken != fakeGrant || len(s.speakerQueue) != 1 || s.speakerQueue[0].QueueID != "old-queue-item" {
		t.Fatal("successful credential upgrade did not preserve authorization and queued playback")
	}
	s.mu.Lock()
	s.stopQueueWatcher()
	s.mu.Unlock()
}

func TestReauthorizationDeviceSyncFailureKeepsTargetAndQueue(t *testing.T) {
	upstream := &fixture{t: t}
	upstream.polls.Store(1)
	upstream.invalid.Store(true)
	a, s, _ := reauthFixtureApp(t, upstream)
	started := httptest.NewRecorder()
	a.endpoint("reauth")(started, reauthRequest("reauth"))
	if started.Code != http.StatusOK {
		t.Fatalf("reauth start failed: HTTP %d %s", started.Code, started.Body.String())
	}
	polled := httptest.NewRecorder()
	a.endpoint("poll")(polled, reauthRequest("poll"))
	var state accountState
	if polled.Code != http.StatusOK || json.Unmarshal(polled.Body.Bytes(), &state) != nil {
		t.Fatalf("reauth poll failed: HTTP %d %s", polled.Code, polled.Body.String())
	}
	if state.Stage != "connected" || state.Selected != fakeDevice || state.AuthGeneration != 2 || len(s.speakerQueue) != 1 || s.speakerQueue[0].QueueID != "old-queue-item" || s.auth == nil || s.auth.passToken != fakeGrant {
		t.Fatalf("failed device sync discarded the upgraded session's playback state: %+v queue=%+v auth=%v", state, s.speakerQueue, s.auth != nil)
	}
	s.mu.Lock()
	s.stopQueueWatcher()
	s.mu.Unlock()
}

type heldPollTransport struct {
	base    http.RoundTripper
	entered chan struct{}
	release chan struct{}
	once    sync.Once
	calls   atomic.Int32
}

func (h *heldPollTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Hostname() == regionalPollHost && r.URL.Path == "/lp/s" {
		h.calls.Add(1)
		h.once.Do(func() { close(h.entered) })
		<-h.release
	}
	return h.base.RoundTrip(r)
}

func TestReauthorizationPollIsSingleFlightAcrossTabs(t *testing.T) {
	upstream := &fixture{t: t}
	upstream.polls.Store(1)
	held := &heldPollTransport{base: upstream, entered: make(chan struct{}), release: make(chan struct{})}
	a, s, _ := reauthFixtureApp(t, held)
	started := httptest.NewRecorder()
	a.endpoint("reauth")(started, reauthRequest("reauth"))
	if started.Code != http.StatusOK {
		t.Fatalf("reauth start failed: HTTP %d %s", started.Code, started.Body.String())
	}
	firstDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		a.endpoint("poll")(w, reauthRequest("poll"))
		firstDone <- w
	}()
	select {
	case <-held.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("first QR poll did not reach the held upstream request")
	}
	// Bypass the one-second request throttle to prove the in-flight flag,
	// rather than the throttle, prevents a second upstream poll.
	s.mu.Lock()
	s.qr.lastPoll = time.Now().Add(-2 * time.Second)
	s.mu.Unlock()
	second := httptest.NewRecorder()
	a.endpoint("poll")(second, reauthRequest("poll"))
	if second.Code != http.StatusOK || held.calls.Load() != 1 {
		t.Fatalf("second tab started a concurrent upstream poll: HTTP %d calls=%d body=%s", second.Code, held.calls.Load(), second.Body.String())
	}
	close(held.release)
	select {
	case result := <-firstDone:
		if result.Code != http.StatusOK {
			t.Fatalf("first poll returned HTTP %d: %s", result.Code, result.Body.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first QR poll did not finish after release")
	}
	s.mu.Lock()
	s.stopQueueWatcher()
	s.mu.Unlock()
}

func TestLogoutWinsOverInflightReauthorizationPoll(t *testing.T) {
	upstream := &fixture{t: t}
	upstream.polls.Store(1)
	held := &heldPollTransport{base: upstream, entered: make(chan struct{}), release: make(chan struct{})}
	a, s, store := reauthFixtureApp(t, held)
	started := httptest.NewRecorder()
	a.endpoint("reauth")(started, reauthRequest("reauth"))
	if started.Code != http.StatusOK {
		t.Fatalf("reauth start failed: HTTP %d %s", started.Code, started.Body.String())
	}

	pollResult := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		a.endpoint("poll")(w, reauthRequest("poll"))
		pollResult <- w
	}()
	select {
	case <-held.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("QR poll did not reach the held upstream request")
	}

	// State reads and logout must remain available while the upstream long poll waits.
	stateDone := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:9528"+api+"/state", nil)
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: "fixture-session"})
		addTestAdminCookie(r)
		a.endpoint("state")(w, r)
		stateDone <- w.Code
	}()
	select {
	case code := <-stateDone:
		if code != http.StatusOK {
			t.Fatalf("state read returned HTTP %d during QR poll", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("state read was blocked by the QR poll")
	}

	loggedOut := httptest.NewRecorder()
	a.endpoint("logout")(loggedOut, reauthRequest("logout"))
	close(held.release)
	var poll *httptest.ResponseRecorder
	select {
	case poll = <-pollResult:
	case <-time.After(2 * time.Second):
		t.Fatal("QR poll did not finish after releasing its fixture")
	}
	if loggedOut.Code != http.StatusOK || poll.Code != http.StatusOK || s.auth != nil || len(a.persistedByUser) != 0 || len(store.data) != 0 {
		t.Fatalf("in-flight QR poll restored a logged-out session: logout=%d poll=%d auth=%v persisted=%v", loggedOut.Code, poll.Code, s.auth != nil, len(a.persistedByUser) != 0)
	}
}
