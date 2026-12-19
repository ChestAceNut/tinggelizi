package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	maxSearchLimit = 50
	songCacheTTL   = 30 * time.Minute
	songCacheCap   = 2000
	maxScriptBytes = 512 << 10
)

type songEntry struct {
	song     lxSong
	raw      json.RawMessage
	duration int64
	expires  time.Time
}

func lxFailure(w http.ResponseWriter, err error) {
	var request *lxRequestError
	if errors.As(err, &request) {
		status := http.StatusBadGateway
		switch request.Status {
		case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
			status = request.Status
		}
		rejected(w, status, request.Message)
		return
	}
	rejected(w, http.StatusBadGateway, "洛雪服务不可用。")
}

func (a *app) lxClient() *lxClient {
	a.lxMu.RLock()
	defer a.lxMu.RUnlock()
	return a.lx
}

// lxEndpoint reads or replaces the lxserver address at runtime. The address is
// not a secret, so the page may display it; credentials stay in the password
// header and are never stored here.
func (a *app) lxEndpoint(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if action == "status" {
			client := a.lxClient()
			status, err := client.probe(r.Context())
			writeJSON(w, http.StatusOK, map[string]any{
				"connected": err == nil && status != 0,
				"address":   client.base.String(),
				"status":    status,
			})
			return
		}
		if action == "address" {
			a.lxMu.RLock()
			saved := a.lxSaved
			a.lxMu.RUnlock()
			writeJSON(w, http.StatusOK, map[string]any{"address": a.lxClient().base.String(), "saved": saved})
			return
		}
		if _, ok := a.requireAdmin(w, r); !ok {
			return
		}
		var input struct {
			Address string `json:"address"`
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		decoder.DisallowUnknownFields()
		if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
			rejected(w, http.StatusBadRequest, "地址参数无效。")
			return
		}
		address := strings.TrimSpace(input.Address)
		if len(address) > 2048 {
			rejected(w, http.StatusBadRequest, "地址太长。")
			return
		}
		client, err := newLXClient(address)
		if err != nil {
			rejected(w, http.StatusBadRequest, "地址无效。")
			return
		}
		if err := a.saveLXAddress(client.base.String()); err != nil {
			log.Printf("洛雪地址保存失败: %v", err)
			rejected(w, http.StatusInternalServerError, "地址保存失败。")
			return
		}
		a.lxMu.Lock()
		a.lx = client
		a.lxSaved = true
		a.lxConfiguredFlag = true
		a.lxProbeAt = time.Time{}
		a.lxMu.Unlock()
		if c, err := r.Cookie(userCookie); err == nil {
			if u, ok := a.currentUser(r); ok {
				a.revokeOtherUserSessions(c.Value, u)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "address": client.base.String()})
	}
}

func sourceFailure(w http.ResponseWriter, err error) {
	var request *lxRequestError
	if errors.As(err, &request) && (request.Status == http.StatusUnauthorized || request.Status == http.StatusForbidden) {
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "管理员密码错误。", "needsAdminPassword": true})
		return
	}
	lxFailure(w, err)
}

// verifySourceAdmin requires the Luoxue admin password (any logged-in
// account may supply it; no admin role login needed) and proves it
// against lxserver before source upload/toggle.
func (a *app) verifySourceAdmin(w http.ResponseWriter, r *http.Request) (string, bool) {
	password := strings.TrimSpace(r.Header.Get("X-LX-Password"))
	if password == "" {
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "请先填写管理员密码。", "needsAdminPassword": true})
		return "", false
	}
	_, valid, err := validateLXLogin(r.Context(), a.lxClient(), "admin", password)
	if err != nil {
		rejected(w, http.StatusBadGateway, "无法连接洛雪服务。")
		return "", false
	}
	if !valid {
		writeJSON(w, http.StatusForbidden, map[string]any{"message": "管理员密码错误。", "needsAdminPassword": true})
		return "", false
	}
	a.rememberAdminPassword(password)
	return password, true
}

func (a *app) lxPassword(r *http.Request) string {
	if value := strings.TrimSpace(r.Header.Get("X-LX-Password")); value != "" {
		return value
	}
	return a.lxAdminPassword()
}

func (a *app) storeSong(entry songEntry) {
	a.songMu.Lock()
	defer a.songMu.Unlock()
	if a.songs == nil || len(a.songs) >= songCacheCap {
		a.songs = map[string]songEntry{}
	}
	a.songs[entry.song.ID] = entry
}

func (a *app) takeSong(id string) (songEntry, bool) {
	a.songMu.Lock()
	defer a.songMu.Unlock()
	entry, ok := a.songs[id]
	if !ok || time.Now().After(entry.expires) {
		return songEntry{}, false
	}
	return entry, true
}

