package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Regression: a shared user with no own MiHome login sees the speaker as
// 已共享给我/已选, but push sent an empty deviceId (frontend gated the
// selection on own MiHome stage) and the server answered 音箱未共享给你。
func TestSharedUserWithoutMiHomeCanPushAndControl(t *testing.T) {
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
	owner := &browserSession{owner: "alice",
		auth:  &authorization{deviceID: "fixture-phone", userID: fakeUser, serviceToken: fakeToken},
		state: accountState{Stage: "connected", Devices: []speaker{{ID: fakeDevice, Name: "客厅"}}, Selected: fakeDevice, Voice: true, VoiceRunning: true}}
	bob := &browserSession{owner: "bob", state: signedOut()} // shared, no own MiHome
	a := &app{lx: lx, media: media, xiaomi: xiaomi{transport: &fixture{t: t, anyURL: true}},
		sessions:       map[string]*browserSession{"alice": owner, "bob": bob},
		bindingStore:   newBindingStore(filepath.Join(t.TempDir(), "b.json")),
		selectedByUser: map[string]string{"bob": fakeDevice},
		userSessions: map[string]userSession{
			sessionTokenHash("bob-token"):   {user: userIdentity{Name: "bob"}, expires: time.Now().Add(time.Hour)},
			sessionTokenHash("carol-token"): {user: userIdentity{Name: "carol"}, expires: time.Now().Add(time.Hour)},
		}}
	if err := a.bindings().set(fakeDevice, &speakerBinding{Owner: "alice", Shared: []string{"bob"}}); err != nil {
		t.Fatal(err)
	}
	// Snapshot: shared speaker visible+selected, voice state from owner.
	state := bob.snapshotFor(a, userIdentity{Name: "bob"})
	if state.Selected != fakeDevice || len(state.Devices) != 1 || !state.Devices[0].Accessible || !state.VoiceRunning {
		t.Fatalf("shared snapshot wrong: %+v", state)
	}
	songs := a.storeSongs("kw", []json.RawMessage{json.RawMessage(`{"name":"测试歌曲 A","singer":"测试歌手","source":"kw","songmid":"1001","interval":"03:20"}`)}, 0)
	if len(songs) != 1 {
		t.Fatal("storeSongs failed")
	}
	push := func(token, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/mihome/song", strings.NewReader(body))
		r.AddCookie(&http.Cookie{Name: userCookie, Value: token})
		w := httptest.NewRecorder()
		a.playSong(w, r)
		return w
	}
	// Unshared user denied, and the song entry is not consumed.
	if w := push("carol-token", `{"id":"`+songs[0].ID+`","target":"speaker","deviceId":"`+fakeDevice+`"}`); w.Code != 403 {
		t.Fatalf("unshared push must 403, got %d %s", w.Code, w.Body.String())
	}
	// Shared user, empty deviceId (old frontend): falls back to the
	// server-side selected shared speaker and plays via owner session.
	if w := push("bob-token", `{"id":"`+songs[0].ID+`","target":"speaker"}`); w.Code != 200 {
		t.Fatalf("shared push with empty deviceId must succeed, got %d %s", w.Code, w.Body.String())
	}
	if owner.state.Selected != fakeDevice || len(owner.speakerQueue) != 1 {
		t.Fatalf("push must land on owner session queue: selected=%q queue=%d", owner.state.Selected, len(owner.speakerQueue))
	}
	// Control/volume/queue through media endpoint as shared user.
	control := func(action, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/api/mihome/"+action, strings.NewReader(body))
		r.AddCookie(&http.Cookie{Name: userCookie, Value: "bob-token"})
		w := httptest.NewRecorder()
		a.mediaEndpoint(action)(w, r)
		return w
	}
	if w := control("control", `{"action":"volume","value":33}`); w.Code != 200 {
		t.Fatalf("shared volume control must succeed, got %d %s", w.Code, w.Body.String())
	}
	if w := control("queue", `{"action":"clear"}`); w.Code != 200 {
		t.Fatalf("shared queue clear must succeed, got %d %s", w.Code, w.Body.String())
	}
	// Unshared user control denied.
	r := httptest.NewRequest(http.MethodPost, "/api/mihome/control", strings.NewReader(`{"action":"pause"}`))
	r.AddCookie(&http.Cookie{Name: userCookie, Value: "carol-token"})
	w := httptest.NewRecorder()
	a.mediaEndpoint("control")(w, r)
	if w.Code != 409 && w.Code != 403 {
		t.Fatalf("unshared control must be denied, got %d %s", w.Code, w.Body.String())
	}
}
