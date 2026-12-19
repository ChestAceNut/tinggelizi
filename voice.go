package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

var lxFallbackSources = []string{"tx", "kw", "wy", "mg", "kg"}

type voiceRequest struct {
	ID        string
	Query     string
	Domain    string
	Action    string
	Timestamp int64
}

// voiceReadError carries a safe, concrete failure category for the UI.
// It never contains credentials, device ids, or upstream bodies.
type voiceReadError struct {
	Category string
	Status   int
	Err      error
}

func (e *voiceReadError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("%s（HTTP %d）", e.Category, e.Status)
	}
	if e.Err != nil {
		return e.Category + "：" + e.Err.Error()
	}
	return e.Category
}
func (e *voiceReadError) Unwrap() error { return e.Err }

// voiceRequests reads conversation history the way lxserver does on real
// hardware: L05C and most models use the userprofile conversation HTTP API;
// only M01 uses ubus nlp_result_get. The other path is tried as fallback so a
// single endpoint failure does not silently disable takeover.
func (x xiaomi) voiceRequests(ctx context.Context, auth *authorization, device, hardware string) ([]voiceRequest, error) {
	if strings.EqualFold(hardware, "M01") {
		requests, err := x.voiceRequestsUbus(ctx, auth, device)
		if err == nil {
			return requests, nil
		}
		if hardware != "" {
			if fallback, fallbackErr := x.voiceRequestsConversation(ctx, auth, device, hardware); fallbackErr == nil {
				return fallback, nil
			}
		}
		return nil, err
	}
	if hardware == "" {
		requests, err := x.voiceRequestsUbus(ctx, auth, device)
		if err != nil {
			return nil, &voiceReadError{Category: "设备型号未上报且 ubus 语音记录读取失败", Err: err}
		}
		return requests, nil
	}
	requests, err := x.voiceRequestsConversation(ctx, auth, device, hardware)
	if err == nil {
		return requests, nil
	}
	fallback, fallbackErr := x.voiceRequestsUbus(ctx, auth, device)
	if fallbackErr == nil {
		return fallback, nil
	}
	if errors.Is(err, errExpired) && errors.Is(fallbackErr, errExpired) {
		return nil, errExpired
	}
	return nil, &voiceReadError{Category: "对话记录接口与 ubus 均失败", Err: fmt.Errorf("%v；ubus：%v", err, fallbackErr)}
}

func (x xiaomi) voiceRequestsConversation(ctx context.Context, auth *authorization, device, hardware string) ([]voiceRequest, error) {
	query := url.Values{
		"source":    {"dialogu"},
		"hardware":  {hardware},
		"timestamp": {strconv.FormatInt(time.Now().UnixMilli(), 10)},
		"limit":     {"5"},
	}
	address := "https://userprofile.mina.mi.com/device_profile/v2/conversation?" + query.Encode()
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	res, body, err := x.get(ctx, address, auth.deviceID, nil,
		cookie("userId", auth.userID), cookie("serviceToken", auth.serviceToken),
		cookie("channel", "MI_APP_STORE"), cookie("deviceId", device))
	if err != nil {
		return nil, &voiceReadError{Category: "对话记录接口网络失败", Err: err}
	}
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return nil, &voiceReadError{Category: "对话记录接口拒绝登录状态", Status: res.StatusCode, Err: errExpired}
	}
	if res.StatusCode != http.StatusOK {
		return nil, &voiceReadError{Category: "对话记录接口异常", Status: res.StatusCode}
	}
	var envelope struct {
		Code json.RawMessage `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	if decodeReply(body, &envelope) != nil {
		return nil, &voiceReadError{Category: "对话记录响应无法解析"}
	}
	if len(envelope.Code) > 0 && text(envelope.Code) != "0" {
		return nil, &voiceReadError{Category: "对话记录接口返回错误码 " + text(envelope.Code)}
	}
	raw := envelope.Data
	for i := 0; i < 3; i++ {
		var encoded string
		if json.Unmarshal(raw, &encoded) != nil {
			break
		}
		raw = json.RawMessage(encoded)
	}
	var data struct {
		Records []struct {
			Query   string          `json:"query"`
			Time    json.RawMessage `json:"time"`
			Answers []struct {
				Type string `json:"type"`
			} `json:"answers"`
		} `json:"records"`
	}
	if len(raw) == 0 || string(raw) == "null" {
		return []voiceRequest{}, nil
	}
	if json.Unmarshal(raw, &data) != nil {
		return nil, &voiceReadError{Category: "对话记录内容无法解析"}
	}
	requests := make([]voiceRequest, 0, len(data.Records))
	for _, record := range data.Records {
		queryText := strings.TrimSpace(record.Query)
		if queryText == "" {
			continue
		}
		stamp, _ := strconv.ParseInt(text(record.Time), 10, 64)
		requests = append(requests, voiceRequest{
			ID: fmt.Sprintf("conversation-%d", stamp), Query: queryText, Timestamp: stamp,
		})
	}
	sort.SliceStable(requests, func(i, j int) bool { return requests[i].Timestamp > requests[j].Timestamp })
	return requests, nil
}

func (x xiaomi) voiceRequestsUbus(ctx context.Context, auth *authorization, device string) ([]voiceRequest, error) {
	data, err := x.ubus(ctx, auth, device, "mibrain", "nlp_result_get", map[string]any{}, nil)
	if err != nil {
		if errors.Is(err, errExpired) {
			return nil, err
		}
		return nil, &voiceReadError{Category: "ubus nlp_result_get 失败", Err: err}
	}
	var holder struct {
		Info json.RawMessage `json:"info"`
	}
	if json.Unmarshal(data, &holder) != nil {
		return nil, &voiceReadError{Category: "ubus 语音记录响应无法解析"}
	}
	raw := holder.Info
	for i := 0; i < 3; i++ {
		var encoded string
		if json.Unmarshal(raw, &encoded) != nil {
			break
		}
		raw = json.RawMessage(encoded)
	}
	var body struct {
		Result []struct {
			NLP json.RawMessage `json:"nlp"`
		} `json:"result"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return nil, &voiceReadError{Category: "ubus 语音记录内容无法解析"}
	}
	requests := make([]voiceRequest, 0, len(body.Result))
	for _, item := range body.Result {
		if len(item.NLP) == 0 || string(item.NLP) == "null" {
			continue
		}
		nlp := item.NLP
		var encoded string
		if json.Unmarshal(nlp, &encoded) == nil {
			nlp = json.RawMessage(encoded)
		}
		var record struct {
			Meta struct {
				ID        string          `json:"request_id"`
				Timestamp json.RawMessage `json:"timestamp"`
			} `json:"meta"`
			Response struct {
				Answer []struct {
					Domain    string `json:"domain"`
					Action    string `json:"action"`
					Intention struct {
						Query string `json:"query"`
					} `json:"intention"`
				} `json:"answer"`
			} `json:"response"`
		}
		if json.Unmarshal(nlp, &record) != nil {
			continue
		}
		stamp, _ := strconv.ParseInt(text(record.Meta.Timestamp), 10, 64)
		for _, answer := range record.Response.Answer {
			query := strings.TrimSpace(answer.Intention.Query)
			if query == "" {
				continue
			}
			requests = append(requests, voiceRequest{ID: record.Meta.ID, Query: query, Domain: answer.Domain, Action: answer.Action, Timestamp: stamp})
		}
	}
	sort.SliceStable(requests, func(i, j int) bool { return requests[i].Timestamp > requests[j].Timestamp })
	return requests, nil
}

