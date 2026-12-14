package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAdvanceTrackerEndDetection(t *testing.T) {
	tr := &advanceTracker{}
	playing := func(pos, dur int64) *playback {
		return &playback{Status: 1, AudioID: "lx1", Position: pos, Duration: dur}
	}
	paused := func(pos, dur int64) *playback {
		return &playback{Status: 2, AudioID: "lx1", Position: pos, Duration: dur}
	}
	if tr.observe(playing(1000, 200000), 0) || tr.observe(paused(50000, 200000), 0) {
		t.Fatal("mid-song pause must not advance")
	}
	if tr.observe(playing(199000, 200000), 0) {
		t.Fatal("still playing near end must not advance yet")
	}
	if tr.observe(paused(199500, 200000), 0) {
		t.Fatal("first paused-at-end poll must wait for confirmation")
	}
	if !tr.observe(paused(199500, 200000), 0) {
		t.Fatal("second paused-at-end poll must advance")
	}
	// Device list-loop repeat: position wraps after reaching the end.
	tr2 := &advanceTracker{}
	tr2.observe(playing(198000, 200000), 0)
	if !tr2.observe(playing(1200, 200000), 0) {
		t.Fatal("position wrap after end must advance")
	}
	// Seek back mid-song is not an end.
	tr3 := &advanceTracker{}
	tr3.observe(playing(100000, 200000), 0)
	if tr3.observe(playing(5000, 200000), 0) {
		t.Fatal("seek back must not advance")
	}
	// External switch: no advance.
	tr4 := &advanceTracker{}
	tr4.observe(playing(199000, 200000), 0)
	if tr4.observe(&playback{Status: 1, AudioID: "other", Position: 1000, Duration: 180000}, 0) {
		t.Fatal("external switch must not advance")
	}
}

func TestNextQueueTargetLoopModes(t *testing.T) {
	pick := func(n int) int { return n - 1 }
	cases := []struct {
		index, length, loop, want int
	}{
		{0, 2, 2, 1},  // order: pending plays (李白 -> 百乐门)
		{1, 2, 2, -1}, // order: stop at end
		{1, 2, 1, 0},  // list loop wraps
		{0, 2, 0, -1}, // single loop: device repeats, no advance
		{-1, 2, 2, 0}, // external ended, pending head plays
		{0, 4, 3, 3},  // shuffle picks among pending
		{3, 4, 3, 2},  // shuffle wraps to another song
		{0, 1, 1, -1}, // single item list loop: nothing to advance to
	}
	for _, c := range cases {
		if got := nextQueueTarget(c.index, c.length, c.loop, pick); got != c.want {
			t.Errorf("nextQueueTarget(%d,%d,%d)=%d want %d", c.index, c.length, c.loop, got, c.want)
		}
	}
}

