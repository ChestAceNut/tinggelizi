package main

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)

// Official XiaoAi player_set_loop values. Note the device page previously
// labelled 0 as 顺序 and 2 as 单曲， which is backwards: sequential/order
// playback is 2 and single-repeat is 0.
const (
	loopSingle  = 0
	loopList    = 1
	loopOrder   = 2
	loopShuffle = 3
)

func validLoopType(value int) bool { return value >= loopSingle && value <= loopShuffle }

// desiredLoopTypeLocked returns the mode selected in 听个栗子. The
// default is sequential (order), matching the playlist UI default, even
// when the speaker still reports list-loop from the official app.
// Caller must hold s.mu.
func (s *browserSession) desiredLoopTypeLocked() int {
	if !s.speakerLoopKnown || !validLoopType(s.speakerLoopType) {
		return loopOrder
	}
	return s.speakerLoopType
}

func (s *browserSession) setDesiredLoopTypeLocked(value int) {
	if validLoopType(value) {
		s.speakerLoopType = value
		s.speakerLoopKnown = true
	}
}

// syncSpeakerLoopLocked pushes the desired mode to the device. Caller must
// hold s.mu (dispatch paths already do). A failure is not fatal to
// playback: the queue watcher still honours the desired mode and retries
// the sync when the device keeps reporting a different mode.
func (a *app) syncSpeakerLoopLocked(ctx context.Context, s *browserSession, auth *authorization, device string) error {
	desired := s.desiredLoopTypeLocked()
	s.speakerLoopSyncAt = time.Now()
	err := a.xiaomi.control(ctx, auth, device, "loop", desired)
	if err != nil {
		log.Printf("mihome player_set_loop %d failed: %v", desired, err)
	}
	return err
}

// dispatchSpeakerQueueLocked syncs the loop mode, then dispatches items.
// Caller must hold s.mu.
func (a *app) dispatchSpeakerQueueLocked(ctx context.Context, s *browserSession, auth *authorization, device string, items []queueItem) error {
	for index := range items {
		if items[index].QueueID == "" {
			items[index].QueueID = randomHex(8)
		}
	}
	_ = a.syncSpeakerLoopLocked(ctx, s, auth, device)
	return a.xiaomi.playQueue(ctx, auth, device, items)
}

// --- Queue persistence ---------------------------------------------------
// The speaker queue lives in the encrypted credential record (per owner,
// per device). Stream URLs are excluded: Raw metadata re-resolves on
// demand after restart, so no signed URL is stored or replayed stale.
func (s *browserSession) snapshotPersistedQueue() *persistedSpeakerQueue {
	if s.queueDeviceID == "" || s.queueDeviceID != s.state.Selected {
		return s.persistedQueue // another device's queue; preserve untouched
	}
	if len(s.speakerQueue) == 0 {
		return nil
	}
	items := make([]persistedQueueItem, 0, len(s.speakerQueue))
	for _, item := range s.speakerQueue {
		status := item.Status
		if status == "resolving" {
			status = "pending"
		}
		items = append(items, persistedQueueItem{
			QueueID: item.QueueID, AudioID: item.AudioID, Title: item.Title,
			Name: item.Name, Artist: item.Artist, Album: item.Album, Cover: item.Cover,
			Duration: item.Duration, SongID: item.SongID, Raw: item.Raw,
			Quality: item.Quality, Status: status,
		})
	}
	return &persistedSpeakerQueue{
		DeviceID: s.queueDeviceID, Index: s.speakerIndex, AudioID: s.speakerAudioID,
		Stopped: s.speakerQueueStopped, Finished: s.speakerQueueFinished, Items: items,
	}
}