func isTrialPlayback(status *playback) bool {
	if status == nil || status.Status != 1 {
		return false
	}
	// Official trial signature is 60029ms; allow the rounded 60s report too.
	return status.Duration == 60029 || (status.Duration >= 55_000 && status.Duration <= 65_000)
}

type voiceIntentKind int

const (
	voiceSongIntent voiceIntentKind = iota
	voiceArtistIntent
	voiceControlIntent
)

// voiceIntent is a parsed spoken music request. Artist intents queue the
// singer's hot songs; song intents may still carry the singer for matching.
type voiceIntent struct {
	Kind        voiceIntentKind
	Query       string // search text for a song intent
	Artist      string
	Song        string
	MaybeArtist bool   // 我想听<name>: exact singer match wins, else song search
	Control     string // next|prev
}

func normalizeVoiceControlText(value string) string {
	query := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(value), "小爱同学"))
	query = strings.TrimLeftFunc(query, func(r rune) bool { return unicode.IsSpace(r) || strings.ContainsRune("，,：:。．.", r) })
	query = strings.TrimRightFunc(query, func(r rune) bool { return unicode.IsSpace(r) || strings.ContainsRune("，,：:。．.", r) })
	for _, prefix := range []string{"请", "帮我", "给我"} {
		query = strings.TrimSpace(strings.TrimPrefix(query, prefix))
	}
	for _, prefix := range []string{"播放", "切换到", "切换", "换到"} {
		query = strings.TrimSpace(strings.TrimPrefix(query, prefix))
	}
	for _, suffix := range []string{"吧", "呢", "一下"} {
		query = strings.TrimSpace(strings.TrimSuffix(query, suffix))
	}
	return query
}

func voiceQueueControlAction(query string) string {
	switch strings.ToLower(strings.TrimSpace(query)) {
	case "下一首", "下一首歌", "下一首歌曲", "下一首音乐", "下一曲", "下一曲歌", "下一曲歌曲", "下首", "下首歌", "下曲", "下一个", "next", "换一首", "换首歌", "切歌":
		return "next"
	case "上一首", "上一首歌", "上一首歌曲", "上一首音乐", "上一曲", "上一曲歌", "上一曲歌曲", "上首", "上首歌", "上曲", "上一个", "previous", "prev":
		return "prev"
	default:
		return ""
	}
}

func voiceControlCommand(rest string) bool {
	if voiceQueueControlAction(normalizeVoiceControlText(rest)) != "" {
		return true
	}
	for _, prefix := range []string{"暂停", "继续", "恢复", "停止", "切歌", "音量", "大声", "小声", "声音", "静音", "循环", "随机", "单曲", "列表", "顺序", "关闭", "关掉", "打开", "快进", "快退", "重播", "再放一遍"} {
		if strings.HasPrefix(rest, prefix) {
			return true
		}
	}
	return false
}

// parseVoiceControlAction maps explicit next/previous voice commands to the
// server queue. The speaker may still be in single-loop mode, so relying on
// its own next command can repeat the current item instead of dispatching the
// next queued song.
func parseVoiceControlAction(request voiceRequest) (string, bool) {
	domain, action := strings.ToLower(request.Domain), strings.ToLower(request.Action)
	if domain != "" && !strings.Contains(domain, "music") && !strings.Contains(domain, "audio") {
		return "", false
	}
	if action != "" && !strings.Contains(action, "play") && !strings.Contains(action, "control") &&
		!strings.Contains(action, "next") && !strings.Contains(action, "prev") {
		return "", false
	}
	control := voiceQueueControlAction(normalizeVoiceControlText(request.Query))
	return control, control != ""
}