func (a *app) rememberRemote(audioID, title string) {
	a.remoteMu.Lock()
	defer a.remoteMu.Unlock()
	if a.remoteTitles == nil || len(a.remoteTitles) >= 200 {
		a.remoteTitles = map[string]string{}
	}
	a.remoteTitles[audioID] = title
}

func (a *app) remoteTitle(audioID string) string {
	a.remoteMu.Lock()
	defer a.remoteMu.Unlock()
	return a.remoteTitles[audioID]
}

func (a *app) beginRemoteTitleRequest(audioID string) bool {
	a.remoteMu.Lock()
	defer a.remoteMu.Unlock()
	if last, ok := a.remoteRequests[audioID]; ok && time.Since(last) < 30*time.Second {
		return false
	}
	if a.remoteRequests == nil {
		a.remoteRequests = map[string]time.Time{}
	}
	if len(a.remoteRequests) >= 200 {
		a.remoteRequests = map[string]time.Time{}
	}
	a.remoteRequests[audioID] = time.Now()
	return true
}

func (a *app) rememberRemoteInfo(item audioInfo) {
	id := item.audioID()
	if id == "" {
		return
	}
	a.remoteMu.Lock()
	defer a.remoteMu.Unlock()
	if a.remoteInfo == nil || len(a.remoteInfo) >= 200 {
		a.remoteInfo = map[string]audioInfo{}
	}
	a.remoteInfo[id] = item
}

func (a *app) cachedRemoteInfo(audioID string) (audioInfo, bool) {
	a.remoteMu.Lock()
	defer a.remoteMu.Unlock()
	item, ok := a.remoteInfo[audioID]
	return item, ok
}

func applyRemoteInfo(status *playback, item audioInfo) {
	status.Name = strings.TrimSpace(item.Name)
	status.Artist = strings.TrimSpace(item.ArtistName)
	status.Album = strings.TrimSpace(item.AlbumName)
	status.Title = status.Name
	if status.Artist != "" {
		status.Title += " - " + status.Artist
	}
	if item.coverURL() != "" {
		status.Cover = "/api/mihome/cover?audioId=" + url.QueryEscape(item.audioID())
	}
}

func (a *app) populatePlaybackTitle(ctx context.Context, status *playback, auth *authorization, device string) error {
	if status == nil || status.AudioID == "" {
		return nil
	}
	a.remoteMu.Lock()
	lyricID := a.remoteSongs[status.AudioID]
	a.remoteMu.Unlock()
	status.LyricID = lyricID
	if item, ok := a.cachedRemoteInfo(status.AudioID); ok {
		applyRemoteInfo(status, item)
		return nil
	}
	if a.media != nil {
		if title := a.media.title(status.AudioID); title != "" {
			status.Title = title
			status.Name = title
			return nil
		}
	}
	if title := a.remoteTitle(status.AudioID); title != "" {
		status.Title = title
		status.Name = title
		return nil
	}
	if !a.beginRemoteTitleRequest(status.AudioID) {
		return nil
	}
	// Keep the metadata request independent from playback-state refreshes. The
	// native play_song_detail fields above remain visible when this enrichment
	// fails or the upstream content service is unavailable.
	detailCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	nativeName, nativeArtist, nativeAlbum, nativeCover := status.Name, status.Artist, status.Album, status.Cover
	item, err := a.xiaomi.songInfo(detailCtx, auth, device, status.AudioID)
	if err != nil {
		// Do not leave a missing title stuck behind the old 30-second failure window.
		a.remoteMu.Lock()
		delete(a.remoteRequests, status.AudioID)
		a.remoteMu.Unlock()
		if errors.Is(err, errExpired) {
			return err
		}
		status.Name, status.Artist, status.Album, status.Cover = nativeName, nativeArtist, nativeAlbum, nativeCover
		log.Printf("mihome audio_info failed: %v", err)
		return nil
	}
	if item.audioID() == "" {
		item.ID = json.RawMessage(strconv.Quote(status.AudioID))
	}
	if item.Name == "" {
		item.Name = nativeName
	}
	if item.ArtistName == "" {
		item.ArtistName = nativeArtist
	}
	if item.AlbumName == "" {
		item.AlbumName = nativeAlbum
	}
	if item.coverURL() == "" {
		item.Cover = nativeCover
	}
	if item.Name != "" {
		a.rememberRemoteInfo(item)
		applyRemoteInfo(status, item)
	}
	return nil
}