func (s *browserSession) restorePersistedQueue(q *persistedSpeakerQueue) {
	if q == nil || len(q.Items) == 0 {
		return
	}
	items := make([]queueItem, 0, min(len(q.Items), 1000))
	for _, item := range q.Items[:min(len(q.Items), 1000)] {
		status := item.Status
		if status == "ready" || status == "resolving" {
			// URL was not persisted; re-resolve from Raw on demand.
			if len(item.Raw) > 0 {
				status = "pending"
			} else {
				status = "failed"
			}
		}
		items = append(items, queueItem{
			QueueID: item.QueueID, AudioID: item.AudioID, Title: item.Title,
			Name: item.Name, Artist: item.Artist, Album: item.Album, Cover: item.Cover,
			Duration: item.Duration, SongID: item.SongID, Raw: item.Raw,
			Quality: item.Quality, Status: status,
		})
	}
	s.speakerQueue = items
	s.speakerIndex = q.Index
	if s.speakerIndex < -1 || s.speakerIndex >= len(items) {
		s.speakerIndex = -1
	}
	s.speakerAudioID = q.AudioID
	s.speakerQueueStopped, s.speakerQueueFinished = q.Stopped, q.Finished
	s.queueDeviceID = q.DeviceID
	s.persistedQueue = q
	s.queueRestored = true // reconcile with device before auto-advance
	s.persistedQueueSig = s.queueSignature()
}

func (s *browserSession) queueSignature() string {
	q := s.snapshotPersistedQueue()
	if q == nil {
		return ""
	}
	data, _ := json.Marshal(q)
	return string(data)
}

// persistQueueIfChanged saves credentials when the queue snapshot moved.
// Caller holds s.mu.
func (a *app) persistQueueIfChanged(s *browserSession) {
	if s.auth == nil || s.owner == "" {
		return
	}
	sig := s.queueSignature()
	if sig == s.persistedQueueSig {
		return
	}
	s.persistedQueueSig = sig
	s.persistedQueue = s.snapshotPersistedQueue()
	a.mu.Lock()
	a.saveCredentials(s)
	a.mu.Unlock()
}

// speakerQueueEntry is the browser-safe view of the server-side XiaoAi queue.
// Stream URLs and credentials never leave the server.
type speakerQueueEntry struct {
	QueueID    string `json:"queueId"`
	Index      int    `json:"index"`
	AudioID    string `json:"audioId,omitempty"`
	Title      string `json:"title"`
	Name       string `json:"name"`
	Artist     string `json:"artist,omitempty"`
	Album      string `json:"album,omitempty"`
	Cover      string `json:"cover,omitempty"`
	DurationMs int64  `json:"durationMs,omitempty"`
	Current    bool   `json:"current,omitempty"`
	Pending    bool   `json:"pending,omitempty"`
	Status     string `json:"status,omitempty"` // pending|resolving|ready|failed
	ResolveErr string `json:"resolveErr,omitempty"`
}

func splitQueueTitle(title string) (string, string) {
	name, artist, ok := strings.Cut(title, " - ")
	if !ok {
		return strings.TrimSpace(title), ""
	}
	return strings.TrimSpace(name), strings.TrimSpace(artist)
}

func (s *browserSession) speakerQueueSnapshot() []speakerQueueEntry {
	entries := make([]speakerQueueEntry, 0, len(s.speakerQueue))
	for index, item := range s.speakerQueue {
		if item.QueueID == "" {
			item.QueueID = randomHex(8)
			s.speakerQueue[index].QueueID = item.QueueID
		}
		name, artist := item.Name, item.Artist
		if name == "" {
			name, artist = splitQueueTitle(item.Title)
		}
		title := item.Title
		if title == "" {
			title = name
			if artist != "" {
				title += " - " + artist
			}
		}
		status := item.Status
		if status == "" {
			if item.URL != "" {
				status = "ready"
			} else {
				status = "pending"
			}
		}
		entries = append(entries, speakerQueueEntry{
			QueueID: item.QueueID, Index: index, AudioID: item.AudioID, Title: title, Name: name,
			Artist: artist, Album: item.Album, Cover: item.Cover,
			DurationMs: item.Duration,
			Current:    !s.speakerQueueStopped && index == s.speakerIndex,
			Pending:    s.speakerIndex < 0 || index > s.speakerIndex,
			Status:     status, ResolveErr: item.ResolveErr,
		})
	}
	return entries
}