func parseVoiceRequest(request voiceRequest) (voiceIntent, bool) {
	if control, ok := parseVoiceControlAction(request); ok {
		return voiceIntent{Kind: voiceControlIntent, Control: control}, true
	}
	return parseVoiceIntent(request)
}

func trimVoiceTail(value string) string {
	value = strings.TrimSpace(value)
	for _, suffix := range []string{"的热门歌曲", "的热门歌", "热门歌曲", "热门歌", "的歌曲", "的歌", "的音乐", "歌曲", "音乐"} {
		if strings.HasSuffix(value, suffix) && len(value) > len(suffix) {
			return strings.TrimSpace(strings.TrimSuffix(value, suffix))
		}
	}
	return value
}

// parseVoiceIntent recognises, among others:
//
//	播放<歌手>的歌 / 播放歌手<歌手> / 我想听<歌手>  -> artist hot-song queue
//	播放<歌手>的<歌名> / 播放<歌名>                  -> single song
//
// Control commands （暂停/下一首/音量/随机播放…) are never hijacked.
func parseVoiceIntent(request voiceRequest) (voiceIntent, bool) {
	domain, action := strings.ToLower(request.Domain), strings.ToLower(request.Action)
	if domain != "" && !strings.Contains(domain, "music") && !strings.Contains(domain, "audio") {
		return voiceIntent{}, false
	}
	if action != "" && !strings.Contains(action, "play") {
		return voiceIntent{}, false
	}
	query := strings.TrimSpace(request.Query)
	query = strings.TrimPrefix(query, "小爱同学")
	query = strings.TrimLeftFunc(query, func(r rune) bool { return unicode.IsSpace(r) || strings.ContainsRune("，,：:。．.", r) })
	if query == "" || voiceControlCommand(query) {
		return voiceIntent{}, false
	}
	verbs := []string{"我想听一下", "我要听一下", "想听一下", "播放一下", "放一下", "听一下", "我想听", "我要听", "想听", "播放", "放一首", "放首歌", "来一首", "来首歌", "听一首", "听首歌", "点一首", "点首歌", "点歌", "放", "听"}
	rest, maybeArtist := "", false
	for _, verb := range verbs {
		if strings.HasPrefix(query, verb) {
			rest = strings.TrimSpace(strings.TrimPrefix(query, verb))
			maybeArtist = strings.Contains(verb, "想听") || strings.Contains(verb, "要听") || verb == "听"
			break
		}
	}
	if rest == "" {
		return voiceIntent{}, false
	}
	rest = strings.TrimLeftFunc(rest, func(r rune) bool { return unicode.IsSpace(r) || strings.ContainsRune("，,：:。．.", r) })
	rest = strings.TrimSuffix(strings.TrimSuffix(rest, "吧"), "呢")
	rest = strings.TrimSpace(rest)
	if rest == "" || voiceControlCommand(rest) {
		return voiceIntent{}, false
	}
	// 播放歌手周杰伦 / 我想听歌手周杰伦的歌
	if strings.HasPrefix(rest, "歌手") {
		artist := trimVoiceTail(strings.TrimSpace(strings.TrimPrefix(rest, "歌手")))
		if artist != "" {
			return voiceIntent{Kind: voiceArtistIntent, Artist: artist}, true
		}
		return voiceIntent{}, false
	}
	if left, right, ok := strings.Cut(rest, "的"); ok {
		left, right = strings.TrimSpace(left), strings.TrimSpace(right)
		artist := strings.TrimSuffix(left, "唱")
		if artist != "" && right != "" && left != "我" && left != "你" && left != "他" && left != "她" {
			switch right {
			case "歌", "歌曲", "音乐", "热门歌曲", "热门歌", "歌单", "热门":
				return voiceIntent{Kind: voiceArtistIntent, Artist: artist}, true
			}
			return voiceIntent{Kind: voiceSongIntent, Query: right + " " + artist, Artist: artist, Song: right}, true
		}
	}
	// 我想听周杰伦的热门歌曲 handled above; 我想听周杰伦热门歌曲 here.
	if maybeArtist {
		if trimmed := trimVoiceTail(rest); trimmed != rest && trimmed != "" {
			return voiceIntent{Kind: voiceArtistIntent, Artist: trimmed}, true
		}
		return voiceIntent{Kind: voiceSongIntent, Query: rest, Song: rest, MaybeArtist: true}, true
	}
	return voiceIntent{Kind: voiceSongIntent, Query: rest, Song: rest}, true
}

func voiceSongQuery(request voiceRequest) (string, bool) {
	intent, ok := parseVoiceIntent(request)
	if !ok {
		return "", false
	}
	if intent.Kind == voiceArtistIntent {
		return intent.Artist, true
	}
	return intent.Query, true
}

func songTitleKey(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	for _, suffix := range []string{" (试听版)", "(试听版)", "（试听版）", " (live)", "(live)", "（live）"} {
		value = strings.TrimSuffix(value, suffix)
	}
	return strings.Join(strings.FieldsFunc(value, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsPunct(r) || unicode.IsSymbol(r) }), "")
}

func (a *app) findSong(ctx context.Context, query string, preferFull bool) (songEntry, error) {
	wanted := songTitleKey(query)
	var first *songEntry
	for _, source := range lxFallbackSources {
		list, err := a.lxClient().search(ctx, query, source, 20)
		if err != nil {
			continue
		}
		for _, raw := range list {
			song, ok := decodeSong(source, raw)
			if !ok {
				continue
			}
			entry := songEntry{song: song, raw: raw, duration: intervalMillis(song.Interval)}
			if wanted != "" && songTitleKey(song.Name) != wanted && !strings.Contains(songTitleKey(query), songTitleKey(song.Name)) {
				continue
			}
			if first == nil {
				copy := entry
				first = &copy
			}
			if !preferFull || entry.duration >= 90_000 {
				return entry, nil
			}
		}
	}
	if first != nil {
		return *first, nil
	}
	return songEntry{}, errors.New("没有找到匹配的歌曲")
}