func (a *app) searchSongs(w http.ResponseWriter, r *http.Request) {
	u, _ := a.currentUser(r)
	if !a.rateAllowed("search|"+u.Name+"|"+clientIP(r), 300) {
		rejected(w, http.StatusTooManyRequests, "搜索太频繁，请稍后再试。")
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if query == "" || len(query) > 120 {
		rejected(w, http.StatusBadRequest, "请输入 1 到 120 个字符的搜索词。")
		return
	}
	source := r.URL.Query().Get("source")
	if _, ok := lxSources[source]; !ok {
		source = "kw"
	}
	limit := 20
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if value, err := parsePositiveInt(raw); err == nil {
			limit = value
		}
	}
	if limit < 1 {
		limit = 1
	}
	if limit > maxSearchLimit {
		limit = maxSearchLimit
	}
	page := 1
	if raw := r.URL.Query().Get("page"); raw != "" {
		if value, err := parsePositiveInt(raw); err == nil {
			page = value
		}
	}
	if page > 10000 {
		page = 10000
	}
	list, total, hasMore, err := a.lxClient().searchTypeMeta(r.Context(), query, source, "song", limit, page)
	if err != nil {
		lxFailure(w, err)
		return
	}
	songs := a.storeSongs(source, list, 0)
	allPage := 0
	if total > 0 && limit > 0 {
		allPage = (total + limit - 1) / limit
	}
	if allPage > 0 {
		hasMore = page < allPage
	}
	writeJSON(w, http.StatusOK, map[string]any{"songs": songs, "source": source, "page": page, "limit": limit, "hasMore": hasMore, "total": total, "allPage": allPage})
}

func parsePositiveInt(raw string) (int, error) {
	value := 0
	for _, c := range raw {
		if c < '0' || c > '9' || value > 1<<20 {
			return 0, errors.New("not a number")
		}
		value = value*10 + int(c-'0')
	}
	if value == 0 {
		return 0, errors.New("not a positive number")
	}
	return value, nil
}

func queueItemForEntry(entry songEntry, quality string) queueItem {
	title := entry.song.Name
	if strings.TrimSpace(entry.song.Singer) != "" {
		title += " - " + entry.song.Singer
	}
	return queueItem{
		QueueID: randomHex(8), AudioID: "lx" + entry.song.ID, Title: title,
		Name: entry.song.Name, Artist: entry.song.Singer, Album: entry.song.Album,
		Cover: "/api/mihome/cover?id=" + entry.song.ID, Duration: entry.duration,
		SongID: entry.song.ID, Raw: entry.raw, Quality: quality, Status: "pending",
	}
}