// enqueuePendingLocked appends a song to the tail of the pending queue.
// Pending songs are strictly FIFO by add time: the first added plays
// first and the playlist displays them in play order (top = next).
// Inserting right after the current song would make later adds jump
// ahead of earlier ones (LIFO), which is not what users expect.
// Caller must hold s.mu.
func (s *browserSession) enqueuePendingLocked(item queueItem) {
	s.queueDeviceID = s.state.Selected
	if item.QueueID == "" {
		item.QueueID = randomHex(8)
	}
	if len(s.speakerQueue) == 0 {
		// Nothing queued server-side yet (e.g. speaker is playing an
		// external/voice song): this becomes the sole pending song.
		s.speakerIndex = -1
		s.speakerQueueStopped = false
		s.speakerQueueFinished = false
	} else if s.speakerQueueFinished {
		// Queue had ended in order mode. Keep the finished songs as
		// history (speakerIndex stays on the last one, stopped), and let
		// the watcher dispatch the newly added pending song.
		s.speakerQueueFinished = false
	}
	if len(s.speakerQueue) >= 1000 {
		return
	}
	s.speakerQueue = append(s.speakerQueue, item)
}

func (s *browserSession) speakerQueuePayload() map[string]any {
	return map[string]any{
		"queueRevision":  nextResponseRevision(),
		"selectedDevice": s.state.Selected,
		"queue":          s.speakerQueueSnapshot(),
		"queueIndex":     s.speakerIndex,
		"queueMessage":   s.queueMessage,
		"queueLoopType":  s.desiredLoopTypeLocked(),
		"queueLoopKnown": s.speakerLoopKnown,
		"queueFinished":  s.speakerQueueFinished,
		"queueStopped":   s.speakerQueueStopped,
	}
}

// attachSpeakerQueue reconciles the server queue with the device's reported
// audio id (manual next, official-app switch, natural advance) and exposes
// the current + pending songs to the playlist panel.
// attachSpeakerQueue returns true when the status is stale: it still
// reports the previous song shortly after we dispatched a new one, so
// neither the index nor end-detection may trust it yet.
func (s *browserSession) attachSpeakerQueue(status *playback) bool {
	if status == nil {
		return false
	}
	dispatchAge := time.Since(s.speakerDispatchAt)
	recentDispatch := !s.speakerDispatchAt.IsZero() && dispatchAge >= 0 && dispatchAge < 20*time.Second
	stale := status.AudioID != "" && s.speakerAudioID != "" &&
		status.AudioID != s.speakerAudioID && recentDispatch
	// A dispatched song always starts at zero. Some firmware updates
	// audio_id/title first but keeps reporting the previous song's
	// position/duration for a few polls; that mixed sample made the
	// second song appear to start near the end of the first. Normalize
	// both the wholly stale and mixed samples to the dispatched item
	// until the reported position is plausible for its age.
	if recentDispatch && !s.speakerQueueStopped && !s.speakerQueueFinished &&
		s.speakerIndex >= 0 && s.speakerIndex < len(s.speakerQueue) {
		expected := s.speakerQueue[s.speakerIndex]
		seekAge := time.Since(s.speakerSeekAt)
		seekConfirmed := !s.speakerSeekAt.IsZero() && seekAge >= 0 && seekAge < 20*time.Second &&
			status.Position >= s.speakerSeekPos-3500 && status.Position <= s.speakerSeekPos+seekAge.Milliseconds()+3500
		mixed := expected.AudioID != "" && status.AudioID == expected.AudioID && !seekConfirmed &&
			status.Position > dispatchAge.Milliseconds()+5000 && status.Position > 15000
		if stale || mixed {
			stale = true
			status.AudioID = expected.AudioID
			status.Name, status.Artist, status.Album, status.Cover = expected.Name, expected.Artist, expected.Album, expected.Cover
			status.Title = expected.Title
			if status.Title == "" {
				status.Title = status.Name
				if status.Artist != "" {
					status.Title += " - " + status.Artist
				}
			}
			status.LyricID = expected.SongID
			status.Position = dispatchAge.Milliseconds()
			if expected.Duration > 0 {
				status.Duration = expected.Duration
			} else if mixed {
				status.Duration = 0
			}
			if status.Status == 0 {
				status.Status = 1
			}
		}
	}
	if status.AudioID != "" && !s.speakerQueueStopped && !stale {
		for index, item := range s.speakerQueue {
			if item.AudioID == status.AudioID {
				s.speakerIndex = index
				s.speakerAudioID = status.AudioID
				break
			}
		}
	}
	// When stopped/finished, the device may still report the last song
	// (paused at the end, or briefly repeating it under a stale list-loop
	// mode). Do not resurrect it as the current song. But a different
	// song actively playing is voice/external playback: clear the ended
	// flags so every surface shows it as current instead of blank.
	if status.Status == 1 && !stale && (s.speakerQueueStopped || s.speakerQueueFinished) {
		inQueue := false
		for _, item := range s.speakerQueue {
			if status.AudioID != "" && item.AudioID == status.AudioID {
				inQueue = true
				break
			}
			if status.AudioID == "" && status.Title != "" && item.Title == status.Title {
				inQueue = true
				break
			}
		}
		if !inQueue {
			s.speakerQueueStopped = false
			s.speakerQueueFinished = false
		}
	}
	status.Queue = s.speakerQueueSnapshot()
	status.QueueIndex = s.speakerIndex
	status.QueueMessage = s.queueMessage
	status.QueueLoopType = s.desiredLoopTypeLocked()
	status.QueueLoopKnown = s.speakerLoopKnown
	status.QueueFinished = s.speakerQueueFinished
	status.QueueStopped = s.speakerQueueStopped
	status.QueueRevision = nextResponseRevision()
	return stale
}

