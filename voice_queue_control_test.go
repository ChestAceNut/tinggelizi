package main

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

type fixtureRoundTripper func(*http.Request) (*http.Response, error)

func (f fixtureRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestVoiceNextPhraseDispatchesNextQueuedSongEvenInSingleLoop(t *testing.T) {
	intent, ok := parseVoiceRequest(voiceRequest{Query: "小爱同学，下一曲"})
	if !ok || intent.Kind != voiceControlIntent || intent.Control != "next" {
		t.Fatalf("voice request = %+v, %v; want next queue control", intent, ok)
	}
	if target := manualQueueTarget(0, 2, loopSingle, 1, nil); target != 1 {
		t.Fatalf("manual next target = %d, want 1", target)
	}

	var methods []string
	transport := fixtureRoundTripper(func(r *http.Request) (*http.Response, error) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse fake request: %v", err)
		}
		methods = append(methods, r.Form.Get("method"))
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"code":0,"data":{}}`)), Request: r}, nil
	})
	app := &app{xiaomi: xiaomi{transport: transport}}
	auth := &authorization{deviceID: "fixture-device", userID: "fixture-user", serviceToken: "fixture-token"}
	session := &browserSession{
		auth: auth, state: accountState{Selected: "fixture-speaker"},
		speakerLoopType: loopSingle, speakerLoopKnown: true, speakerIndex: 0,
		speakerQueue: []queueItem{
			{QueueID: "current", AudioID: "audio-current", Title: "当前歌曲", Name: "当前歌曲", URL: "https://fixture.invalid/current"},
			{QueueID: "next", AudioID: "audio-next", Title: "下一歌曲", Name: "下一歌曲", URL: "https://fixture.invalid/next"},
		},
		voiceCancel: func() {},
	}
	app.handleVoiceIntent(context.Background(), session, auth, "fixture-speaker", intent)
	if session.speakerIndex != 1 {
		t.Fatalf("speaker queue index = %d, want 1", session.speakerIndex)
	}
	if len(methods) != 2 || methods[0] != "player_set_loop" || methods[1] != "player_play_music" {
		t.Fatalf("fake Xiaomi calls = %v, want loop sync then queue dispatch", methods)
	}
}

func TestParseVoiceControlActionRecognizesNextAndPreviousVariants(t *testing.T) {
	cases := []struct{ query, want string }{
		{"小爱同学，下一曲", "next"},
		{"请播放下一首歌", "next"},
		{"切换到下一首", "next"},
		{"上一首歌", "prev"},
	}
	for _, test := range cases {
		t.Run(test.query, func(t *testing.T) {
			got, ok := parseVoiceControlAction(voiceRequest{Query: test.query})
			if !ok || got != test.want {
				t.Fatalf("parseVoiceControlAction(%q) = %q, %v; want %q, true", test.query, got, ok, test.want)
			}
		})
	}
	if _, ok := parseVoiceControlAction(voiceRequest{Query: "下一首", Domain: "weather"}); ok {
		t.Fatal("non-music voice domain must not control the speaker queue")
	}
}

func TestVoiceControlDoesNotMatchSongNamesOrOtherCommands(t *testing.T) {
	for _, query := range []string{"播放下一个天亮", "播放下一首情歌", "下一个星期天气", "换一首诗", "暂停", "随机播放"} {
		t.Run(query, func(t *testing.T) {
			if action, ok := parseVoiceControlAction(voiceRequest{Query: query}); ok {
				t.Fatalf("%q incorrectly became queue control %q", query, action)
			}
		})
	}
	if intent, ok := parseVoiceRequest(voiceRequest{Query: "播放下一首情歌"}); !ok || intent.Kind != voiceSongIntent || intent.Query != "下一首情歌" {
		t.Fatalf("song title with a control-like prefix parsed as %+v, %v; want ordinary song request", intent, ok)
	}
}