// playSpeakerAll enqueues the whole list in one request, in FIFO order,
// before resolving anything. Only the first playable song is resolved and
// dispatched now; the rest stay pending and resolve on advance, so a
// 332-song artist push is one request instead of 332 sequential ones
// (the second of which used to collide with a status poll's lock and
// abort the batch with 409 after a single song).
func (a *app) playSpeakerAll(w http.ResponseWriter, r *http.Request, user userIdentity, ids []string, quality, deviceID string) {
	if len(ids) == 0 || len(ids) > 1000 {
		rejected(w, http.StatusBadRequest, "歌曲列表无效。")
		return
	}
	entries := make([]songEntry, 0, len(ids))
	missing := 0
	for _, id := range ids {
		if entry, ok := a.takeSong(id); ok {
			entries = append(entries, entry)
		} else {
			missing++
		}
	}
	if len(entries) == 0 {
		rejected(w, http.StatusNotFound, "搜索结果已过期，请重新搜索。")
		return
	}
	s := a.targetSession(r.Context(), user, deviceID)
	s.mu.Lock()
	if s.state.Selected != deviceID {
		s.selectSpeaker(deviceID)
	}
	auth, device := s.auth, s.state.Selected
	if auth == nil {
		s.mu.Unlock()
		rejected(w, http.StatusUnauthorized, "请先登录米家。")
		return
	}
	// Replace the queue atomically: stop the old watcher so it cannot
	// advance into the new list, fence in-flight single-song pushes,
	// and publish every song as pending before any resolution starts.
	s.stopQueueWatcher()
	s.selectionGeneration++
	generation := s.selectionGeneration
	items := make([]queueItem, len(entries))
	for i, entry := range entries {
		items[i] = queueItemForEntry(entry, quality)
	}
	s.speakerQueue = items
	s.speakerIndex = 0
	s.speakerAudioID = ""
	s.speakerDispatchAt = time.Time{}
	s.speakerQueueStopped, s.speakerQueueFinished = false, false
	s.queueMessage = "已加入 " + strconv.Itoa(len(items)) + " 首，正在解析第一首"
	s.mu.Unlock()

	failed := missing
	dispatchAttempts := 0
	for index, entry := range entries {
		address, duration, err := a.resolveQueueEntry(r.Context(), entry, quality)
		if err != nil {
			failed++
			s.updateQueueItem(items[index].QueueID, func(q *queueItem) {
				q.Status = "failed"
				q.ResolveErr = "解析失败，点重试"
			})
			continue
		}
		item := items[index]
		item.URL, item.Duration, item.Status = address, duration, "ready"
		s.mu.Lock()
		if s.auth != auth || s.state.Selected != device || s.selectionGeneration != generation ||
			index >= len(s.speakerQueue) || s.speakerQueue[index].QueueID != item.QueueID {
			s.mu.Unlock()
			rejected(w, http.StatusConflict, "音箱选择已变化，请重试。")
			return
		}
		s.speakerQueue[index].URL = address
		s.speakerQueue[index].Duration = duration
		s.speakerQueue[index].Status = "ready"
		s.speakerQueue[index].ResolveErr = ""
		dispatchAttempts++
		err = a.dispatchSpeakerQueueLocked(r.Context(), s, auth, device, []queueItem{item})
		if err == nil {
			s.speakerIndex = index
			s.speakerAudioID = item.AudioID
			s.speakerDispatchAt = time.Now()
			s.speakerQueueStopped, s.speakerQueueFinished = false, false
			s.queueMessage = "已推送 " + strconv.Itoa(len(items)) + " 首到小爱"
			a.startQueueWatcherLocked(s)
			a.rememberRemote(item.AudioID, item.Title)
			a.rememberRemoteSong(item.AudioID, item.SongID)
			payload := s.speakerQueuePayload()
			s.mu.Unlock()
			payload["ok"] = true
			payload["target"] = "speaker-all"
			payload["title"] = item.Title
			payload["name"] = item.Name
			payload["singer"] = item.Artist
			payload["lyricId"] = item.SongID
			payload["queued"] = len(items) - index - 1
			payload["failed"] = failed
			writeJSON(w, http.StatusOK, payload)
			return
		}
		if errors.Is(err, errExpired) {
			if s.auth == auth && a.expireSession(r.Context(), s) {
				s.mu.Unlock()
				rejected(w, http.StatusServiceUnavailable, retryAfterRefresh)
			} else {
				s.mu.Unlock()
				rejected(w, http.StatusUnauthorized, expiredMessage)
			}
			return
		}
		s.speakerQueue[index].Status = "failed"
		s.speakerQueue[index].ResolveErr = "推送失败，点重试"
		s.mu.Unlock()
		failed++
		if dispatchAttempts >= 3 {
			break
		}
	}
	// Nothing dispatched, but the full queue is retained so the user can
	// retry any song from the playlist instead of losing the batch.
	s.mu.Lock()
	if s.selectionGeneration == generation {
		s.speakerQueueStopped = true
		s.queueMessage = "已加入 " + strconv.Itoa(len(items)) + " 首，前面的歌曲解析/推送失败，可在播放列表点重试"
	}
	payload := s.speakerQueuePayload()
	s.mu.Unlock()
	payload["ok"] = false
	payload["target"] = "speaker-all"
	payload["queued"] = len(items)
	payload["failed"] = failed
	payload["message"] = "已加入 " + strconv.Itoa(len(items)) + " 首，但前面的歌曲解析/推送失败，可在播放列表点重试。"
	writeJSON(w, http.StatusOK, payload)
}