func (a *app) resolveBestSong(ctx context.Context, query string) (songEntry, string, error) {
	entry, err := a.findSong(ctx, query, true)
	if err != nil {
		return songEntry{}, "", err
	}
	if entry.duration >= 90_000 {
		address, err := a.lxClient().resolve(ctx, entry.raw, "320k")
		if err == nil {
			return entry, address, nil
		}
	}
	for _, source := range lxFallbackSources {
		list, searchErr := a.lxClient().search(ctx, query, source, 20)
		if searchErr != nil {
			continue
		}
		for _, raw := range list {
			song, ok := decodeSong(source, raw)
			if !ok || songTitleKey(song.Name) != songTitleKey(entry.song.Name) || song.ID == entry.song.ID {
				continue
			}
			duration := intervalMillis(song.Interval)
			if duration > 0 && duration < 90_000 {
				continue
			}
			address, resolveErr := a.lxClient().resolve(ctx, raw, "320k")
			if resolveErr == nil {
				return songEntry{song: song, raw: raw, duration: duration}, address, nil
			}
		}
	}
	address, err := a.lxClient().resolve(ctx, entry.raw, "320k")
	return entry, address, err
}

// singerMatches compares a spoken/reported singer with a search result
// singer, tolerating duet separators and featuring suffixes.
func singerMatches(want, got string) bool {
	wantKey, gotKey := songTitleKey(want), songTitleKey(got)
	if wantKey == "" || gotKey == "" {
		return wantKey == ""
	}
	if wantKey == gotKey || strings.Contains(gotKey, wantKey) || strings.Contains(wantKey, gotKey) {
		return true
	}
	for _, part := range strings.FieldsFunc(got, func(r rune) bool {
		return strings.ContainsRune("、/&，,;；", r)
	}) {
		if songTitleKey(part) == wantKey {
			return true
		}
	}
	return false
}

// resolveNamedSong finds a full-length version whose title (and singer,
// when known) actually match, so trial takeover and 播放<歌手>的<歌名>
// never dispatch a different song that merely shares a search keyword.
func (a *app) resolveNamedSong(ctx context.Context, name, artist string) (songEntry, string, error) {
	query := strings.TrimSpace(name + " " + artist)
	var lastErr error
	for _, source := range lxFallbackSources {
		list, err := a.lxClient().search(ctx, query, source, 20)
		if err != nil {
			lastErr = err
			continue
		}
		for _, raw := range list {
			song, ok := decodeSong(source, raw)
			if !ok || songTitleKey(song.Name) != songTitleKey(name) {
				continue
			}
			if artist != "" && !singerMatches(artist, song.Singer) {
				continue
			}
			duration := intervalMillis(song.Interval)
			if duration > 0 && duration < 90_000 {
				continue
			}
			address, resolveErr := a.lxClient().resolve(ctx, raw, "320k")
			if resolveErr != nil {
				lastErr = resolveErr
				continue
			}
			return songEntry{song: song, raw: raw, duration: duration}, address, nil
		}
	}
	if lastErr != nil {
		return songEntry{}, "", lastErr
	}
	return songEntry{}, "", errors.New("没有找到同名同歌手的完整版")
}

// resumePositionMs is where the full version should continue: the trial
// position when it was observed plus all the time spent resolving and
// dispatching, so a trial heard for 4s + 5s of resolving resumes near 9s
// instead of restarting. Capped before the end of the full song.
func resumePositionMs(trialPosition int64, observedAt, now time.Time, fullDuration int64) int64 {
	if trialPosition < 0 {
		trialPosition = 0
	}
	position := trialPosition
	if now.After(observedAt) {
		position += now.Sub(observedAt).Milliseconds()
	}
	if fullDuration > 10_000 && position > fullDuration-5_000 {
		position = fullDuration - 5_000
	}
	if position < 0 {
		return 0
	}
	return position
}

type trialResume struct {
	position   int64
	observedAt time.Time
}