// resolveQueueEntry turns a queued song's metadata into a stream URL via
// lxserver, including the preview-length full-version substitution. This
// is the slow step (search + source resolution) that used to block enqueue.
func (a *app) resolveQueueEntry(ctx context.Context, entry songEntry, quality string) (string, int64, error) {
	if entry.duration >= 55_000 && entry.duration <= 65_000 {
		if full, _, findErr := a.resolveBestSong(ctx, entry.song.Name); findErr == nil && full.duration >= 90_000 {
			entry = full
		}
	}
	address, err := a.lxClient().resolve(ctx, entry.raw, quality)
	return address, entry.duration, err
}

func (s *browserSession) updateQueueItem(queueID string, mutate func(*queueItem)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.speakerQueue {
		if s.speakerQueue[i].QueueID == queueID && queueID != "" {
			mutate(&s.speakerQueue[i])
			return
		}
	}
}

// resolveQueueItemBackground resolves one queued item off the request path;
// the playlist shows 待解析/解析中/就绪/失败 via the status snapshot.
func (a *app) resolveQueueItemBackground(s *browserSession, item queueItem) {
	go func() {
		s.updateQueueItem(item.QueueID, func(q *queueItem) {
			if q.URL == "" {
				q.Status = "resolving"
			}
		})
		bg := context.Background()
		if u, ok := a.lxIdentityForOwner(s.owner); ok {
			bg = withUser(bg, u)
		}
		ctx, cancel := context.WithTimeout(bg, 90*time.Second)
		defer cancel()
		entry := songEntry{song: lxSong{ID: item.SongID, Name: item.Name, Singer: item.Artist, Album: item.Album}, raw: item.Raw, duration: item.Duration}
		quality := item.Quality
		if quality == "" {
			quality = "320k"
		}
		address, duration, err := a.resolveQueueEntry(ctx, entry, quality)
		s.updateQueueItem(item.QueueID, func(q *queueItem) {
			if q.URL != "" {
				return // play-time resolution already filled it
			}
			if err != nil {
				q.Status = "failed"
				q.ResolveErr = "解析失败，点重试"
				return
			}
			q.URL = address
			q.Duration = duration
			q.Status = "ready"
			q.ResolveErr = ""
		})
	}()
}

// ensureQueueItemURL resolves item index synchronously if needed. Caller
// must hold s.mu; only the play/next path waits, never enqueue.
func (a *app) ensureQueueItemURL(ctx context.Context, s *browserSession, index int) error {
	item := &s.speakerQueue[index]
	if item.URL != "" {
		item.Status = "ready"
		return nil
	}
	entry := songEntry{song: lxSong{ID: item.SongID, Name: item.Name, Singer: item.Artist, Album: item.Album}, raw: item.Raw, duration: item.Duration}
	quality := item.Quality
	if quality == "" {
		quality = "320k"
	}
	address, duration, err := a.resolveQueueEntry(ctx, entry, quality)
	if err != nil {
		item.Status = "failed"
		item.ResolveErr = "解析失败，点重试"
		return err
	}
	item.URL = address
	item.Duration = duration
	item.Status = "ready"
	item.ResolveErr = ""
	return nil
}