func (a *app) playSong(w http.ResponseWriter, r *http.Request) {
	user, ok := a.requireUser(w, r)
	if !ok {
		return
	}
	var input struct {
		ID       string   `json:"id"`
		IDs      []string `json:"ids,omitempty"`
		Target   string   `json:"target"`
		Quality  string   `json:"quality"`
		DeviceID string   `json:"deviceId,omitempty"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
		rejected(w, http.StatusBadRequest, "歌曲参数无效。")
		return
	}
	if input.Target == "" {
		input.Target = "local"
	}
	if input.Target != "local" && input.Target != "speaker" && input.Target != "speaker-next" && input.Target != "speaker-append" && input.Target != "speaker-all" {
		rejected(w, http.StatusBadRequest, "播放目标只能是本机、音箱或音箱下一首。")
		return
	}
	if input.Quality == "" {
		input.Quality = "320k"
	}
	if !lxQualities[input.Quality] {
		rejected(w, http.StatusBadRequest, "不支持这个音质。")
		return
	}
	if input.Target != "local" {
		// Shared users may not have their own MiHome login; an empty
		// deviceId means their server-side selected (shared) speaker.
		if input.DeviceID == "" {
			input.DeviceID = a.effectiveSelectedDevice(r.Context(), user)
		}
		if input.DeviceID == "" {
			rejected(w, http.StatusConflict, "请先选择音箱。")
			return
		}
		if !a.canAccess(user, input.DeviceID) {
			rejected(w, http.StatusForbidden, "音箱未共享给你。")
			return
		}
	}
	if input.Target == "speaker-all" {
		a.playSpeakerAll(w, r, user, input.IDs, input.Quality, input.DeviceID)
		return
	}
	entry, ok := a.takeSong(input.ID)
	if !ok {
		rejected(w, http.StatusNotFound, "搜索结果已过期，请重新搜索。")
		return
	}
	title := entry.song.Name
	if strings.TrimSpace(entry.song.Singer) != "" {
		title += " - " + entry.song.Singer
	}
	if input.Target == "local" {
		address, duration, err := a.resolveQueueEntry(r.Context(), entry, input.Quality)
		if err != nil {
			lxFailure(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "target": "local", "url": address, "title": title,
			"singer": entry.song.Singer, "quality": input.Quality, "durationMs": duration, "lyricId": entry.song.ID, "album": entry.song.Album,
		})
		return
	}

	s := a.targetSession(r.Context(), user, input.DeviceID)
	// Wait for an in-flight status poll instead of failing with 409:
	// polls hold s.mu across Xiaomi HTTP calls, and a push landing in
	// that window is normal, not a conflict.
	s.mu.Lock()
	if s.state.Selected != input.DeviceID {
		// canAccess + binding already authorize this device; the owner
		// session's device list may be stale/empty after a restart.
		s.selectSpeaker(input.DeviceID)
	}
	auth := s.auth
	device := s.state.Selected
	selection := s.selectionGeneration
	s.mu.Unlock()
	if auth == nil {
		rejected(w, http.StatusUnauthorized, "请先登录米家。")
		return
	}
	if device == "" {
		rejected(w, http.StatusConflict, "请先选择音箱。")
		return
	}
	if input.DeviceID == "" || input.DeviceID != device {
		rejected(w, http.StatusConflict, "音箱选择已变化，请刷新后重试。")
		return
	}
	audioID := "lx" + entry.song.ID
	item := queueItem{QueueID: randomHex(8), AudioID: audioID, Title: title, Name: entry.song.Name, Artist: entry.song.Singer, Album: entry.song.Album, Cover: "/api/mihome/cover?id=" + entry.song.ID, Duration: entry.duration, SongID: entry.song.ID, Raw: entry.raw, Quality: input.Quality, Status: "pending"}
	if input.Target == "speaker-next" || input.Target == "speaker-append" {
		// Enqueue metadata immediately; resolving the stream URL through
		// lxserver is slow (search + source), so it runs in the background
		// and the playlist shows 待解析/解析中/就绪/失败 per item.
		s.mu.Lock()
		if s.auth != auth || s.state.Selected != device || s.selectionGeneration != selection {
			s.mu.Unlock()
			rejected(w, http.StatusConflict, "音箱选择已变化，请重试。")
			return
		}
		// Both 下一曲 (speaker-next) and whole-list push (speaker-append)
		// enqueue FIFO at the tail: first added plays first.
		s.enqueuePendingLocked(item)
		pending := 0
		for index := range s.speakerQueue {
			if s.speakerIndex < 0 || index > s.speakerIndex {
				pending++
			}
		}
		a.startQueueWatcherLocked(s)
		payload := s.speakerQueuePayload()
		s.mu.Unlock()
		a.resolveQueueItemBackground(s, item)
		payload["ok"] = true
		payload["target"] = input.Target
		payload["title"] = title
		payload["name"] = entry.song.Name
		payload["singer"] = entry.song.Singer
		payload["queued"] = pending
		writeJSON(w, http.StatusOK, payload)
		return
	}
	address, duration, err := a.resolveQueueEntry(r.Context(), entry, input.Quality)
	if err != nil {
		lxFailure(w, err)
		return
	}
	item.URL = address
	item.Duration = duration
	item.Status = "ready"
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.auth != auth || s.state.Selected != device || s.selectionGeneration != selection {
		rejected(w, http.StatusConflict, "音箱选择已变化，请重试。")
		return
	}
	err = a.dispatchSpeakerQueueLocked(r.Context(), s, auth, device, []queueItem{item})
	if errors.Is(err, errExpired) {
		if s.auth == auth {
			if a.expireSession(r.Context(), s) {
				rejected(w, http.StatusServiceUnavailable, retryAfterRefresh)
			} else {
				rejected(w, http.StatusUnauthorized, expiredMessage)
			}
		} else {
			rejected(w, http.StatusConflict, "账号或音箱已变化，请刷新后重试。")
		}
		return
	}
	if err != nil {
		rejected(w, http.StatusBadGateway, "音箱没有接受这条播放指令，请稍后重试。")
		return
	}
	s.speakerQueue = []queueItem{item}
	s.speakerIndex = 0
	s.speakerAudioID = audioID
	s.speakerDispatchAt = time.Now()
	s.speakerQueueStopped, s.speakerQueueFinished = false, false
	a.startQueueWatcherLocked(s)
	a.rememberRemote(audioID, title)
	a.rememberRemoteSong(audioID, entry.song.ID)
	payload := s.speakerQueuePayload()
	payload["ok"] = true
	payload["target"] = "speaker"
	payload["title"] = title
	payload["name"] = entry.song.Name
	payload["singer"] = entry.song.Singer
	payload["lyricId"] = entry.song.ID
	writeJSON(w, http.StatusOK, payload)
}

func (a *app) rememberRemoteSong(audioID, songID string) {
	a.remoteMu.Lock()
	defer a.remoteMu.Unlock()
	if a.remoteSongs == nil || len(a.remoteSongs) >= 200 {
		a.remoteSongs = map[string]string{}
	}
	a.remoteSongs[audioID] = songID
}

func withSongSource(raw json.RawMessage, source string) json.RawMessage {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return raw
	}
	encoded, err := json.Marshal(source)
	if err != nil {
		return raw
	}
	fields["source"] = encoded
	result, err := json.Marshal(fields)
	if err != nil {
		return raw
	}
	return result
}

func (a *app) lyrics(w http.ResponseWriter, r *http.Request) {
	fallbackTitle, remoteCover := strings.TrimSpace(r.URL.Query().Get("title")), ""
	if audioID := r.URL.Query().Get("audioId"); audioID != "" {
		if len(audioID) > 128 {
			rejected(w, http.StatusBadRequest, "参数无效。")
			return
		}
		user, ok := a.requireUser(w, r)
		if !ok {
			return
		}
		if device := a.selectedDevice(user); device == "" || !a.canAccess(user, device) {
			rejected(w, http.StatusForbidden, "音箱未共享给你。")
			return
		}
		s := a.targetSession(r.Context(), user, a.selectedDevice(user))
		s.mu.Lock()
		auth, device := s.auth, s.state.Selected
		s.mu.Unlock()
		if auth == nil || device == "" {
			rejected(w, http.StatusUnauthorized, "请先登录并选择小爱音箱。")
			return
		}
		item, ok := a.cachedRemoteInfo(audioID)
		if !ok {
			var err error
			item, err = a.xiaomi.songInfo(r.Context(), auth, device, audioID)
			if err == nil {
				a.rememberRemoteInfo(item)
			} else if errors.Is(err, errExpired) {
				rejected(w, http.StatusUnauthorized, expiredMessage)
				return
			}
		}
		if item.coverURL() != "" {
			remoteCover = "/api/mihome/cover?audioId=" + url.QueryEscape(audioID)
		}
		if item.Name != "" {
			originID, err := a.xiaomi.originSongID(r.Context(), auth, device, item)
			if err == nil && originID != "" {
				lyric, lyricErr := a.xiaomi.qqLyric(r.Context(), auth, originID)
				if lyricErr == nil && strings.Contains(lyric, "[") {
					response := map[string]any{"lyric": lyric, "name": item.Name, "artist": item.ArtistName, "album": item.AlbumName}
					if item.coverURL() != "" {
						response["cover"] = "/api/mihome/cover?audioId=" + url.QueryEscape(audioID)
					}
					writeJSON(w, http.StatusOK, response)
					return
				}
			}
			if errors.Is(err, errExpired) {
				rejected(w, http.StatusUnauthorized, expiredMessage)
				return
			}
			// A missing QQ ID or lyric falls through to the configured LX sources.
			fallbackTitle = strings.TrimSpace(item.Name + " - " + item.ArtistName)
		}
	}
	id := r.URL.Query().Get("id")
	entry, ok := a.takeSong(id)
	title := strings.TrimSpace(r.URL.Query().Get("title"))
	if fallbackTitle != "" {
		title = fallbackTitle
	}
	if !ok && title != "" {
		parts := strings.Split(title, " - ")
		name := strings.TrimSpace(parts[0])
		if len(name) > 120 {
			name = name[:120]
		}
		// A song can be missing from one LX source while available in another.
		// Search in a stable order and stop at the first exact title match.
		for _, source := range []string{"tx", "kw", "wy", "mg", "kg"} {
			list, err := a.lxClient().search(r.Context(), title, source, 5)
			if err != nil {
				continue
			}
			for _, raw := range list {
				song, valid := decodeSong(source, raw)
				if valid && strings.EqualFold(strings.TrimSpace(song.Name), name) {
					entry = songEntry{song: song, raw: raw, expires: time.Now().Add(songCacheTTL)}
					a.storeSong(entry)
					ok = true
					break
				}
			}
			if ok {
				break
			}
		}
	}
	if !ok {
		response := map[string]any{"lyric": ""}
		if remoteCover != "" {
			response["cover"] = remoteCover
		}
		writeJSON(w, http.StatusOK, response)
		return
	}
	result, err := a.lxClient().lyric(r.Context(), withSongSource(entry.raw, entry.song.Source))
	if err != nil {
		log.Printf("LX lyric failed for %s (%s): %v", entry.song.Name, entry.song.Source, err)
		result = map[string]any{}
	}
	lyric, _ := result["lyric"].(string)
	if lyric == "" {
		lyric, _ = result["lrc"].(string)
	}
	translated, _ := result["tlyric"].(string)
	writeJSON(w, http.StatusOK, map[string]any{"id": entry.song.ID, "name": entry.song.Name, "artist": entry.song.Singer, "album": entry.song.Album, "lyric": lyric, "translatedLyric": translated, "cover": "/api/mihome/cover?id=" + url.QueryEscape(entry.song.ID)})
}

func (a *app) cover(w http.ResponseWriter, r *http.Request) {
	if entityID := r.URL.Query().Get("entity"); entityID != "" {
		entry, ok := a.takeEntity(entityID)
		if !ok || entry.pic == "" {
			http.NotFound(w, r)
			return
		}
		a.proxyCover(w, r, entry.pic)
		return
	}
	if audioID := r.URL.Query().Get("audioId"); audioID != "" {
		item, ok := a.cachedRemoteInfo(audioID)
		if !ok || item.coverURL() == "" {
			http.NotFound(w, r)
			return
		}
		a.proxyCover(w, r, item.coverURL())
		return
	}
	entry, ok := a.takeSong(r.URL.Query().Get("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(entry.raw, &fields)
	raw := text(fields["img"])
	if raw == "" {
		raw = text(fields["picUrl"])
	}
	if raw == "" {
		raw = text(fields["cover"])
	}
	a.proxyCover(w, r, raw)
}

func (a *app) proxyCover(w http.ResponseWriter, r *http.Request, raw string) {
	address, err := playableURL(raw)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, address, nil)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	res, err := safeCoverClient().Do(req)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer res.Body.Close()
	contentType := res.Header.Get("Content-Type")
	if res.StatusCode != http.StatusOK || !strings.HasPrefix(contentType, "image/") || strings.HasPrefix(contentType, "image/svg") {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("Cache-Control", "private, max-age=86400")
	_, _ = io.CopyN(w, res.Body, 10<<20)
}

func (a *app) listSources(w http.ResponseWriter, r *http.Request) {
	u, _ := a.currentUser(r)
	password := a.lxPassword(r)
	if strings.TrimSpace(r.Header.Get("X-LX-Password")) != "" {
		verified, ok := a.verifySourceAdmin(w, r)
		if !ok {
			return
		}
		password = verified
	}
	sources, err := a.lxClient().sources(r.Context(), u, password)
	if err != nil {
		sourceFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sources": sources})
}

func (a *app) importSource(w http.ResponseWriter, r *http.Request) {
	if u, ok := a.currentUser(r); !ok || !a.rateAllowed("import|"+u.Name, 20) {
		rejected(w, http.StatusTooManyRequests, "导入太频繁，请稍后再试。")
		return
	}
	var input struct {
		URL      string `json:"url"`
		Script   string `json:"script"`
		Filename string `json:"filename"`
		Unsafe   bool   `json:"allowUnsafe"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxScriptBytes+8192))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
		rejected(w, http.StatusBadRequest, "音源参数无效。")
		return
	}
	input.URL = strings.TrimSpace(input.URL)
	input.Filename = strings.TrimSpace(input.Filename)
	if len(input.Filename) > 128 {
		rejected(w, http.StatusBadRequest, "文件名太长。")
		return
	}
	hasScript := strings.TrimSpace(input.Script) != ""
	hasURL := input.URL != ""
	if hasScript == hasURL {
		rejected(w, http.StatusBadRequest, "请提供音源脚本。")
		return
	}
	if hasScript && input.Filename == "" {
		input.Filename = "自动导入音源"
	}
	if len(input.Script) > maxScriptBytes {
		rejected(w, http.StatusBadRequest, "脚本超过 512 KB。")
		return
	}
	if hasURL {
		if len(input.URL) > 2048 {
			rejected(w, http.StatusBadRequest, "URL 太长。")
			return
		}
		u, err := url.Parse(input.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil ||
			strings.EqualFold(u.Hostname(), "localhost") || strings.EqualFold(u.Hostname(), "metadata.google.internal") {
			rejected(w, http.StatusBadRequest, "只支持 http(s) 音源脚本地址。")
			return
		}
		if ip := net.ParseIP(u.Hostname()); ip != nil && (ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified()) {
			rejected(w, http.StatusBadRequest, "只支持 http(s) 音源脚本地址。")
			return
		}
	}
	u, _ := a.currentUser(r)
	password, ok := a.verifySourceAdmin(w, r)
	if !ok {
		return
	}
	result, err := a.lxClient().importSource(r.Context(), u, password, input.Script, input.Filename, input.URL, input.Unsafe)
	if err != nil {
		status := http.StatusBadGateway
		if result.RequireUnsafe || result.DisabledVM {
			status = http.StatusConflict
		}
		var request *lxRequestError
		if errors.As(err, &request) {
			switch request.Status {
			case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
				status = request.Status
			}
		}
		writeJSON(w, status, map[string]any{
			"message": err.Error(), "requireUnsafe": result.RequireUnsafe, "disabledVM": result.DisabledVM,
		})
		return
	}
	// lxserver stores uploads disabled; enable and read back so success here
	// means the source is actually visible in the Luoxue public list.
	if result.ID == "" {
		writeJSON(w, http.StatusBadGateway, map[string]any{"message": "洛雪未返回音源 ID，上传未生效。"})
		return
	}
	if err := a.lxClient().toggleSource(r.Context(), u, password, result.ID, true, input.Unsafe); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"message": "音源已上传但启用失败：" + err.Error(), "id": result.ID})
		return
	}
	list, err := a.lxClient().sources(r.Context(), u, password)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"message": "音源已上传但回查失败：" + err.Error(), "id": result.ID})
		return
	}
	for _, item := range list {
		if item.ID == result.ID && item.Enabled && item.Owner == expectedSourceOwner {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok": true, "id": result.ID, "filename": result.Filename, "supported": result.Supported,
				"enabled": true, "owner": item.Owner, "isPublic": item.IsPublic,
			})
			return
		}
	}
	writeJSON(w, http.StatusBadGateway, map[string]any{"message": "洛雪列表中未找到已启用的该音源（作用域不一致），上传未生效。", "id": result.ID})
}