func cloneBool(value *bool) *bool {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

// voiceWanted reports the takeover preference: no saved choice means on.
func (s *browserSession) voiceWanted() bool {
	return s.voiceDesired == nil || *s.voiceDesired
}

func (s *browserSession) setVoiceDesired(enabled bool) {
	s.voiceDesired = &enabled
	s.syncVoiceState()
}

// syncVoiceState mirrors preference + loop liveness into the account state
// the page renders (checkbox = preference, sidebar = running).
func (s *browserSession) syncVoiceState() {
	s.state.Voice = s.voiceWanted()
	s.state.VoiceRunning = s.voiceCancel != nil
}

// stopVoiceLoop stops the listener without touching the saved preference,
// so internal stops (logout, expiry, device switch) never read as the
// user turning takeover off.
func (s *browserSession) stopVoiceLoop() {
	if s.voiceCancel != nil {
		s.voiceCancel()
		s.voiceCancel = nil
	}
	s.syncVoiceState()
}

// stopVoice is the explicit user off switch.
func (s *browserSession) stopVoice() {
	s.setVoiceDesired(false)
	s.stopVoiceLoop()
	s.state.VoiceMessage = ""
}

// maybeStartVoice auto-starts takeover when it is wanted (default on) and
// a speaker is ready; an explicit off is never overridden.
func (a *app) maybeStartVoice(s *browserSession) {
	if !s.voiceWanted() {
		s.syncVoiceState()
		return
	}
	if s.voiceCancel != nil {
		s.syncVoiceState()
		return
	}
	a.startVoice(s)
}

func (a *app) startVoice(s *browserSession) {
	s.stopVoiceLoop()
	if !s.voiceWanted() {
		s.syncVoiceState()
		return
	}
	if s.auth == nil || s.state.Selected == "" {
		s.state.VoiceMessage = "待音箱"
		s.syncVoiceState()
		return
	}
	hardware := ""
	for _, device := range s.state.Devices {
		if device.ID == s.state.Selected {
			hardware = device.Hardware
			break
		}
	}
	bg := context.Background()
	if u, ok := a.lxIdentityForOwner(s.owner); ok {
		bg = withUser(bg, u)
	}
	ctx, cancel := context.WithCancel(bg)
	s.voiceCancel = cancel
	s.syncVoiceState()
	s.state.VoiceMessage = "运行中"
	go a.voiceLoop(ctx, s, s.auth, s.state.Selected, hardware)
}

func (a *app) dispatchVoiceSong(ctx context.Context, s *browserSession, auth *authorization, device string, entry songEntry, address string, resume *trialResume, messagePrefix string) error {
	title := entry.song.Name
	if entry.song.Singer != "" {
		title += " - " + entry.song.Singer
	}
	audioID := "lx" + entry.song.ID
	item := queueItem{QueueID: randomHex(8), AudioID: audioID, Title: title, Name: entry.song.Name, Artist: entry.song.Singer, Album: entry.song.Album, Cover: "/api/mihome/cover?id=" + entry.song.ID, URL: address, Duration: entry.duration}
	s.mu.Lock()
	if ctx.Err() != nil || s.auth != auth || s.state.Selected != device || s.voiceCancel == nil {
		s.mu.Unlock()
		return errors.New("语音接管已停止或音箱已切换")
	}
	err := a.dispatchSpeakerQueueLocked(ctx, s, auth, device, []queueItem{item})
	if err == nil {
		// Trial takeover must not clobber a pending artist/queue list:
		// keep everything after the old current song (deduped by title).
		preserved := []queueItem{item}
		if len(s.speakerQueue) > 1 {
			for _, pending := range s.speakerQueue[s.speakerIndex+1:] {
				if songTitleKey(pending.Name) == songTitleKey(item.Name) {
					continue
				}
				preserved = append(preserved, pending)
			}
		}
		s.speakerQueue = preserved
		s.speakerIndex = 0
		s.speakerAudioID = audioID
		s.speakerDispatchAt = time.Now()
		s.speakerQueueStopped, s.speakerQueueFinished = false, false
		a.startQueueWatcherLocked(s)
		s.state.VoiceMessage = messagePrefix + title
		a.rememberRemote(audioID, title)
		a.rememberRemoteSong(audioID, entry.song.ID)
	}
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if resume != nil {
		// Continue where the trial had reached, including the time spent
		// resolving the full version, instead of restarting. The seek is
		// player_set_positon (Xiaomi spelling) with milliseconds; one
		// retry with a recomputed position, then fall back to playing
		// from the start rather than failing the takeover.
		for attempt, wait := range []time.Duration{800 * time.Millisecond, 1200 * time.Millisecond} {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil
			case <-timer.C:
			}
			target := resumePositionMs(resume.position, resume.observedAt, time.Now(), entry.duration)
			if target <= 1000 {
				return nil
			}
			if seekErr := a.xiaomi.control(ctx, auth, device, "seek", int(target)); seekErr == nil {
				return nil
			} else {
				log.Printf("voice trial seek attempt %d to %dms failed: %v", attempt+1, target, seekErr)
			}
		}
		s.mu.Lock()
		if ctx.Err() == nil && s.auth == auth && s.state.Selected == device && s.voiceCancel != nil {
			s.state.VoiceMessage = messagePrefix + title
		}
		s.mu.Unlock()
	}
	return nil
}

// findArtistHotSongs searches lxserver for a singer and returns hot songs
// in FIFO play order. exactOnly (for 我想听<name>) requires an exact singer
// name match so a song title is never mistaken for a singer queue.
// A platform returning only a song or two must not win: exact matches are
// compared across platforms until one yields a real queue, and a thin
// result is topped up with singer-name song search filtered by artist.
func (a *app) findArtistHotSongs(ctx context.Context, artist string, exactOnly bool) (string, []songEntry, error) {
	var fallback *entityEntry
	var bestName string
	var best []songEntry
	for _, source := range lxFallbackSources {
		list, _, _, err := a.lxClient().searchTypeMeta(ctx, artist, source, "singer", 10, 1)
		if err != nil {
			continue
		}
		for _, raw := range list {
			entry, ok := decodeEntity("singer", source, raw)
			if !ok {
				continue
			}
			if songTitleKey(entry.entity.Name) == songTitleKey(artist) {
				songs, err := a.artistHotSongEntries(ctx, entry)
				if err == nil && len(songs) > len(best) {
					bestName, best = entry.entity.Name, songs
					if len(best) >= 20 {
						return bestName, best, nil
					}
				}
				continue
			}
			if fallback == nil && singerMatches(artist, entry.entity.Name) {
				copy := entry
				fallback = &copy
			}
		}
	}
	if len(best) == 0 && !exactOnly && fallback != nil {
		if songs, err := a.artistHotSongEntries(ctx, *fallback); err == nil {
			bestName, best = fallback.entity.Name, songs
		}
	}
	if len(best) > 0 && len(best) < 10 {
		best = a.topUpArtistSongs(ctx, artist, best)
	}
	if len(best) == 0 {
		return "", nil, errors.New("没有找到歌手「" + artist + "」的热门歌曲")
	}
	return bestName, best, nil
}