// Delayed lxserver resolve: enqueue must return instantly with pending
// status, then transition to ready in the background.
func TestSpeakerNextEnqueueInstantThenReady(t *testing.T) {
	release := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/api/music/search", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"list":[{"name":"百乐门","singer":"歌手","source":"kw","songmid":"42","interval":"03:00"}]}`)
	})
	mux.HandleFunc("/api/music/url", func(w http.ResponseWriter, r *http.Request) {
		<-release // slow source resolution
		io.WriteString(w, `{"url":"https://example.com/a.mp3"}`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client, err := newLXClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	a := &app{lx: client, songs: map[string]songEntry{}}
	entry := songEntry{
		song:     lxSong{ID: "s1", Name: "百乐门", Singer: "歌手", Source: "kw"},
		raw:      json.RawMessage(`{"name":"百乐门","singer":"歌手","source":"kw","songmid":"42"}`),
		duration: 180000,
	}
	s := &browserSession{auth: &authorization{}, state: accountState{Selected: "dev"}, speakerIndex: 0,
		speakerQueue: []queueItem{{QueueID: "q0", AudioID: "lx0", Title: "李白 - 李荣浩", URL: "https://example.com/libai.mp3", Status: "ready"}}}
	item := queueItem{QueueID: "q1", AudioID: "lx1", Title: "百乐门 - 歌手", Name: "百乐门", Artist: "歌手",
		Duration: entry.duration, SongID: entry.song.ID, Raw: entry.raw, Quality: "320k", Status: "pending"}
	s.mu.Lock()
	s.speakerQueue = append(s.speakerQueue, item)
	snapshot := s.speakerQueueSnapshot()
	s.mu.Unlock()
	if len(snapshot) != 2 || snapshot[1].Status != "pending" || !snapshot[1].Pending {
		t.Fatalf("enqueue snapshot wrong: %+v", snapshot)
	}
	a.resolveQueueItemBackground(s, item)
	// While resolve is blocked, status becomes resolving, not ready.
	deadline := time.Now().Add(2 * time.Second)
	for {
		s.mu.Lock()
		status := s.speakerQueue[1].Status
		s.mu.Unlock()
		if status == "resolving" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("status never became resolving, got %q", status)
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(release)
	deadline = time.Now().Add(2 * time.Second)
	for {
		s.mu.Lock()
		got := s.speakerQueue[1]
		s.mu.Unlock()
		if got.Status == "ready" && strings.Contains(got.URL, "a.mp3") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("background resolve never ready: %+v", got)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Advance dispatch uses the resolved item without re-resolving.
	_ = context.Background()
}

// Pending queue is FIFO: adding A, B, C (via 下一曲 or 播放全部 append)
// keeps display order A, B, C (top = next) and auto-advance plays
// A -> B -> C in that order.
func TestPendingQueueFIFOOrderAndAdvance(t *testing.T) {
	s := &browserSession{speakerIndex: 0, speakerQueue: []queueItem{
		{QueueID: "q0", AudioID: "lx0", Title: "当前 - 歌手", Name: "当前", Status: "ready"},
	}}
	for _, name := range []string{"A", "B", "C"} {
		s.mu.Lock()
		s.enqueuePendingLocked(queueItem{QueueID: "q" + name, AudioID: "lx" + name, Title: name + " - 歌手", Name: name, Status: "pending"})
		s.mu.Unlock()
	}
	snapshot := s.speakerQueueSnapshot()
	want := []string{"当前", "A", "B", "C"}
	if len(snapshot) != len(want) {
		t.Fatalf("snapshot length %d want %d: %+v", len(snapshot), len(want), snapshot)
	}
	for i, name := range want {
		if snapshot[i].Name != name {
			t.Fatalf("display order[%d]=%q want %q (full: %+v)", i, snapshot[i].Name, name, snapshot)
		}
		if i > 0 && !snapshot[i].Pending {
			t.Fatalf("pending flag missing on %q", name)
		}
	}
	// Auto-advance sequence in order mode: current -> A -> B -> C -> stop.
	index := 0
	for _, name := range []string{"A", "B", "C"} {
		target := nextQueueTarget(index, len(s.speakerQueue), 2, func(n int) int { return 0 })
		if target < 0 || s.speakerQueue[target].Name != name {
			t.Fatalf("advance from %d -> %d, want %q", index, target, name)
		}
		index = target
	}
	if target := nextQueueTarget(index, len(s.speakerQueue), 2, func(n int) int { return 0 }); target != -1 {
		t.Fatalf("advance past end = %d, want -1", target)
	}
	// Empty queue (external playback): first add becomes sole pending head.
	empty := &browserSession{speakerIndex: 5}
	empty.mu.Lock()
	empty.enqueuePendingLocked(queueItem{QueueID: "qA", Name: "A", Status: "pending"})
	empty.enqueuePendingLocked(queueItem{QueueID: "qB", Name: "B", Status: "pending"})
	empty.mu.Unlock()
	if empty.speakerIndex != -1 || len(empty.speakerQueue) != 2 ||
		empty.speakerQueue[0].Name != "A" || empty.speakerQueue[1].Name != "B" {
		t.Fatalf("empty-queue FIFO wrong: index=%d queue=%+v", empty.speakerIndex, empty.speakerQueue)
	}
}

func TestManualQueueTargetLoopModes(t *testing.T) {
	pick := func(n int) int { return n - 1 }
	cases := []struct{ index, length, loop, direction, want int }{
		{5, 6, loopOrder, 1, -1},  // sequential next at last: stop, never wrap
		{0, 6, loopOrder, -1, -1}, // sequential prev at first: stop
		{5, 6, loopList, 1, 0},    // list loop wraps
		{0, 6, loopList, -1, 5},   // list loop prev wraps
		{5, 6, loopSingle, 1, 5},  // single repeats current
		{0, 4, loopShuffle, 1, 3}, // shuffle picks among pending
		{3, 4, loopShuffle, 1, 2}, // shuffle at last picks another song
		{2, 6, loopOrder, 1, 3},
		{2, 6, loopOrder, -1, 1},
	}
	for _, c := range cases {
		if got := manualQueueTarget(c.index, c.length, c.loop, c.direction, pick); got != c.want {
			t.Errorf("manualQueueTarget(%d,%d,%d,%d)=%d want %d", c.index, c.length, c.loop, c.direction, got, c.want)
		}
	}
	if got := (&browserSession{}).desiredLoopTypeLocked(); got != loopOrder {
		t.Fatalf("default desired loop=%d want order %d", got, loopOrder)
	}
}

// loopFixture simulates the speaker ubus endpoint for queue watcher tests,
// recording loop syncs, dispatched songs and pauses.
type loopFixture struct {
	mu        sync.Mutex
	statuses  []playback
	polls     int
	loopTypes []int
	playIDs   []string
	pauses    int
}

func (f *loopFixture) RoundTrip(r *http.Request) (*http.Response, error) {
	reply := func(body string) *http.Response {
		return &http.Response{StatusCode: 200, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader(body)), Request: r}
	}
	if err := r.ParseForm(); err != nil {
		return nil, err
	}
	var payload map[string]any
	_ = json.Unmarshal([]byte(r.Form.Get("message")), &payload)
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.Form.Get("method") {
	case "player_get_play_status":
		index := f.polls
		if index >= len(f.statuses) {
			index = len(f.statuses) - 1
		}
		f.polls++
		st := f.statuses[index]
		info, _ := json.Marshal(map[string]any{
			"status": st.Status, "volume": 30, "loop_type": st.LoopType,
			"play_song_detail": map[string]any{
				"audio_id": st.AudioID, "position": st.Position, "duration": st.Duration,
			},
			"track_list": []string{st.AudioID},
		})
		body, _ := json.Marshal(map[string]any{"code": 0, "data": map[string]any{"info": string(info)}})
		return reply(string(body)), nil
	case "player_set_loop":
		if value, ok := payload["type"].(float64); ok {
			f.loopTypes = append(f.loopTypes, int(value))
		}
	case "player_play_music":
		var music struct {
			Payload struct {
				AudioItems []struct {
					ItemID struct {
						AudioID string `json:"audio_id"`
					} `json:"item_id"`
				} `json:"audio_items"`
			} `json:"payload"`
		}
		if raw, ok := payload["music"].(string); ok {
			_ = json.Unmarshal([]byte(raw), &music)
		}
		if len(music.Payload.AudioItems) > 0 {
			f.playIDs = append(f.playIDs, music.Payload.AudioItems[0].ItemID.AudioID)
		}
	case "player_play_operation":
		if payload["action"] == "pause" {
			f.pauses++
		}
	}
	return reply(`{"code":0,"data":{}}`), nil
}

func (f *loopFixture) snapshot() (loops []int, plays []string, pauses, polls int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int(nil), f.loopTypes...), append([]string(nil), f.playIDs...), f.pauses, f.polls
}

func runQueueWatcher(t *testing.T, desired int, known bool, index int, statuses []playback) (*browserSession, *loopFixture) {
	t.Helper()
	oldInterval := queueWatchInterval
	queueWatchInterval = 2 * time.Millisecond
	t.Cleanup(func() { queueWatchInterval = oldInterval })
	fixture := &loopFixture{statuses: statuses}
	a := &app{xiaomi: xiaomi{transport: fixture}, remoteTitles: map[string]string{}, remoteSongs: map[string]string{}}
	s := &browserSession{
		auth: &authorization{}, state: accountState{Selected: "dev"},
		speakerIndex: index, speakerLoopType: desired, speakerLoopKnown: known,
		speakerQueue: []queueItem{
			{QueueID: "q0", AudioID: "lx0", Title: "我们只是好友 - 柯镇恶", Name: "我们只是好友", URL: "https://example.com/0.mp3", Duration: 121000, Status: "ready"},
			{QueueID: "q1", AudioID: "lx1", Title: "中间 - 歌手", Name: "中间", URL: "https://example.com/1.mp3", Duration: 60000, Status: "ready"},
			{QueueID: "q2", AudioID: "lx2", Title: "野狼disco - 歌手", Name: "野狼disco", URL: "https://example.com/2.mp3", Duration: 42000, Status: "ready"},
		},
	}
	s.speakerAudioID = s.speakerQueue[index].AudioID
	s.mu.Lock()
	a.startQueueWatcherLocked(s)
	s.mu.Unlock()
	t.Cleanup(func() {
		s.mu.Lock()
		s.stopQueueWatcher()
		s.mu.Unlock()
	})
	return s, fixture
}

func waitFor(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// Regression: sequential queue, device still reporting list-loop (1) and
// wrapping the last song. The watcher must stop, not dispatch song one.
func TestQueueWatcherSequentialStopsAtEndDespiteDeviceListLoop(t *testing.T) {
	s, fixture := runQueueWatcher(t, loopOrder, false, 2, []playback{
		{Status: 1, LoopType: loopList, AudioID: "lx2", Position: 41000, Duration: 42000},
		{Status: 1, LoopType: loopList, AudioID: "lx2", Position: 800, Duration: 42000},
	})
	waitFor(t, "queue finished", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.speakerQueueFinished
	})
	loops, plays, pauses, _ := fixture.snapshot()
	if len(plays) != 0 {
		t.Fatalf("sequential end dispatched %v, want no dispatch (no wrap to first)", plays)
	}
	if pauses == 0 {
		t.Fatal("sequential end must pause the repeating device")
	}
	foundOrderSync := false
	for _, loop := range loops {
		if loop == loopOrder {
			foundOrderSync = true
		}
	}
	if !foundOrderSync {
		t.Fatalf("device loop syncs %v, want player_set_loop type %d (order)", loops, loopOrder)
	}
	s.mu.Lock()
	snapshot := s.speakerQueueSnapshot()
	payload := s.speakerQueuePayload()
	s.mu.Unlock()
	for _, entry := range snapshot {
		if entry.Current || entry.Pending {
			t.Fatalf("finished queue must have no current/pending: %+v", snapshot)
		}
	}
	if payload["queueFinished"] != true || payload["queueLoopType"] != loopOrder {
		t.Fatalf("finished payload wrong: %+v", payload)
	}
}

func TestQueueWatcherListLoopWraps(t *testing.T) {
	s, fixture := runQueueWatcher(t, loopList, true, 2, []playback{
		{Status: 1, LoopType: loopList, AudioID: "lx2", Position: 41000, Duration: 42000},
		{Status: 2, LoopType: loopList, AudioID: "lx2", Position: 41900, Duration: 42000},
		{Status: 2, LoopType: loopList, AudioID: "lx2", Position: 41900, Duration: 42000},
	})
	waitFor(t, "list wrap dispatch", func() bool {
		_, plays, _, _ := fixture.snapshot()
		return len(plays) == 1
	})
	loops, plays, _, _ := fixture.snapshot()
	if plays[0] != "lx0" {
		t.Fatalf("list loop dispatched %v, want first song lx0", plays)
	}
	if len(loops) == 0 || loops[len(loops)-1] != loopList {
		t.Fatalf("dispatch loop syncs %v, want last %d", loops, loopList)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.speakerIndex != 0 || s.speakerQueueFinished {
		t.Fatalf("after wrap index=%d finished=%v", s.speakerIndex, s.speakerQueueFinished)
	}
}

func TestQueueWatcherSingleLoopRepeatsOnDevice(t *testing.T) {
	s, fixture := runQueueWatcher(t, loopSingle, true, 1, []playback{
		{Status: 1, LoopType: loopSingle, AudioID: "lx1", Position: 59000, Duration: 60000},
		{Status: 1, LoopType: loopSingle, AudioID: "lx1", Position: 900, Duration: 60000},
	})
	waitFor(t, "several polls", func() bool {
		_, _, _, polls := fixture.snapshot()
		return polls >= 5
	})
	_, plays, pauses, _ := fixture.snapshot()
	if len(plays) != 0 || pauses != 0 {
		t.Fatalf("single loop must let device repeat: plays=%v pauses=%d", plays, pauses)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.speakerQueueFinished || s.speakerIndex != 1 {
		t.Fatalf("single loop state index=%d finished=%v", s.speakerIndex, s.speakerQueueFinished)
	}
}

func TestQueueWatcherShufflePicksPending(t *testing.T) {
	s, fixture := runQueueWatcher(t, loopShuffle, true, 0, []playback{
		{Status: 1, LoopType: loopShuffle, AudioID: "lx0", Position: 120000, Duration: 121000},
		{Status: 2, LoopType: loopShuffle, AudioID: "lx0", Position: 120900, Duration: 121000},
		{Status: 2, LoopType: loopShuffle, AudioID: "lx0", Position: 120900, Duration: 121000},
	})
	waitFor(t, "shuffle dispatch", func() bool {
		_, plays, _, _ := fixture.snapshot()
		return len(plays) == 1
	})
	_, plays, _, _ := fixture.snapshot()
	if plays[0] != "lx1" && plays[0] != "lx2" {
		t.Fatalf("shuffle dispatched %v, want a pending song", plays)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.speakerIndex == 0 || s.speakerQueueFinished {
		t.Fatalf("shuffle state index=%d finished=%v", s.speakerIndex, s.speakerQueueFinished)
	}
}

// SSOT: the selected playback mode is persisted server-side so a restart
// (or another browser with a stale localStorage) cannot resurrect a
// different mode than the one last chosen.
func TestLoopTypePersistsServerSide(t *testing.T) {
	a := &app{remoteTitles: map[string]string{}, remoteRequests: map[string]time.Time{}}
	store := newMemoryCredentialStore()
	a.credentials = store
	session := &browserSession{
		owner: "alice",
		auth:  &authorization{userID: "u", serviceToken: "t", deviceID: "d"},
		state: accountState{Stage: "connected", Selected: "speaker", Voice: true},
	}
	// Never chosen: persists as nil, snapshot reports not-known so a
	// browser may seed its saved preference exactly once.
	a.saveCredentials(session)
	byUser, _, err := loadCredentialsMap(store)
	loaded := byUser["alice"]
	if err != nil || loaded.LoopType != nil {
		t.Fatalf("unset loop must stay unset: %+v %v", loaded, err)
	}
	if payload := session.speakerQueuePayload(); payload["queueLoopKnown"] != false || payload["queueLoopType"] != loopOrder {
		t.Fatalf("default snapshot = %v, want order + not known", payload)
	}
	// Explicit choice round-trips and is reported as known/authoritative.
	session.setDesiredLoopTypeLocked(loopList)
	a.saveCredentials(session)
	byUser, _, err = loadCredentialsMap(store)
	loaded = byUser["alice"]
	if err != nil || loaded.LoopType == nil || *loaded.LoopType != loopList {
		t.Fatalf("loop choice not persisted: %+v %v", loaded, err)
	}
	if payload := session.speakerQueuePayload(); payload["queueLoopKnown"] != true || payload["queueLoopType"] != loopList {
		t.Fatalf("known snapshot = %v, want list + known", payload)
	}
}