func (a *app) toggleSource(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ID      string `json:"id"`
		Enabled bool   `json:"enabled"`
		Unsafe  bool   `json:"allowUnsafe"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
		rejected(w, http.StatusBadRequest, "音源参数无效。")
		return
	}
	input.ID = strings.TrimSpace(input.ID)
	if input.ID == "" || len(input.ID) > 200 {
		rejected(w, http.StatusBadRequest, "音源 ID 无效。")
		return
	}
	u, _ := a.currentUser(r)
	if !a.rateAllowed("source-toggle|"+u.Name, 60) {
		rejected(w, http.StatusTooManyRequests, "操作太频繁，请稍后再试。")
		return
	}
	password, ok := a.verifySourceAdmin(w, r)
	if !ok {
		return
	}
	if err := a.lxClient().toggleSource(r.Context(), u, password, input.ID, input.Enabled, input.Unsafe); err != nil {
		sourceFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "enabled": input.Enabled})
}

func (a *app) deleteSource(w http.ResponseWriter, r *http.Request) {
	var input struct {
		ID string `json:"id"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
		rejected(w, http.StatusBadRequest, "音源参数无效。")
		return
	}
	input.ID = strings.TrimSpace(input.ID)
	if input.ID == "" || len(input.ID) > 200 {
		rejected(w, http.StatusBadRequest, "音源 ID 无效。")
		return
	}
	u, _ := a.currentUser(r)
	if !a.rateAllowed("source-delete|"+u.Name, 60) {
		rejected(w, http.StatusTooManyRequests, "操作太频繁，请稍后再试。")
		return
	}
	password, ok := a.verifySourceAdmin(w, r)
	if !ok {
		return
	}
	if err := a.lxClient().deleteSource(r.Context(), u, password, input.ID); err != nil {
		sourceFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": input.ID})
}