// topUpArtistSongs fills a thin hot-song list from singer-name song
// search, keeping only songs actually by this artist, deduped by title.
func (a *app) topUpArtistSongs(ctx context.Context, artist string, entries []songEntry) []songEntry {
	seen := map[string]struct{}{}
	for _, entry := range entries {
		seen[songTitleKey(entry.song.Name)] = struct{}{}
	}
	for _, source := range lxFallbackSources {
		if len(entries) >= 50 {
			break
		}
		list, err := a.lxClient().search(ctx, artist, source, 30)
		if err != nil {
			continue
		}
		for _, raw := range list {
			if len(entries) >= 50 {
				break
			}
			song, ok := decodeSong(source, raw)
			if !ok || !singerMatches(artist, song.Singer) {
				continue
			}
			key := songTitleKey(song.Name)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			entry := songEntry{song: song, raw: raw, duration: intervalMillis(song.Interval), expires: time.Now().Add(songCacheTTL)}
			a.storeSong(entry)
			entries = append(entries, entry)
		}
	}
	return entries
}

func (a *app) artistHotSongEntries(ctx context.Context, singer entityEntry) ([]songEntry, error) {
	list, err := a.lxClient().artistSongs(ctx, singer.rawID, singer.entity.Source)
	if err != nil {
		return nil, err
	}
	seen := map[string]struct{}{}
	var entries []songEntry
	for _, raw := range list {
		if len(entries) >= 50 {
			break
		}
		song, ok := decodeSong(singer.entity.Source, raw)
		if !ok {
			continue
		}
		key := songTitleKey(song.Name)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		entry := songEntry{song: song, raw: raw, duration: intervalMillis(song.Interval), expires: time.Now().Add(songCacheTTL)}
		a.storeSong(entry)
		entries = append(entries, entry)
	}
	if len(entries) == 0 {
		return nil, errors.New("歌手没有可播放的热门歌曲")
	}
	return entries, nil
}

// dispatchVoiceArtistQueue queues the hot songs FIFO immediately
// (metadata only, visible in the playlist at once) and then resolves and
// plays the first playable one. Resolving a single song can take tens of
// seconds on a slow source; the queue must not stay invisible (or be
// replaced by the trial-takeover single) while that happens.
func (a *app) dispatchVoiceArtistQueue(ctx context.Context, s *browserSession, auth *authorization, device, artist string, entries []songEntry) error {
	items := make([]queueItem, 0, len(entries))
	for _, entry := range entries {
		title := entry.song.Name
		if entry.song.Singer != "" {
			title += " - " + entry.song.Singer
		}
		items = append(items, queueItem{QueueID: randomHex(8), AudioID: "lx" + entry.song.ID, Title: title, Name: entry.song.Name, Artist: entry.song.Singer, Album: entry.song.Album, Cover: "/api/mihome/cover?id=" + entry.song.ID, Duration: entry.duration, SongID: entry.song.ID, Raw: entry.raw, Quality: "320k", Status: "pending"})
	}
	s.mu.Lock()
	if ctx.Err() != nil || s.auth != auth || s.state.Selected != device || s.voiceCancel == nil {
		s.mu.Unlock()
		return errors.New("语音接管已停止或音箱已切换")
	}
	s.speakerQueue = items
	s.speakerIndex = 0
	s.speakerQueueStopped, s.speakerQueueFinished = false, false
	s.state.VoiceMessage = "已接管歌手「" + artist + "」热门歌曲，共 " + fmt.Sprint(len(items)) + " 首，正在解析第一首"
	s.mu.Unlock()

	first := -1
	var address string
	var firstDuration int64
	for i, entry := range entries {
		if i >= 8 {
			break
		}
		resolveCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		resolved, duration, err := a.resolveQueueEntry(resolveCtx, entry, "320k")
		cancel()
		if err == nil {
			first, address, firstDuration = i, resolved, duration
			break
		}
		s.updateQueueItem(items[i].QueueID, func(q *queueItem) {
			q.Status = "failed"
			q.ResolveErr = "解析失败，点重试"
		})
	}
	if first < 0 {
		// Keep the pending queue: the watcher retries/skips at track end
		// and the user can tap any item. Never drop back to a single.
		s.mu.Lock()
		if ctx.Err() == nil && s.auth == auth && s.state.Selected == device && s.voiceCancel != nil {
			s.state.VoiceMessage = "已排歌手「" + artist + "」热门歌曲共 " + fmt.Sprint(len(items)) + " 首，前几首解析较慢，稍后自动播放"
			a.startQueueWatcherLocked(s)
		}
		s.mu.Unlock()
		return nil
	}
	ordered := append([]queueItem{items[first]}, append(append([]queueItem{}, items[:first]...), items[first+1:]...)...)
	ordered[0].URL = address
	ordered[0].Duration = firstDuration
	ordered[0].Status = "ready"
	ordered[0].ResolveErr = ""
	s.mu.Lock()
	if ctx.Err() != nil || s.auth != auth || s.state.Selected != device || s.voiceCancel == nil {
		s.mu.Unlock()
		return errors.New("语音接管已停止或音箱已切换")
	}
	err := a.dispatchSpeakerQueueLocked(ctx, s, auth, device, ordered[:1])
	if err == nil {
		s.speakerQueue = ordered
		s.speakerIndex = 0
		s.speakerAudioID = ordered[0].AudioID
		s.speakerDispatchAt = time.Now()
		s.speakerQueueStopped, s.speakerQueueFinished = false, false
		a.startQueueWatcherLocked(s)
		s.state.VoiceMessage = "已接管歌手「" + artist + "」热门歌曲，共 " + fmt.Sprint(len(ordered)) + " 首，第一首：" + ordered[0].Title
		a.rememberRemote(ordered[0].AudioID, ordered[0].Title)
		a.rememberRemoteSong(ordered[0].AudioID, entries[first].song.ID)
	}
	s.mu.Unlock()
	if err != nil {
		return err
	}
	for i := 1; i < len(ordered) && i <= 5; i++ {
		a.resolveQueueItemBackground(s, ordered[i])
	}
	return nil
}