// --- Auto-advance -----------------------------------------------------------
// Queued songs are dispatched one at a time, so the speaker itself never
// moves to the pending item. A per-session watcher polls playback status,
// detects the current song ending, and dispatches the next pending item.

var queueWatchInterval = 2 * time.Second

type advanceTracker struct {
	audioID    string
	sawPlaying bool
	lastPos    int64
	lastDur    int64
	endedPolls int
}

// observe feeds one status sample and reports whether the tracked song has
// ended: paused/stopped at (or reset after) the end for two consecutive
// polls, or position wrapping to the start after reaching the end (device
// list-loop repeating the single dispatched song).
func (t *advanceTracker) observe(status *playback, fallbackDuration int64) bool {
	if status == nil {
		return false
	}
	duration := status.Duration
	if duration <= 0 {
		duration = fallbackDuration
	}
	if status.AudioID != "" && t.audioID != "" && status.AudioID != t.audioID {
		// Something else is playing now (manual/external switch); the
		// queue index reconciliation handles it, do not advance.
		*t = advanceTracker{audioID: status.AudioID}
	}
	if status.AudioID != "" {
		t.audioID = status.AudioID
	}
	if status.Status == 1 {
		if t.sawPlaying && t.lastDur > 0 && t.lastPos >= t.lastDur-3000 &&
			status.Position < t.lastPos-10000 && status.Position < 15000 {
			*t = advanceTracker{audioID: status.AudioID}
			return true // wrapped/repeated after reaching the end
		}
		t.sawPlaying = true
		t.lastPos = status.Position
		if duration > 0 {
			t.lastDur = duration
		}
		t.endedPolls = 0
		return false
	}
	// Paused/stopped.
	if !t.sawPlaying {
		return false
	}
	dur := duration
	if dur <= 0 {
		dur = t.lastDur
	}
	atEnd := dur > 0 && status.Position >= dur-2500
	resetAfterEnd := status.Position == 0 && t.lastDur > 0 && t.lastPos >= t.lastDur-5000
	if atEnd || resetAfterEnd {
		t.endedPolls++
		if t.endedPolls >= 2 {
			*t = advanceTracker{audioID: status.AudioID}
			return true
		}
		return false
	}
	t.endedPolls = 0
	return false
}

// shuffleQueueTarget picks any song in the full queue except current.
// Shuffle must never shrink the pool to songs after current: jumping to
// #100 of 300 previously hid the first 99 and excluded them forever.
func shuffleQueueTarget(index, queueLen int, pick func(int) int) int {
	if queueLen <= 1 || pick == nil {
		return -1
	}
	if index < 0 || index >= queueLen {
		return pick(queueLen)
	}
	target := pick(queueLen - 1)
	if target >= index {
		target++
	}
	return target
}

// nextQueueTarget picks the item to advance to, honouring 听个栗子's
// desired loop mode (official values: 0 single, 1 list, 2 order,
// 3 shuffle). -1 means stop. Sequential/order mode never wraps: at the
// last item it returns -1 even if the device still reports list-loop.
func nextQueueTarget(index, queueLen, loopType int, pick func(int) int) int {
	if queueLen == 0 || loopType == loopSingle {
		return -1
	}
	if !validLoopType(loopType) {
		loopType = loopOrder
	}
	if loopType == loopShuffle {
		return shuffleQueueTarget(index, queueLen, pick)
	}
	if index < 0 {
		return 0 // external song ended; pending starts at the head
	}
	if index+1 < queueLen {
		return index + 1
	}
	if loopType == loopList && queueLen > 1 {
		return 0
	}
	return -1
}

// manualQueueTarget picks the item for a manual next/prev press.
// Sequential mode stops at both ends instead of delegating to the device
// (whose stale list-loop would repeat/wrap the single dispatched song).
func manualQueueTarget(index, queueLen, loopType, direction int, pick func(int) int) int {
	if queueLen == 0 {
		return -1
	}
	if !validLoopType(loopType) {
		loopType = loopOrder
	}
	if index < 0 {
		if direction > 0 {
			return 0
		}
		return -1
	}
	if loopType == loopShuffle {
		return shuffleQueueTarget(index, queueLen, pick)
	}
	if direction > 0 {
		if index+1 < queueLen {
			return index + 1
		}
		switch loopType {
		case loopList:
			if queueLen > 1 {
				return 0
			}
		case loopSingle:
			return index
		}
		return -1
	}
	if index > 0 {
		return index - 1
	}
	switch loopType {
	case loopList:
		if queueLen > 1 {
			return queueLen - 1
		}
	case loopSingle:
		return index
	}
	return -1
}