func (a *app) onlineEndpoint(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch action {
		case "songs":
			a.searchSongs(w, r)
		case "song":
			a.playSong(w, r)
		case "sources":
			a.listSources(w, r)
		case "import", "toggle", "delete":
			// Source upload/toggle verify the Luoxue admin password
			// server-side; login is enforced globally.
			if action == "import" {
				a.importSource(w, r)
			} else if action == "toggle" {
				a.toggleSource(w, r)
			} else {
				a.deleteSource(w, r)
			}
		default:
			rejected(w, http.StatusNotFound, "未知操作。")
		}
	}
}

// safeCoverClient blocks SSRF: only public IPs are dialed (DNS resolved and
// checked at dial time, defeating rebinding), redirects re-validated.
func publicIP(ip net.IP) bool {
	return ip != nil && !ip.IsLoopback() && !ip.IsPrivate() && !ip.IsLinkLocalUnicast() &&
		!ip.IsLinkLocalMulticast() && !ip.IsMulticast() && !ip.IsUnspecified() &&
		!ip.IsInterfaceLocalMulticast()
}
func safeCoverClient() *http.Client {
	dialer := &net.Dialer{Timeout: 8 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			var lastErr error
			for _, ipa := range ips {
				if !publicIP(ipa.IP) {
					continue
				}
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ipa.IP.String(), port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, errors.New("cover host resolves to a non-public address")
		},
		TLSHandshakeTimeout: 8 * time.Second,
	}
	return &http.Client{Transport: transport, Timeout: 12 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			_, err := playableURL(req.URL.String())
			return err
		}}
}