// handleVoiceIntent executes one parsed spoken request.
func (a *app) handleVoiceIntent(ctx context.Context, s *browserSession, auth *authorization, device string, intent voiceIntent) {
	fail := func(message string) {
		s.mu.Lock()
		if ctx.Err() == nil && s.auth == auth && s.state.Selected == device {
			s.state.VoiceMessage = message
		}
		s.mu.Unlock()
	}
	if intent.Kind == voiceControlIntent {
		a.handleVoiceQueueControl(ctx, s, auth, device, intent.Control)
		return
	}
	if intent.Kind == voiceArtistIntent || intent.MaybeArtist {
		candidate := intent.Artist
		if intent.MaybeArtist {
			candidate = intent.Query
		}
		artist, songs, err := a.findArtistHotSongs(ctx, candidate, intent.MaybeArtist)
		if err == nil {
			if dispatchErr := a.dispatchVoiceArtistQueue(ctx, s, auth, device, artist, songs); dispatchErr != nil {
				fail("推送歌手热门歌曲失败：" + dispatchErr.Error())
			}
			return
		}
		if intent.Kind == voiceArtistIntent {
			fail("点歌失败：" + err.Error())
			return
		}
		// 我想听<name> with no exact singer: fall through to song search.
	}
	var entry songEntry
	var address string
	var err error
	if intent.Artist != "" && intent.Song != "" {
		entry, address, err = a.resolveNamedSong(ctx, intent.Song, intent.Artist)
		if err != nil {
			entry, address, err = a.resolveBestSong(ctx, intent.Query)
		}
	} else {
		entry, address, err = a.resolveBestSong(ctx, intent.Query)
	}
	if err != nil {
		fail("点歌失败：" + err.Error())
		return
	}
	if err := a.dispatchVoiceSong(ctx, s, auth, device, entry, address, nil, "已接管："); err != nil {
		fail("推送失败：" + err.Error())
		log.Printf("voice playback failed: %v", err)
	}
}

// handleVoiceQueueControl advances the server-owned playlist for explicit
// voice next/previous commands. Only the selected queue item is dispatched,
// so the speaker's single-loop setting cannot trap a voice next command on the
// same song.
func (a *app) handleVoiceQueueControl(ctx context.Context, s *browserSession, auth *authorization, device, action string) {
	direction := 1
	if action == "prev" {
		direction = -1
	} else if action != "next" {
		return
	}
	s.mu.Lock()
	if ctx.Err() != nil || s.auth != auth || s.state.Selected != device || s.voiceCancel == nil {
		s.mu.Unlock()
		return
	}
	if len(s.speakerQueue) == 0 {
		s.state.VoiceMessage = "队列里还没有待播歌曲"
		s.mu.Unlock()
		return
	}
	loopType := s.desiredLoopTypeLocked()
	target := manualQueueTarget(s.speakerIndex, len(s.speakerQueue), loopType, direction, func(n int) int {
		return int(time.Now().UnixNano() % int64(n))
	})
	if target < 0 {
		if direction > 0 {
			s.state.VoiceMessage = "队列里没有下一首"
		} else {
			s.state.VoiceMessage = "已经是队列第一首"
		}
		s.mu.Unlock()
		return
	}
	if s.speakerQueue[target].QueueID == "" {
		s.speakerQueue[target].QueueID = randomHex(8)
	}
	queueID := s.speakerQueue[target].QueueID
	s.mu.Unlock()

	if !a.advanceSpeakerQueue(ctx, s, auth, device, target, loopType) {
		return
	}
	s.mu.Lock()
	if ctx.Err() == nil && s.auth == auth && s.state.Selected == device && target < len(s.speakerQueue) &&
		s.speakerQueue[target].QueueID == queueID && s.speakerIndex == target {
		if direction > 0 {
			s.state.VoiceMessage = "已切换到下一首：" + s.speakerQueue[target].Name
		} else {
			s.state.VoiceMessage = "已切换到上一首：" + s.speakerQueue[target].Name
		}
	}
	s.mu.Unlock()
}