// finishSpeakerQueueLocked marks the queue ended: no current song, and
// status polls must not resurrect the last song. Caller must hold s.mu.
func (s *browserSession) finishSpeakerQueueLocked() {
	s.speakerQueueStopped = true
	s.speakerQueueFinished = true
	s.queueMessage = "顺序播放已结束"
}

// startQueueWatcherLocked starts the watcher if not running. Caller holds s.mu.
func (a *app) startQueueWatcherLocked(s *browserSession) {
	if s.watchCancel != nil || s.auth == nil || s.state.Selected == "" || len(s.speakerQueue) == 0 {
		return
	}
	bg := context.Background()
	if u, ok := a.lxIdentityForOwner(s.owner); ok {
		bg = withUser(bg, u)
	}
	ctx, cancel := context.WithCancel(bg)
	s.watchGeneration++
	generation := s.watchGeneration
	s.watchCancel = cancel
	done := make(chan struct{})
	s.watchDone = done
	go func() {
		defer close(done)
		a.queueWatchLoop(ctx, s, s.auth, s.state.Selected, generation)
	}()
}

func (s *browserSession) stopQueueWatcher() {
	s.watchGeneration++
	if s.watchCancel != nil {
		s.watchCancel()
		s.watchCancel = nil
	}
	// Wait (without holding s.mu, which the loop needs to exit) so tests and
	// shutdown never race a still-running watcher.
	done := s.watchDone
	s.watchDone = nil
	if done != nil {
		s.mu.Unlock()
		<-done
		s.mu.Lock()
	}
}

