package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

type externalPlaybackFixture struct {
	t            *testing.T
	infoRequests int
}

func (f *externalPlaybackFixture) RoundTrip(r *http.Request) (*http.Response, error) {
	reply := func(body string) *http.Response {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}
	}
	if r.URL.Scheme != "https" {
		return nil, errProvider
	}
	switch r.URL.Hostname() + r.URL.Path {
	case minaHost + "/remote/ubus":
		if err := r.ParseForm(); err != nil {
			return nil, err
		}
		info := `{"status":1,"volume":29,"loop_type":1,"media_type":3,"play_song_detail":{"audio_id":"540814728418507","title":"状态标题","artist":"状态歌手","position":111000,"duration":199000},"track_list":["540814728418507"]}`
		data, _ := json.Marshal(map[string]string{"info": info})
		body, _ := json.Marshal(map[string]any{"code": 0, "data": json.RawMessage(data)})
		return reply(string(body)), nil
	case "content-aibox.v.mitvos.com/audio/info":
		f.infoRequests++
		body, _ := io.ReadAll(r.Body)
		form, err := url.ParseQuery(string(body))
		if err != nil || form.Get("audioIdList") != "[540814728418507]" {
			f.t.Errorf("audio info form: %s", body)
		}
		return reply(`{"code":0,"data":{"songList":[{"audioID":540814728418507,"name":"我不难过","artistName":"李荣浩","duration":199}]}}`), nil
	default:
		return nil, errProvider
	}
}

func TestExternalSpeakerPlaybackShowsSongTitle(t *testing.T) {
	fixture := &externalPlaybackFixture{t: t}
	provider := xiaomi{transport: fixture}
	app := &app{xiaomi: provider, remoteTitles: map[string]string{}}
	status, err := provider.playbackStatus(context.Background(), &authorization{deviceID: fakeDevice, userID: fakeUser, serviceToken: fakeToken}, fakeDevice)
	if err != nil {
		t.Fatal(err)
	}
	if status.AudioID == "" {
		t.Fatal("missing audio id")
	}
	if err := app.populatePlaybackTitle(context.Background(), status, &authorization{deviceID: fakeDevice, userID: fakeUser, serviceToken: fakeToken}, fakeDevice); err != nil {
		t.Fatal(err)
	}
	if status.Title != "我不难过 - 李荣浩" {
		t.Fatalf("external playback title = %q; info requests = %d", status.Title, fixture.infoRequests)
	}
	status.Title = ""
	if err := app.populatePlaybackTitle(context.Background(), status, &authorization{deviceID: fakeDevice, userID: fakeUser, serviceToken: fakeToken}, fakeDevice); err != nil {
		t.Fatal(err)
	}
	if status.Title != "我不难过 - 李荣浩" || fixture.infoRequests != 1 {
		t.Fatalf("cached title = %q, requests = %d", status.Title, fixture.infoRequests)
	}
}

func TestPlaybackTitlePrefersLocalAndCachesRemote(t *testing.T) {
	fixture := &externalPlaybackFixture{t: t}
	app := &app{xiaomi: xiaomi{transport: fixture}, media: &mediaStore{}, remoteTitles: map[string]string{}, remoteRequests: map[string]time.Time{}}
	app.media.tracks = []track{{ID: "540814728418507", Name: "本地歌曲"}}
	status := &playback{AudioID: "540814728418507"}
	if err := app.populatePlaybackTitle(context.Background(), status, &authorization{deviceID: fakeDevice, userID: fakeUser, serviceToken: fakeToken}, fakeDevice); err != nil {
		t.Fatal(err)
	}
	if status.Title != "本地歌曲" || fixture.infoRequests != 0 {
		t.Fatalf("local title = %q, info requests = %d", status.Title, fixture.infoRequests)
	}
	app.media = nil
	for i := 0; i < 2; i++ {
		status = &playback{AudioID: "540814728418507"}
		if err := app.populatePlaybackTitle(context.Background(), status, &authorization{deviceID: fakeDevice, userID: fakeUser, serviceToken: fakeToken}, fakeDevice); err != nil {
			t.Fatal(err)
		}
		if status.Title != "我不难过 - 李荣浩" {
			t.Fatalf("cached title = %q", status.Title)
		}
	}
	if fixture.infoRequests != 1 {
		t.Fatalf("info requests = %d, want 1", fixture.infoRequests)
	}
}

func TestDecodeAudioInfoRealDeviceShape(t *testing.T) {
	body := []byte(`{"code":0,"message":"Success","data":[{"audioId":4001245340928836569,"name":"我不难过","artistName":"李荣浩"}]}`)
	item, ok := decodeAudioInfo(body, "4001245340928836569")
	if !ok || item.Name != "我不难过" || item.ArtistName != "李荣浩" {
		t.Fatalf("decoded item = %+v, ok = %v", item, ok)
	}
}