// checkTrialTakeover is independent of conversation history: if the speaker
// is playing the official ~60s trial, resolve the full version via lxserver
// and dispatch it. Anti-fighting: own lx audio is skipped, each trial
// audio/title is attempted once per 10 minutes, paused trials are left alone.
func (a *app) checkTrialTakeover(ctx context.Context, s *browserSession, auth *authorization, device string, attempted map[string]time.Time) {
	status, err := a.xiaomi.playbackStatus(ctx, auth, device)
	observedAt := time.Now()
	if err != nil || !isTrialPlayback(status) {
		return
	}
	if strings.HasPrefix(status.AudioID, "lx") {
		return
	}
	s.mu.Lock()
	own := status.AudioID != "" && status.AudioID == s.speakerAudioID
	s.mu.Unlock()
	if own {
		return
	}
	_ = a.populatePlaybackTitle(ctx, status, auth, device)
	name, artist := strings.TrimSpace(status.Name), strings.TrimSpace(status.Artist)
	if name == "" && status.Title != "" {
		name, artist = splitQueueTitle(status.Title)
	}
	if name == "" {
		s.mu.Lock()
		if ctx.Err() == nil && s.auth == auth && s.state.Selected == device {
			s.state.VoiceMessage = "检测到试听版，等待歌名"
		}
		s.mu.Unlock()
		return
	}
	key := status.AudioID + "|" + songTitleKey(name) + "|" + songTitleKey(artist)
	if last, ok := attempted[key]; ok && time.Since(last) < 10*time.Minute {
		return
	}
	attempted[key] = time.Now()
	s.mu.Lock()
	if ctx.Err() == nil && s.auth == auth && s.state.Selected == device {
		s.state.VoiceMessage = "检测到试听版，正在切换完整版：" + name
	}
	s.mu.Unlock()
	// Only a full version with the same title (and singer, when reported)
	// may replace the trial; a keyword lookalike must not hijack playback.
	entry, address, err := a.resolveNamedSong(ctx, name, artist)
	if err != nil || (entry.duration > 0 && entry.duration < 90_000) {
		s.mu.Lock()
		if ctx.Err() == nil && s.auth == auth && s.state.Selected == device {
			if err != nil {
				s.state.VoiceMessage = "试听版接管失败：" + err.Error()
			} else {
				s.state.VoiceMessage = "试听版接管失败：洛雪只找到试听长度版本"
			}
		}
		s.mu.Unlock()
		return
	}
	// Re-read the speaker: if the user paused or changed song while we
	// resolved, leave their playback alone. Otherwise the fresh position
	// is the resume point.
	resume := &trialResume{position: status.Position, observedAt: observedAt}
	if fresh, freshErr := a.xiaomi.playbackStatus(ctx, auth, device); freshErr == nil {
		if fresh.Status != 1 || (fresh.AudioID != "" && status.AudioID != "" && fresh.AudioID != status.AudioID) {
			return
		}
		if isTrialPlayback(fresh) {
			resume = &trialResume{position: fresh.Position, observedAt: time.Now()}
		}
	}
	if err := a.dispatchVoiceSong(ctx, s, auth, device, entry, address, resume, "已接管试听版，完整版续播："); err != nil {
		s.mu.Lock()
		if ctx.Err() == nil && s.auth == auth && s.state.Selected == device {
			s.state.VoiceMessage = "试听版推送失败：" + err.Error()
		}
		s.mu.Unlock()
		log.Printf("voice trial takeover failed: %v", err)
	}
}

func (a *app) voiceLoop(ctx context.Context, s *browserSession, auth *authorization, device, hardware string) {
	seen := map[string]struct{}{}
	attemptedTrials := map[string]time.Time{}
	initialized := false
	failures := 0
	for {
		timer := time.NewTimer(3 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		a.checkTrialTakeover(ctx, s, auth, device, attemptedTrials)
		requests, err := a.xiaomi.voiceRequests(ctx, auth, device, hardware)
		if err != nil {
			if errors.Is(err, errExpired) {
				s.mu.Lock()
				if ctx.Err() != nil || s.auth != auth || s.state.Selected != device || s.voiceCancel == nil {
					s.mu.Unlock()
					return
				}
				kept, _ := a.refreshAuth(ctx, s)
				if kept {
					s.state.VoiceMessage = "运行中"
					s.mu.Unlock()
					continue
				}
				s.stopVoiceLoop()
				s.state.VoiceMessage = "登录已失效，语音接管已停止"
				s.mu.Unlock()
				return
			}
			failures++
			s.mu.Lock()
			if ctx.Err() == nil && s.auth == auth && s.state.Selected == device && !strings.HasPrefix(s.state.VoiceMessage, "已接管") {
				if failures >= 3 {
					if errors.Is(err, errProvider) {
						s.state.VoiceMessage = "小米服务暂时不可用，语音接管自动重试中"
					} else {
						s.state.VoiceMessage = "读取语音记录失败：" + err.Error()
					}
				} else if !initialized {
					s.state.VoiceMessage = "运行中"
				}
			}
			s.mu.Unlock()
			continue
		}
		failures = 0
		current := map[string]struct{}{}
		var pending []voiceIntent
		for _, request := range requests {
			key := fmt.Sprintf("%s:%d:%s", request.ID, request.Timestamp, request.Query)
			current[key] = struct{}{}
			if _, exists := seen[key]; exists {
				continue
			}
			if intent, ok := parseVoiceRequest(request); ok {
				pending = append(pending, intent)
			}
		}
		if !initialized {
			initialized = true
			seen = current
			continue
		}
		if len(pending) == 0 {
			seen = current
			continue
		}
		// nlp_result_get normally returns newest first; execute only the newest music command.
		if !s.mu.TryLock() {
			// Do not consume a new request while the queue/session is busy.
			// The next poll can retry it after the lock becomes available.
			continue
		}
		if ctx.Err() != nil || s.auth != auth || s.state.Selected != device || s.voiceCancel == nil {
			s.mu.Unlock()
			return
		}
		seen = current
		intent := pending[0]
		if intent.Kind == voiceControlIntent {
			if intent.Control == "prev" {
				s.state.VoiceMessage = "正在切换到上一曲"
			} else {
				s.state.VoiceMessage = "正在切换到下一曲"
			}
		} else if intent.Kind == voiceArtistIntent {
			s.state.VoiceMessage = "正在搜索歌手热门歌曲：" + intent.Artist
		} else {
			s.state.VoiceMessage = "正在搜索：" + intent.Query
		}
		s.mu.Unlock()
		a.handleVoiceIntent(ctx, s, auth, device, intent)
	}
}