func (a *app) queueWatchLoop(ctx context.Context, s *browserSession, auth *authorization, device string, generation uint64) {
	tracker := &advanceTracker{}
	defer func() {
		s.mu.Lock()
		// Only clear if this loop is still the registered watcher; a
		// newer watcher may have replaced it after a device switch.
		if s.watchGeneration == generation {
			s.watchCancel = nil
			// Enqueue may race this watcher's normal exit after it sampled
			// an ended queue. Hand any newly pending work to a fresh watcher.
			if ctx.Err() == nil && s.auth == auth && s.state.Selected == device &&
				!(s.speakerQueueFinished && s.speakerIndex+1 >= len(s.speakerQueue)) {
				a.startQueueWatcherLocked(s)
			}
		}
		s.mu.Unlock()
	}()
	pick := func(n int) int { return int(time.Now().UnixNano() % int64(n)) }
	for {
		timer := time.NewTimer(queueWatchInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		s.mu.Lock()
		if ctx.Err() != nil || s.watchGeneration != generation || s.auth != auth || s.state.Selected != device || len(s.speakerQueue) == 0 {
			s.mu.Unlock()
			return
		}
		index, queueLen := s.speakerIndex, len(s.speakerQueue)
		desired := s.desiredLoopTypeLocked()
		stopped, finished := s.speakerQueueStopped, s.speakerQueueFinished
		var fallbackDuration int64
		if index >= 0 && index < queueLen {
			fallbackDuration = s.speakerQueue[index].Duration
		}
		s.mu.Unlock()
		if finished && index+1 >= queueLen {
			return // order queue ended; enqueueing again restarts the watcher
		}
		s.mu.Lock()
		restored := s.queueRestored
		s.mu.Unlock()
		if stopped && index+1 < queueLen && !restored {
			// Songs were added after the queue ended: play the pending
			// head (shuffle picks among pending) instead of waiting for
			// an end event that will never come.
			target := index + 1
			if desired == loopShuffle && queueLen-index-1 > 1 {
				target = index + 1 + pick(queueLen-index-1)
			}
			a.advanceSpeakerQueue(ctx, s, auth, device, target, desired)
			continue
		}
		status, err := a.xiaomi.playbackStatus(ctx, auth, device)
		if err != nil {
			continue
		}
		// Reconcile index with what the device reports (manual next,
		// official-app switch, natural device advance).
		s.mu.Lock()
		if ctx.Err() != nil || s.watchGeneration != generation || s.auth != auth || s.state.Selected != device {
			s.mu.Unlock()
			return
		}
		staleStatus := s.attachSpeakerQueue(status)
		if status.Status == 1 {
			s.queueRestored = false // device confirmed playing; normal advance applies
		}
		a.persistQueueIfChanged(s)
		index, queueLen = s.speakerIndex, len(s.speakerQueue)
		desired = s.desiredLoopTypeLocked()
		stopped = s.speakerQueueStopped
		if index >= 0 && index < queueLen {
			fallbackDuration = s.speakerQueue[index].Duration
		}
		// Enforce the desired mode when the device reports a stale one
		// (e.g. list-loop left over from the official app). Throttled so
		// a device that ignores player_set_loop is not spammed.
		syncLoop := status.LoopType != desired && time.Since(s.speakerLoopSyncAt) > 5*time.Second
		if syncLoop {
			s.speakerLoopSyncAt = time.Now()
		}
		s.mu.Unlock()
		if syncLoop {
			if err := a.xiaomi.control(ctx, auth, device, "loop", desired); err != nil {
				log.Printf("mihome player_set_loop %d failed: %v", desired, err)
			}
		}
		if stopped {
			// Queue already ended. If the device is repeating a queued
			// song under its stale list-loop, pause it; if something
			// external is playing, clear the stopped state and let the
			// pending queue follow it.
			inQueue := false
			s.mu.Lock()
			if ctx.Err() != nil || s.watchGeneration != generation || s.auth != auth || s.state.Selected != device {
				s.mu.Unlock()
				return
			}
			for _, item := range s.speakerQueue {
				if status.AudioID != "" && item.AudioID == status.AudioID {
					inQueue = true
					break
				}
			}
			if status.Status == 1 && !inQueue {
				s.speakerQueueStopped = false
				s.speakerQueueFinished = false
				stopped = false
			}
			s.mu.Unlock()
			if stopped {
				if status.Status == 1 && inQueue {
					_ = a.xiaomi.control(ctx, auth, device, "pause", 0)
				}
				continue
			}
		}
		if staleStatus {
			continue // device still reporting previous song after dispatch
		}
		if !tracker.observe(status, fallbackDuration) {
			continue
		}
		// The desired mode decides, never the device-reported mode: in
		// sequential mode a device list-loop wrap is an end, not a
		// reason to dispatch the first song again.
		target := nextQueueTarget(index, queueLen, desired, pick)
		if target >= 0 {
			a.advanceSpeakerQueue(ctx, s, auth, device, target, desired)
			continue
		}
		if desired == loopSingle {
			continue // device repeats the current song itself
		}
		// Sequential queue finished: clear current/playing state and
		// pause the device in case it already wrapped/repeated the last
		// song under a stale list-loop mode.
		s.mu.Lock()
		if ctx.Err() == nil && s.watchGeneration == generation && s.auth == auth && s.state.Selected == device {
			s.finishSpeakerQueueLocked()
			a.persistQueueIfChanged(s)
			_ = a.xiaomi.control(ctx, auth, device, "pause", 0)
		}
		s.mu.Unlock()
		return
	}
}

// advanceSpeakerQueue resolves and dispatches target, skipping items that
// fail to resolve (marked failed in the playlist) and reporting via
// queueMessage. Returns true when a song was dispatched.
func (a *app) advanceSpeakerQueue(ctx context.Context, s *browserSession, auth *authorization, device string, target, loopType int) bool {
	tried := map[string]bool{}
	for target >= 0 {
		s.mu.Lock()
		if ctx.Err() != nil || s.auth != auth || s.state.Selected != device || target >= len(s.speakerQueue) {
			s.mu.Unlock()
			return false
		}
		if s.speakerQueue[target].QueueID == "" {
			s.speakerQueue[target].QueueID = randomHex(8)
		}
		item := s.speakerQueue[target]
		s.mu.Unlock()
		if tried[item.QueueID] {
			return false // every remaining song failed; do not cycle
		}
		tried[item.QueueID] = true
		if item.URL == "" {
			entry := songEntry{song: lxSong{ID: item.SongID, Name: item.Name, Singer: item.Artist, Album: item.Album}, raw: item.Raw, duration: item.Duration}
			quality := item.Quality
			if quality == "" {
				quality = "320k"
			}
			address, duration, err := a.resolveQueueEntry(ctx, entry, quality)
			if err != nil {
				if ctx.Err() != nil {
					return false
				}
				s.updateQueueItem(item.QueueID, func(q *queueItem) {
					q.Status = "failed"
					q.ResolveErr = "解析失败，点重试"
				})
				s.mu.Lock()
				if ctx.Err() != nil || s.auth != auth || s.state.Selected != device {
					s.mu.Unlock()
					return false
				}
				s.queueMessage = "自动下一曲解析失败，已跳过：" + item.Title
				queueLen := len(s.speakerQueue)
				s.mu.Unlock()
				if loopType == loopShuffle {
					// Pick another untried song from the full queue.
					s.mu.Lock()
					var pool []int
					for i, q := range s.speakerQueue {
						if !tried[q.QueueID] {
							pool = append(pool, i)
						}
					}
					s.mu.Unlock()
					if len(pool) == 0 {
						target = -1
					} else {
						target = pool[int(time.Now().UnixNano()%int64(len(pool)))]
					}
				} else {
					target = nextQueueTarget(target, queueLen, loopType, nil)
				}
				continue
			}
			item.URL = address
			item.Duration = duration
			item.Status = "ready"
			item.ResolveErr = ""
		}
		s.mu.Lock()
		if ctx.Err() != nil || s.auth != auth || s.state.Selected != device || target >= len(s.speakerQueue) ||
			s.speakerQueue[target].QueueID != item.QueueID {
			s.mu.Unlock()
			return false
		}
		s.speakerQueue[target].URL = item.URL
		s.speakerQueue[target].Duration = item.Duration
		s.speakerQueue[target].Status = "ready"
		s.speakerQueue[target].ResolveErr = ""
		err := a.dispatchSpeakerQueueLocked(ctx, s, auth, device, []queueItem{item})
		if err == nil {
			s.speakerIndex = target
			s.speakerAudioID = item.AudioID
			s.speakerDispatchAt = time.Now()
			s.speakerQueueStopped = false
			s.speakerQueueFinished = false
			s.queueMessage = "已自动播放下一曲：" + item.Title
			a.rememberRemote(item.AudioID, item.Title)
			if item.SongID != "" {
				a.rememberRemoteSong(item.AudioID, item.SongID)
			}
		} else {
			s.queueMessage = "自动下一曲下发失败：" + item.Title
		}
		a.persistQueueIfChanged(s)
		s.mu.Unlock()
		return err == nil
	}
	return false
}

// playModeEndpoint is the per-user play-mode SSOT (official values:
// 0 single, 1 list, 2 order, 3 shuffle). It works before MiHome login
// and for local playback; when a speaker is selected it also syncs
// player_set_loop to the device.
func (a *app) playModeEndpoint(w http.ResponseWriter, r *http.Request) {
	user, ok := a.currentUser(r)
	if !ok {
		rejected(w, http.StatusUnauthorized, "请先登录。")
		return
	}
	s := a.sessionForUser(r.Context(), user)
	if r.Method == http.MethodGet {
		s.mu.Lock()
		defer s.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"loopType": s.desiredLoopTypeLocked(), "known": s.speakerLoopKnown})
		return
	}
	var input struct {
		LoopType int `json:"loopType"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF || !validLoopType(input.LoopType) {
		rejected(w, http.StatusBadRequest, "播放模式只能是 0 到 3。")
		return
	}
	s.mu.Lock()
	s.setDesiredLoopTypeLocked(input.LoopType)
	a.mu.Lock()
	a.saveCredentials(s)
	a.mu.Unlock()
	synced := false
	if s.auth != nil && s.state.Selected != "" {
		synced = a.syncSpeakerLoopLocked(r.Context(), s, s.auth, s.state.Selected) == nil
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "loopType": input.LoopType, "known": true, "loopSynced": synced})
}