func TestSpeakerTitleSurvivesLyricAssociation(t *testing.T) {
	fixture := &externalPlaybackFixture{t: t}
	a := &app{xiaomi: xiaomi{transport: fixture}, remoteTitles: map[string]string{}, remoteSongs: map[string]string{"540814728418507": "cached"}}
	status := &playback{AudioID: "540814728418507"}
	if err := a.populatePlaybackTitle(context.Background(), status, &authorization{deviceID: fakeDevice, userID: fakeUser, serviceToken: fakeToken}, fakeDevice); err != nil {
		t.Fatal(err)
	}
	if status.Title != "我不难过 - 李荣浩" || status.LyricID != "cached" {
		t.Fatalf("status = %+v", status)
	}
}

type capturedLyricFixture struct {
	t             *testing.T
	searchRequest bool
	lyricRequest  bool
}

func (f *capturedLyricFixture) RoundTrip(r *http.Request) (*http.Response, error) {
	response := func(body string) *http.Response {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}
	}
	switch r.URL.Hostname() + r.URL.Path {
	case "content-aibox.v.mitvos.com/audio/info":
		return response(`{"code":0,"data":[{"audioId":4001245340928836569,"name":"我不难过","artistName":"李荣浩","albumName":"耳朵","cover":"https://cdn.example.com/cover.jpg"}]}`), nil
	case "content-aibox.v.mitvos.com/search/content":
		f.searchRequest = true
		if err := r.ParseForm(); err != nil {
			return nil, err
		}
		if got := r.Form.Get("query"); got != "我不难过 李荣浩" {
			f.t.Errorf("search query = %q", got)
		}
		return response(`{"code":0,"data":{"songList":[{"name":"我不难过","originSongID":"203858211","artist":{"name":"李荣浩"}}]}}`), nil
	case "content-aibox.v.mitvos.com/lyric/qq":
		f.lyricRequest = true
		if r.URL.Query().Get("originSongId") != "203858211" || r.URL.Query().Get("userId") != fakeUser {
			f.t.Errorf("lyric query = %s", r.URL.RawQuery)
		}
		return response("[00:00.29]我真的懂\n[00:04.00]你不是喜新厌旧"), nil
	default:
		return nil, errProvider
	}
}

func TestCapturedAudioIDMetadataAndQQLyric(t *testing.T) {
	fixture := &capturedLyricFixture{t: t}
	provider := xiaomi{transport: fixture}
	auth := &authorization{deviceID: fakeDevice, userID: fakeUser, serviceToken: fakeToken}
	a := &app{xiaomi: provider}
	status := &playback{AudioID: "4001245340928836569"}
	if err := a.populatePlaybackTitle(context.Background(), status, auth, fakeDevice); err != nil {
		t.Fatal(err)
	}
	if status.Name != "我不难过" || status.Artist != "李荣浩" || status.Album != "耳朵" || status.Cover == "" {
		t.Fatalf("metadata = %+v", status)
	}
	item, ok := a.cachedRemoteInfo(status.AudioID)
	if !ok {
		t.Fatal("audio metadata was not cached")
	}
	originID, err := provider.originSongID(context.Background(), auth, fakeDevice, item)
	if err != nil {
		t.Fatal(err)
	}
	lyric, err := provider.qqLyric(context.Background(), auth, originID)
	if err != nil || !strings.Contains(lyric, "我真的懂") || !fixture.searchRequest || !fixture.lyricRequest {
		t.Fatalf("origin = %q, lyric = %q, err = %v", originID, lyric, err)
	}
}

func TestNativePlaybackMetadataSurvivesInfoFailure(t *testing.T) {
	fixture := &failingInfoFixture{}
	provider := xiaomi{transport: fixture}
	a := &app{xiaomi: provider}
	auth := &authorization{deviceID: fakeDevice, userID: fakeUser, serviceToken: fakeToken}
	status, err := provider.playbackStatus(context.Background(), auth, fakeDevice)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.populatePlaybackTitle(context.Background(), status, auth, fakeDevice); err != nil {
		t.Fatal(err)
	}
	if status.Title != "原生歌名 - 原声歌手" || status.Name != "原生歌名" {
		t.Fatalf("native title was lost: %+v", status)
	}
	if item, ok := a.cachedRemoteInfo(status.AudioID); !ok || item.Name != "原生歌名" {
		t.Fatalf("native metadata was not cached: %+v, %v", item, ok)
	}
}

type failingInfoFixture struct{}

func (*failingInfoFixture) RoundTrip(r *http.Request) (*http.Response, error) {
	response := func(body string) *http.Response {
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}
	}
	switch r.URL.Hostname() + r.URL.Path {
	case minaHost + "/remote/ubus":
		info := `{"status":1,"volume":29,"play_song_detail":{"audio_id":"native-1","title":"原生歌名","artist":"原声歌手","cover":"https://example.com/native.jpg","position":1000,"duration":2000}}`
		data, _ := json.Marshal(map[string]string{"info": info})
		body, _ := json.Marshal(map[string]any{"code": 0, "data": json.RawMessage(data)})
		return response(string(body)), nil
	case "content-aibox.v.mitvos.com/audio/info":
		return response(`{"code":0,"data":[]}`), nil
	default:
		return nil, errProvider
	}
}
