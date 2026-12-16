package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

//go:embed index.html mihome.css mihome.js online.js icon.png
var web embed.FS

const sessionCookie = "tinggelizi_session"
const api = "/api/mihome"

type accountState struct {
	Revision       uint64    `json:"revision"`
	AuthGeneration uint64    `json:"authGeneration"`
	Stage          string    `json:"stage"`
	Message        string    `json:"message,omitempty"`
	Devices        []speaker `json:"devices"`
	Selected       string    `json:"selected,omitempty"`
	Expires        int64     `json:"expires,omitempty"`
	// Voice is the desired takeover switch (default on); VoiceRunning
	// reports whether the listener loop is actually running.
	Voice        bool   `json:"voice"`
	VoiceRunning bool   `json:"voiceRunning"`
	VoiceMessage string `json:"voiceMessage,omitempty"`
	// Older saved sessions contain only the short-lived serviceToken. They
	// remain usable for playback while a QR scan upgrades the long-lived grant.
	NetworkReauthRequired bool `json:"networkReauthRequired,omitempty"`
	Reauthorizing         bool `json:"reauthorizing,omitempty"`
	// Syncing: first device sync (or its early retries) has not settled;
	// UI shows loading instead of empty/error states.
	Syncing bool `json:"syncing,omitempty"`
}

type browserSession struct {
	owner               string // 听个栗子 username this MiHome account belongs to
	mu                  sync.Mutex
	lastAccess          time.Time // Protected by app.mu, not the per-session lock.
	lastStart, lastSync time.Time
	devicesSyncedAt     time.Time // last successful device_list snapshot
	syncFailures        int       // consecutive failed device syncs
	syncFailedAt        time.Time
	syncInFlight        bool
	// Playback-status evidence for the selected speaker: a failed status
	// poll must not leave a stale "online" on screen.
	playbackFailures   int
	playbackFailAt     time.Time
	playbackOKAt       time.Time
	playbackEvidenceID string
	lastRefreshAttempt time.Time
	cloudFailures      int
	cloudRetryAt       time.Time
	lastCloudLog       time.Time
	refreshDefinitive  bool // passToken definitively rejected; relogin only
	state              accountState
	qr                 *challenge
	auth               *authorization
	speakerQueue       []queueItem
	speakerIndex       int
	speakerAudioID     string
	speakerDispatchAt  time.Time // last dispatch; ignore stale device status briefly
	speakerSeekAt      time.Time // last confirmed seek command; its position is not stale
	speakerSeekPos     int64
	// Desired playback mode chosen in 听个栗子 (official device values:
	// 0 single, 1 list, 2 order, 3 shuffle). This is authoritative for the
	// server queue; the device may still report a stale mode (e.g. list
	// loop from the official app) until player_set_loop is applied.
	speakerLoopType       int
	speakerLoopKnown      bool
	speakerLoopSyncAt     time.Time
	speakerQueueStopped   bool // queue ended (order mode): no current song
	speakerQueueFinished  bool
	watchCancel           context.CancelFunc
	watchDone             chan struct{}
	queueMessage          string
	voiceCancel           context.CancelFunc
	voiceDesired          *bool  // nil = no saved choice, takeover defaults on
	credentialGeneration  uint64 // Protected by app.mu.
	watchGeneration       uint64 // Protected by s.mu; fences stale watcher cleanup.
	selectionGeneration   uint64 // Protected by s.mu; fences in-flight song resolution.
	reauthGeneration      uint64 // Protected by s.mu; fences QR creation canceled mid-flight.
	reauthStarting        bool   // Protected by s.mu.
	autoBindPending       bool   // fresh MiHome login/restore: bind unbound own speakers on first successful sync
	restoreRefreshPending bool   // restored serviceToken may be stale; refresh before first sync
	queueDeviceID         string // device speakerQueue belongs to (survives selectSpeaker clear)
	persistedQueue        *persistedSpeakerQueue
	persistedQueueSig     string
	queueRestored         bool // restored queue must reconcile before watcher auto-advances stopped pending
}

type app struct {
	host     string
	xiaomi   xiaomi
	mu       sync.Mutex
	sessions map[string]*browserSession
	media    *mediaStore
	base     string // LAN URL prefix the speaker can reach
	lanReady bool

	lxStore              *lxAddressStore
	lxSaved              bool // address came from the saved file / page, not the -lx default
	lx                   *lxClient
	lxMu                 sync.RWMutex // guards lx when the address is changed from the page
	lxPasswordDefault    string       // guarded by lxMu; env seed or saved file
	lxConfiguredFlag     bool         // guarded by lxMu; address known (saved/env/flag)
	lxProbeAt            time.Time
	lxProbeOK            bool
	songMu               sync.Mutex
	songs                map[string]songEntry
	entityMu             sync.Mutex
	entities             map[string]entityEntry
	remoteMu             sync.Mutex
	remoteTitles         map[string]string
	remoteRequests       map[string]time.Time
	remoteSongs          map[string]string
	remoteInfo           map[string]audioInfo
	credentials          credentialStore
	persistedByUser      map[string]*persistedCredentials // per-user MiHome sessions, SSOT on disk (encrypted)
	legacyPersisted      *persistedCredentials            // pre-per-user global session, first-claim migration
	credentialGeneration uint64
	selectedByUser       map[string]string // username -> selected device (may be shared, owner session controls)
	authMu               sync.Mutex
	userSessions         map[string]userSession // key: SHA-256(token), never raw token
	userSessionsLoaded   bool
	loginAttempts        map[string][]time.Time
	revokedSessions      map[string]time.Time // session hash -> tombstone expiry (auto-logout notice)
	bindingStore         *bindingStore
	favoritesStore       *favoritesStore
}

// Snapshot order is shared by account and queue responses. Microseconds fit
// exactly in JavaScript integers and seed a fresh process above cached pages.
var responseRevision = uint64(time.Now().UnixMicro())

func nextResponseRevision() uint64 { return atomic.AddUint64(&responseRevision, 1) }

func signedOut() accountState {
	return accountState{Revision: nextResponseRevision(), Stage: "signed_out", Devices: []speaker{}, Voice: true}
}

func (s *browserSession) accountSnapshot() accountState {
	state := s.state
	state.Revision = nextResponseRevision()
	state.Syncing = state.Stage == "connected" && !state.Reauthorizing &&
		(s.syncInFlight || (s.syncFailures < 3 && (s.devicesSyncedAt.IsZero() || s.syncFailures > 0)))
	if state.Syncing && len(state.Devices) == 0 {
		state.Message = ""
	}
	state.Devices = freshPresence(state.Devices, s.devicesSyncedAt, time.Now())
	return state
}

// Device presence is only trusted briefly. Past this age an "online"
// snapshot downgrades to unknown instead of being shown as fact; the
// state endpoint re-syncs well before expiry (see deviceSyncStale).
const (
	deviceSyncInterval = 30 * time.Second
	presenceTTL        = 90 * time.Second
)

// freshPresence is the single snapshot gate for presence + network
// details: IP/SSID/signal are only live while the speaker is online.
// Xiaomi's device list keeps serving the last-known values after a
// speaker drops off, so anything not online (offline, unknown, or an
// online snapshot past its TTL) has them cleared here instead of
// being shown as current. MAC is identity, not live state, and stays.
// The cached slice is never mutated; internal sync logic still sees
// the raw fields.
func freshPresence(devices []speaker, syncedAt, now time.Time) []speaker {
	if len(devices) == 0 {
		return devices
	}
	stale := syncedAt.IsZero() || now.Sub(syncedAt) > presenceTTL
	needsCopy := false
	for _, d := range devices {
		presence := d.Presence
		if stale && presence == "online" {
			presence = ""
		}
		if presence != d.Presence || (presence != "online" && (d.IP != "" || d.SSID != "" || d.Signal != "")) {
			needsCopy = true
			break
		}
	}
	if !needsCopy {
		return devices
	}
	out := append([]speaker(nil), devices...)
	for i := range out {
		if stale && out[i].Presence == "online" {
			out[i].Presence = ""
		}
		if out[i].Presence != "online" {
			out[i].IP, out[i].SSID, out[i].Signal = "", "", ""
		}
	}
	return out
}

// deviceSyncStale: state polls re-sync the device list at most every
// deviceSyncInterval, so presence tracks reality without a manual refresh.
func (s *browserSession) deviceSyncStale(now time.Time) bool {
	if s.auth == nil || s.state.Stage != "connected" || s.state.Reauthorizing {
		return false
	}
	if s.syncFailures > 0 {
		// Early retries settle the initial sync in seconds instead of
		// leaving an empty/error page until the 30s cadence.
		delay := 3 * time.Second << min(s.syncFailures-1, 3)
		return now.Sub(s.syncFailedAt) >= delay
	}
	return now.Sub(s.lastSync) >= deviceSyncInterval
}

func (s *browserSession) setPresence(id, presence string) {
	for i := range s.state.Devices {
		if s.state.Devices[i].ID == id {
			s.state.Devices[i].Presence = presence
		}
	}
}

// markPlaybackOK: a successful status poll proves the speaker is online.
func (s *browserSession) markPlaybackOK(id string, now time.Time) {
	s.playbackFailures, s.playbackEvidenceID, s.playbackOKAt = 0, id, now
	s.setPresence(id, "online")
}

// markPlaybackFailure: cloud failure is not speaker-offline evidence.
// Presence becomes unknown; only explicit device_list evidence is offline.
func (s *browserSession) markPlaybackFailure(id string, now time.Time) {
	if s.playbackEvidenceID != id || now.Sub(s.playbackFailAt) > 2*time.Minute {
		s.playbackFailures = 0
	}
	s.playbackEvidenceID, s.playbackFailAt = id, now
	s.playbackFailures++
	s.setPresence(id, "")
}

// applyPlaybackEvidence reconciles a fresh device_list snapshot with
// recent status-poll evidence for the selected speaker: Mina presence
// lags reality, so recent failures keep it offline/unknown and a recent
// success keeps it online when the list reports nothing.
func (s *browserSession) applyPlaybackEvidence(devices []speaker, now time.Time) {
	for i := range devices {
		if devices[i].ID != s.playbackEvidenceID {
			continue
		}
		switch {
		case s.playbackFailures >= 1 && now.Sub(s.playbackFailAt) <= time.Minute:
			devices[i].Presence = ""
		case devices[i].Presence == "" && !s.playbackOKAt.IsZero() && now.Sub(s.playbackOKAt) <= presenceTTL:
			devices[i].Presence = "online"
		}
	}
}

func (a *app) clearCredentials() {
	a.persistedByUser = map[string]*persistedCredentials{}
	a.legacyPersisted = nil
	if a.credentials != nil {
		if err := a.credentials.Clear(); err != nil {
			log.Printf("mihome credential clear failed: %v", err)
		}
	}
}

// clearCredentialsFor clears only this account owner's saved session.
func (a *app) clearCredentialsFor(s *browserSession) {
	if a.persistedByUser != nil {
		if entry := a.persistedByUser[s.owner]; entry != nil && entry.LoopType != nil {
			a.persistedByUser[s.owner] = &persistedCredentials{Version: 1, Owner: s.owner, LoopType: entry.LoopType}
		} else {
			delete(a.persistedByUser, s.owner)
		}
	}
	if err := saveCredentialsMap(a.credentials, a.persistedByUser); err != nil {
		log.Printf("mihome credential clear failed: %v", err)
	}
}

// Caller holds a.mu.
func (a *app) saveCredentials(s *browserSession) {
	if s.owner == "" {
		return
	}
	if s.auth == nil {
		// Play mode is per-user SSOT even before MiHome login: persist it
		// in the same per-user record without inventing a MiHome session.
		if !s.speakerLoopKnown || !validLoopType(s.speakerLoopType) {
			return
		}
		if a.persistedByUser == nil {
			a.persistedByUser = map[string]*persistedCredentials{}
		}
		entry := a.persistedByUser[s.owner]
		if entry == nil {
			entry = &persistedCredentials{Version: 1, Owner: s.owner}
			a.persistedByUser[s.owner] = entry
		}
		loop := s.speakerLoopType
		entry.LoopType = &loop
		if err := saveCredentialsMap(a.credentials, a.persistedByUser); err != nil {
			log.Printf("play mode save failed: %v", err)
		}
		return
	}
	next := &persistedCredentials{Version: 1, Owner: s.owner, DeviceID: s.auth.deviceID, UserID: s.auth.userID, ServiceToken: s.auth.serviceToken,
		PassToken: s.auth.passToken, CUserID: s.auth.cUserID, Selected: s.state.Selected, Voice: cloneBool(s.voiceDesired)}
	if !s.auth.expiresAt.IsZero() {
		next.ExpiresAt = s.auth.expiresAt.Unix()
	}
	if s.speakerLoopKnown && validLoopType(s.speakerLoopType) {
		loop := s.speakerLoopType
		next.LoopType = &loop
	}
	next.Queue = s.snapshotPersistedQueue()
	if a.persistedByUser == nil {
		a.persistedByUser = map[string]*persistedCredentials{}
	}
	previous := a.persistedByUser[s.owner]
	a.persistedByUser[s.owner] = next
	if err := saveCredentialsMap(a.credentials, a.persistedByUser); err != nil {
		log.Printf("mihome credential save failed: %v", err)
		a.persistedByUser[s.owner] = previous
	}
}

// Caller holds a.mu. A completed QR request may outlive logout or eviction;
// it must not claim the credential snapshot after its session was removed.
func (a *app) containsSession(s *browserSession) bool {
	for _, current := range a.sessions {
		if current == s {
			return true
		}
	}
	return false
}

// restoreAccount builds one user's MiHome account from saved credentials.
// Caller holds a.mu.
func (a *app) restoreAccount(ctx context.Context, owner string, credentials *persistedCredentials) *browserSession {
	s := &browserSession{
		owner:                owner,
		lastAccess:           time.Now(),
		credentialGeneration: a.credentialGeneration,
		auth: &authorization{deviceID: credentials.DeviceID, userID: credentials.UserID, serviceToken: credentials.ServiceToken,
			passToken: credentials.PassToken, cUserID: credentials.CUserID, expiresAt: time.Unix(credentials.ExpiresAt, 0)},
		state:        accountState{AuthGeneration: 1, Stage: "connected", Devices: []speaker{}, Selected: credentials.Selected, Voice: credentials.Voice == nil || *credentials.Voice},
		voiceDesired: cloneBool(credentials.Voice),
	}
	if credentials.LoopType != nil && validLoopType(*credentials.LoopType) {
		s.speakerLoopType, s.speakerLoopKnown = *credentials.LoopType, true
	}
	for _, d := range a.bindings().placeholders() {
		if b, ok := a.bindings().get(d.ID); ok && b.Owner == owner {
			s.state.Devices = append(s.state.Devices, d)
		}
	}
	if credentials.PassToken == "" {
		s.state.NetworkReauthRequired = true
	}
	if credentials.Queue != nil {
		s.persistedQueue = credentials.Queue
		if credentials.Queue.DeviceID != "" && credentials.Queue.DeviceID == credentials.Selected {
			s.restorePersistedQueue(credentials.Queue)
		}
	}
	a.sessions[owner] = s
	s.autoBindPending = true
	s.restoreRefreshPending = credentials.PassToken != ""
	// Cached bound speakers/queue are already seeded; sync in background
	// with automatic retries so the list appears immediately and a stale
	// token/cloud blip recovers without manual refresh clicks.
	s.mu.Lock()
	a.syncSpeakersAsync(s)
	s.mu.Unlock()
	return s
}

// sessionForUser returns the logged-in user's own MiHome account, restoring
// their saved session or claiming the legacy global session when eligible:
// admin, a binding owner/shared user, or the first user when nothing is
// bound yet (first binder). Others get a fresh account and scan their own.
func (a *app) sessionForUser(ctx context.Context, user userIdentity) *browserSession {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.sessions == nil {
		a.sessions = map[string]*browserSession{}
	}
	if s := a.sessions[user.Name]; s != nil {
		s.lastAccess = time.Now()
		return s
	}
	if cred := a.persistedByUser[user.Name]; cred != nil && cred.ServiceToken != "" {
		return a.restoreAccount(ctx, user.Name, cred)
	}
	if a.legacyPersisted != nil && (user.Admin || !a.bindings().any()) {
		cred := a.legacyPersisted
		a.legacyPersisted = nil
		return a.restoreAccount(ctx, user.Name, cred)
	}
	s := &browserSession{owner: user.Name, lastAccess: time.Now(), state: signedOut(), credentialGeneration: a.credentialGeneration}
	if cred := a.persistedByUser[user.Name]; cred != nil && cred.LoopType != nil && validLoopType(*cred.LoopType) {
		s.speakerLoopType, s.speakerLoopKnown = *cred.LoopType, true
	}
	a.sessions[user.Name] = s
	return s
}

// sessionForOwner returns a binding owner's account (restoring if saved),
// for shared-user control through the owner's MiHome session.
func (a *app) sessionForOwner(ctx context.Context, owner string) *browserSession {
	if owner == "" {
		return nil
	}
	return a.sessionForUser(ctx, userIdentity{Name: owner})
}

// targetSession resolves which MiHome account controls a device: the
// binding owner's, or the user's own for unbound/own devices.
func (a *app) targetSession(ctx context.Context, user userIdentity, deviceID string) *browserSession {
	if b, ok := a.bindings().get(deviceID); ok && b.Owner != "" && b.Owner != user.Name {
		return a.sessionForOwner(ctx, b.Owner)
	}
	return a.sessionForUser(ctx, user)
}

func (a *app) selectedDevice(user userIdentity) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if id := a.selectedByUser[user.Name]; id != "" && a.canAccess(user, id) {
		return id
	}
	return ""
}

// effectiveSelectedDevice falls back to the user's own session selection
// (legacy/restored sessions selected before per-user selection existed).
func (a *app) effectiveSelectedDevice(ctx context.Context, user userIdentity) string {
	if id := a.selectedDevice(user); id != "" {
		return id
	}
	own := a.sessionForUser(ctx, user)
	own.mu.Lock()
	id := own.state.Selected
	own.mu.Unlock()
	if id != "" && a.canAccess(user, id) {
		a.setSelectedDevice(user, id)
		return id
	}
	return ""
}

func (a *app) setSelectedDevice(user userIdentity, deviceID string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.selectedByUser == nil {
		a.selectedByUser = map[string]string{}
	}
	a.selectedByUser[user.Name] = deviceID
}

// logoutMiHome clears only this user's MiHome account.
func (a *app) logoutMiHome(w http.ResponseWriter, user userIdentity, s *browserSession) {
	s.mu.Lock()
	s.reset("signed_out", "")
	s.mu.Unlock()
	a.mu.Lock()
	a.clearCredentialsFor(s)
	if a.selectedByUser != nil {
		delete(a.selectedByUser, user.Name)
	}
	a.mu.Unlock()
	writeJSON(w, http.StatusOK, signedOut())
}

func (s *browserSession) reset(stage, message string) {
	s.reauthGeneration++
	s.reauthStarting = false
	s.selectSpeaker("")
	s.qr, s.auth = nil, nil
	s.speakerLoopType, s.speakerLoopKnown = loopOrder, false
	s.state = signedOut()
	s.state.Voice = s.voiceWanted()
	s.state.Stage, s.state.Message = stage, message
}

// finishReauthorization abandons only the QR upgrade attempt; the current
// authorization, selection and queue remain live.
func (s *browserSession) finishReauthorization(message string) {
	s.reauthGeneration++
	s.reauthStarting = false
	s.qr = nil
	if s.auth == nil {
		s.reset("expired", expiredMessage)
		return
	}
	s.state.Reauthorizing = false
	s.state.Expires = 0
	s.state.Message = message
	s.state.Stage = "connected"
}

// The selected device owns the queue, its watcher and the voice listener.
// Caller holds s.mu (or is initializing an unpublished restored session).
func (s *browserSession) selectSpeaker(id string) {
	s.selectionGeneration++
	s.stopQueueWatcher()
	s.stopVoiceLoop()
	s.speakerQueue, s.speakerIndex, s.speakerAudioID = nil, -1, ""
	s.speakerDispatchAt, s.speakerLoopSyncAt = time.Time{}, time.Time{}
	s.speakerQueueStopped, s.speakerQueueFinished = false, false
	s.queueMessage, s.state.VoiceMessage = "", ""
	s.queueRestored = false
	s.state.Selected = id
}

const expiredMessage = "米家登录已失效，请重新扫码登录。"

func (a *app) finishSpeakerSync(s *browserSession) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if s.credentialGeneration != a.credentialGeneration {
		return
	}
	if s.auth == nil {
		a.clearCredentialsFor(s)
	} else {
		a.saveCredentials(s)
	}
}

// refreshAuth exchanges the persisted passToken for a fresh serviceToken
// (songloft-plugin-miot relogin/refreshToken). The authorization pointer is
// mutated in place so voice/queue loops holding it keep working. Returns
// (kept, definitive): kept=true means the session must not be dropped
// (refreshed, or transient failure worth retrying); definitive=true means
// the grant itself is dead and only re-scanning helps. Caller holds s.mu.
func (a *app) refreshAuth(ctx context.Context, s *browserSession) (kept, definitive bool) {
	return a.refreshAuthForce(ctx, s, false)
}
func (a *app) refreshAuthForce(ctx context.Context, s *browserSession, force bool) (kept, definitive bool) {
	if s.auth == nil || s.auth.passToken == "" {
		return false, true
	}
	if s.refreshDefinitive {
		return false, true
	}
	if (!force && time.Since(s.lastRefreshAttempt) < time.Minute) ||
		(force && !s.lastRefreshAttempt.IsZero() && time.Since(s.lastRefreshAttempt) < 60*time.Second) {
		return true, false // avoid hammering passToken exchange on every failed read
	}
	s.lastRefreshAttempt = time.Now()
	fresh, err := a.xiaomi.refresh(ctx, s.auth)
	if err != nil {
		if errors.Is(err, errExpired) {
			s.refreshDefinitive = true
			log.Printf("mihome passToken refresh rejected; login truly expired")
			return false, true
		}
		s.cloudFailed()
		s.logCloud("passToken refresh", err)
		return true, false
	}
	s.refreshDefinitive = false
	s.cloudOK()
	s.auth.serviceToken, s.auth.userID, s.auth.expiresAt = fresh.serviceToken, fresh.userID, fresh.expiresAt
	// restoreSession runs under a.mu and saves right after sync; don't
	// deadlock re-acquiring it here.
	if a.mu.TryLock() {
		a.saveCredentials(s)
		a.mu.Unlock()
	}
	return true, false
}

// cloudBackoff: Xiaomi rate-limits/risk-controls hammered accounts and
// then every read returns generic unavailable (xiaomusic polls sparingly
// and cools down 30-60s after login). One shared breaker per session.
func (s *browserSession) cloudBlocked() bool { return time.Now().Before(s.cloudRetryAt) }
func (s *browserSession) cloudFailed() {
	s.cloudFailures++
	delay := time.Duration(1<<min(s.cloudFailures, 6)) * time.Second
	if delay > 60*time.Second {
		delay = 60 * time.Second
	}
	s.cloudRetryAt = time.Now().Add(delay)
}
func (s *browserSession) cloudOK() { s.cloudFailures = 0; s.cloudRetryAt = time.Time{} }
func (s *browserSession) logCloud(kind string, err error) {
	if time.Since(s.lastCloudLog) < time.Minute {
		return
	}
	s.lastCloudLog = time.Now()
	log.Printf("mihome %s failed: %v (backoff %s)", kind, err, time.Until(s.cloudRetryAt).Round(time.Second))
}

// expireSession handles an errExpired from upstream: refresh first, and
// only clear credentials + reset when the grant is definitively dead.
// Returns true when the session was kept (caller should ask to retry).
func (a *app) expireSession(ctx context.Context, s *browserSession) bool {
	if s.auth != nil && s.auth.passToken == "" {
		// Preserve the session snapshot when only the short-lived service
		// token remains. The UI can still show the selected device and offer
		// an in-place QR upgrade instead of throwing the account away.
		s.state.NetworkReauthRequired = true
		s.state.Message = "登录授权已失效。"
		return true
	}
	if kept, _ := a.refreshAuth(ctx, s); kept {
		return true
	}
	a.mu.Lock()
	a.clearCredentialsFor(s)
	a.mu.Unlock()
	s.reset("expired", expiredMessage)
	return false
}

const retryAfterRefresh = "登录已自动续期，请重试。"

// syncSpeakersAsync refreshes in background; caller holds s.mu and the
// snapshot returned to the page already carries cached bound speakers.
func (a *app) syncSpeakersAsync(s *browserSession) {
	if s.syncInFlight || s.auth == nil {
		return
	}
	s.syncInFlight = true
	auth := s.auth
	go func() {
		for attempt := 0; ; attempt++ {
			s.mu.Lock()
			if s.auth != auth || s.state.Stage != "connected" {
				s.syncInFlight = false
				s.mu.Unlock()
				return
			}
			ok := a.syncSpeakers(context.Background(), s)
			if s.auth != nil {
				a.maybeStartVoice(s)
			}
			a.finishSpeakerSync(s)
			// Startup/cloud recovery: retry quickly a few times instead of
			// waiting for state polls or manual refresh. After that the
			// normal 30s state cadence takes over.
			if ok || s.auth == nil || attempt >= 7 {
				s.syncInFlight = false
				s.mu.Unlock()
				return
			}
			s.mu.Unlock()
			delay := 2 * time.Second << min(attempt, 5)
			if delay > 60*time.Second {
				delay = 60 * time.Second
			}
			time.Sleep(delay)
		}
	}()
}

func (a *app) syncSpeakers(ctx context.Context, s *browserSession) bool {
	if s.auth == nil {
		return false
	}
	s.lastSync = time.Now()
	if s.restoreRefreshPending {
		s.restoreRefreshPending = false
		// Persisted serviceToken may have expired while the process was
		// down even if ExpiresAt looks fine; exchange passToken first so
		// the first device/playback reads do not flash unknown/no song.
		a.refreshAuthForce(ctx, s, true)
	}
	// Proactive refresh before the ~12h serviceToken expiry (plugin
	// refreshes on a 2h timer when near expiry).
	if s.auth != nil && s.auth.passToken != "" &&
		(s.auth.serviceToken == "" || (!s.auth.expiresAt.IsZero() && time.Until(s.auth.expiresAt) < 3*time.Hour)) {
		a.refreshAuth(ctx, s)
	}
	devices, err := a.xiaomi.speakers(ctx, s.auth)
	if err != nil && s.auth.passToken != "" {
		// A stale serviceToken can surface as generic provider failure,
		// not only 401. Exchange passToken once and retry the read.
		if kept, definitive := a.refreshAuthForce(ctx, s, true); kept && !definitive {
			devices, err = a.xiaomi.speakers(ctx, s.auth)
		}
	}
	if errors.Is(err, errExpired) {
		if s.auth != nil && s.auth.passToken == "" {
			s.state.NetworkReauthRequired = true
			s.state.Message = "登录授权已失效。"
			return false
		}
		if kept, _ := a.refreshAuth(ctx, s); kept {
			s.state.Message = "登录续期中。"
			s.syncFailures++
			s.syncFailedAt = time.Now()
			return false
		}
		if s.state.Reauthorizing {
			// A completed QR upgrade may temporarily fail to read devices.
			// Keep the active target and queue until a successful snapshot
			// confirms whether that device is still present.
			s.state.Message = "设备信息读取失败。"
			return false
		}
		s.reset("expired", expiredMessage)
		return false
	}
	if err != nil {
		s.syncFailures++
		s.syncFailedAt = time.Now()
		s.cloudFailed()
		s.logCloud("device_list", err)
		s.state.Message = "小米服务暂时不可用，正在自动重试。"
		// Keep cached/bound speakers visible offline; presence expires
		// instead of staying "online" forever.
		s.state.Devices = freshPresence(s.state.Devices, s.devicesSyncedAt, time.Now())
		seen := map[string]bool{}
		for _, d := range s.state.Devices {
			seen[d.ID] = true
		}
		for _, d := range a.bindings().placeholders() {
			if b, ok := a.bindings().get(d.ID); ok && b.Owner == s.owner && !seen[d.ID] {
				s.state.Devices = append(s.state.Devices, d)
			}
		}
		return false
	}
	s.applyPlaybackEvidence(devices, time.Now())
	a.bindings().remember(devices)
	s.state.Devices = devices
	s.devicesSyncedAt = time.Now()
	s.syncFailures = 0
	s.cloudOK()
	s.state.Message = ""
	s.state.NetworkReauthRequired = s.auth != nil && s.auth.passToken == "" && missingSpeakerNetwork(devices)
	if s.autoBindPending {
		// MiHome login (fresh QR or restored session): speakers in this
		// account auto-bind to its owner, unbound ones only, default
		// unshared. Cleared after the first successful sync so an
		// explicit unbind is not undone by a later refresh.
		s.autoBindPending = false
		a.autoBindOwnSpeakers(s)
	}
	for _, d := range devices {
		if d.ID == s.state.Selected {
			return true
		}
	}
	if s.state.Selected != "" {
		s.selectSpeaker("")
	}
	return true
}

func missingSpeakerNetwork(devices []speaker) bool {
	for _, device := range devices {
		if device.IP == "" || device.SSID == "" || device.Signal == "" {
			return true
		}
	}
	return false
}

func (a *app) endpoint(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, ok := a.requireUser(w, r)
		if !ok {
			return
		}
		// Per-user MiHome: every logged-in user scans/manages their own
		// MiHome account; speaker use is checked against bindings.
		s := a.sessionForUser(r.Context(), user)
		if action == "logout" {
			a.logoutMiHome(w, user, s)
			return
		}
		if action == "refresh" {
			// Manual refresh queues behind an in-flight startup sync
			// instead of 409ing; one click waits and then re-syncs.
			s.mu.Lock()
		} else if !s.mu.TryLock() {
			rejected(w, 409, "正在处理，请稍后再试。")
			return
		}
		locked := true
		defer func() {
			if locked {
				s.mu.Unlock()
			}
		}()
		if s.qr != nil && !time.Now().Before(s.qr.expires) {
			if s.state.Reauthorizing {
				s.finishReauthorization("二维码已过期。")
			} else {
				s.reset("expired", expiredMessage)
			}
		}
		switch action {
		case "start":
			if s.qr != nil || s.auth != nil {
				break
			}
			if time.Since(s.lastStart) < 2*time.Second {
				rejected(w, 429, "请稍后再获取二维码。")
				return
			}
			s.lastStart = time.Now()
			qr, err := a.xiaomi.begin(r.Context())
			if err != nil {
				log.Printf("mihome start failed: %v", err)
				s.reset("error", "二维码获取失败。")
				break
			}
			s.qr = qr
			s.state = accountState{Stage: "waiting", Devices: []speaker{}, Expires: qr.expires.UnixMilli()}
		case "reauth":
			if s.auth == nil {
				rejected(w, http.StatusUnauthorized, "请先登录米家。")
				return
			}
			if s.state.Reauthorizing || s.reauthStarting {
				break
			}
			if time.Since(s.lastStart) < 2*time.Second {
				rejected(w, 429, "请稍后再获取二维码。")
				return
			}
			s.lastStart = time.Now()
			s.reauthGeneration++
			generation := s.reauthGeneration
			s.reauthStarting = true
			// QR setup is a network round trip. Release the session lock so
			// the current speaker remains controllable while the image loads.
			s.mu.Unlock()
			locked = false
			qr, err := a.xiaomi.begin(r.Context())
			s.mu.Lock()
			locked = true
			if generation != s.reauthGeneration {
				break
			}
			s.reauthStarting = false
			a.mu.Lock()
			active := a.containsSession(s)
			a.mu.Unlock()
			if !active {
				s.reset("signed_out", "本机会话已结束，请重新登录。")
				writeJSON(w, http.StatusOK, s.snapshotFor(a, user))
				return
			}
			if s.auth == nil || s.state.Stage != "connected" {
				break
			}
			if err != nil {
				log.Printf("mihome reauth start failed: %v", err)
				s.state.Message = "二维码获取失败。"
				break
			}
			s.qr = qr
			s.state.Reauthorizing = true
			s.state.Expires = qr.expires.UnixMilli()
			s.state.Message = ""
		case "cancel-reauth":
			if !s.state.Reauthorizing && !s.reauthStarting {
				rejected(w, http.StatusConflict, "无授权更新。")
				return
			}
			s.finishReauthorization("授权更新已取消。")
		case "qr":
			if s.qr == nil {
				rejected(w, 404, "二维码已过期。")
				return
			}
			w.Header().Set("Content-Type", s.qr.imageType)
			_, _ = w.Write(s.qr.image)
			return
		case "poll":
			if s.qr == nil || s.qr.polling || time.Since(s.qr.lastPoll) < time.Second {
				break
			}
			challenge := s.qr
			reauthorizing := s.state.Reauthorizing
			challenge.lastPoll = time.Now()
			challenge.polling = true
			// Polling may wait for up to 25 seconds. It must not hold the
			// account lock, otherwise playback controls stall during QR scan.
			s.mu.Unlock()
			locked = false
			auth, err := a.xiaomi.poll(r.Context(), challenge)
			s.mu.Lock()
			locked = true
			if s.qr == challenge {
				challenge.polling = false
			}
			if r.Context().Err() != nil {
				return
			}
			a.mu.Lock()
			active := a.containsSession(s)
			a.mu.Unlock()
			if !active {
				s.reset("signed_out", "本机会话已结束，请重新登录。")
				writeJSON(w, http.StatusOK, s.snapshotFor(a, user))
				return
			}
			if s.qr != challenge || s.state.Reauthorizing != reauthorizing {
				writeJSON(w, http.StatusOK, s.snapshotFor(a, user))
				return
			}
			if errors.Is(err, errExpired) {
				if reauthorizing {
					s.finishReauthorization("二维码已过期。")
				} else {
					a.mu.Lock()
					a.clearCredentialsFor(s)
					a.mu.Unlock()
					s.reset("expired", expiredMessage)
				}
				break
			}
			if err != nil {
				log.Printf("mihome poll failed: %v", err)
				if reauthorizing {
					s.finishReauthorization("授权更新未完成。")
				} else {
					s.reset("error", "扫码登录未完成。")
				}
				break
			}
			if auth == nil {
				break
			}
			if reauthorizing && (s.auth == nil || auth.userID != s.auth.userID) {
				s.finishReauthorization("扫码账号不同。")
				break
			}
			a.mu.Lock()
			if !a.containsSession(s) {
				a.mu.Unlock()
				s.reset("signed_out", "本机会话已结束，请重新登录。")
				writeJSON(w, http.StatusOK, s.snapshotFor(a, user))
				return
			}
			a.mu.Unlock()
			authGeneration := s.state.AuthGeneration + 1
			s.qr = nil
			s.auth = auth
			s.lastRefreshAttempt = time.Time{}
			if reauthorizing {
				s.selectionGeneration++
				s.stopQueueWatcher()
				s.stopVoiceLoop()
				s.state.AuthGeneration = authGeneration
				s.state.Expires = 0
				s.state.NetworkReauthRequired = false
			} else {
				s.state = accountState{AuthGeneration: authGeneration, Stage: "connected", Devices: []speaker{}, Voice: s.voiceWanted()}
				s.autoBindPending = true
			}
			syncSpeakersOK := a.syncSpeakers(r.Context(), s)
			if reauthorizing {
				s.state.Reauthorizing = false
				if !syncSpeakersOK {
					s.state.Message = "设备信息读取失败。"
				}
				a.startQueueWatcherLocked(s)
			}
			a.maybeStartVoice(s)
			a.finishSpeakerSync(s)
		case "state":
			// Periodic device re-sync so online/offline tracks reality
			// (speaker unplugged, Wi-Fi dropped) without manual refresh.
			if s.deviceSyncStale(time.Now()) {
				a.syncSpeakersAsync(s)
			}
		case "refresh":
			if s.auth == nil {
				rejected(w, 401, "请先登录米家。")
				return
			}
			if time.Since(s.lastSync) >= time.Second || s.syncFailures > 0 {
				a.syncSpeakers(r.Context(), s)
				a.maybeStartVoice(s)
				a.finishSpeakerSync(s)
			}
		case "voice":
			device := a.selectedDevice(user)
			if b, bound := a.bindings().get(device); bound && b.Owner != user.Name && !user.Admin {
				rejected(w, http.StatusForbidden, "共享音箱的语音接管仅绑定者可开关。")
				return
			}
			if device != "" && !a.canAccess(user, device) {
				rejected(w, http.StatusForbidden, "当前音箱未共享给你。")
				return
			}
			if t := a.targetSession(r.Context(), user, device); t != s {
				// Shared speaker voice switch lives on the owner's account.
				t.mu.Lock()
				defer t.mu.Unlock()
				s = t
			}
			if s.auth == nil {
				rejected(w, 401, "请先登录米家。")
				return
			}
			var input struct {
				Enabled bool `json:"enabled"`
			}
			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
			decoder.DisallowUnknownFields()
			if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
				rejected(w, 400, "语音开关参数无效。")
				return
			}
			s.setVoiceDesired(input.Enabled)
			if input.Enabled {
				a.startVoice(s)
			} else {
				s.stopVoiceLoop()
				s.state.VoiceMessage = ""
			}
			s.syncVoiceState()
			a.mu.Lock()
			a.saveCredentials(s)
			a.mu.Unlock()
		case "select":
			var input struct {
				ID string `json:"id"`
			}
			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
			decoder.DisallowUnknownFields()
			if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
				rejected(w, 400, "设备选择无效。")
				return
			}
			if !a.canAccess(user, input.ID) {
				rejected(w, http.StatusForbidden, "音箱未共享给你。")
				return
			}
			// Shared speaker: select on the binding owner's MiHome account.
			target := a.targetSession(r.Context(), user, input.ID)
			if target != s {
				target.mu.Lock()
				defer target.mu.Unlock()
			}
			found := false
			for _, d := range target.state.Devices {
				if d.ID == input.ID {
					if target.state.Selected != d.ID {
						target.selectSpeaker(d.ID)
					}
					if target.voiceWanted() {
						a.startVoice(target)
					}
					a.mu.Lock()
					a.saveCredentials(target)
					a.mu.Unlock()
					found = true
					break
				}
			}
			if !found {
				rejected(w, 404, "这台设备不在当前账号的列表中。")
				return
			}
			a.setSelectedDevice(user, input.ID)
		}
		writeJSON(w, http.StatusOK, s.snapshotFor(a, user))
	}
}

func (a *app) mediaEndpoint(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, ok := a.requireUser(w, r)
		if !ok {
			return
		}
		device := a.effectiveSelectedDevice(r.Context(), user)
		s := a.targetSession(r.Context(), user, device)
		// Queue behind in-flight work instead of rejecting controls
		// with 409: a status poll must not eat a pause/seek.
		s.mu.Lock()
		locked := true
		defer func() {
			if locked {
				s.mu.Unlock()
			}
		}()
		if a.media == nil {
			rejected(w, http.StatusServiceUnavailable, "本地音乐目录未初始化。")
			return
		}
		if action != "tracks" {
			// Authorize the user's selected device (owner/shared/admin),
			// not whatever the owner session last selected: a shared
			// user has no own MiHome login and must control through the
			// binding owner's session.
			if device == "" {
				rejected(w, http.StatusConflict, "请先选择音箱。")
				return
			}
			if !a.canAccess(user, device) {
				rejected(w, http.StatusForbidden, "音箱未共享给你。")
				return
			}
			if s.state.Selected != device {
				s.selectSpeaker(device)
			}
		}
		if action != "tracks" && s.auth == nil {
			rejected(w, http.StatusUnauthorized, "请先登录米家。")
			return
		}
		switch action {
		case "tracks":
			tracks := a.media.refresh()
			writeJSON(w, http.StatusOK, map[string]any{"tracks": tracks, "base": a.base, "ready": a.lanReady})
			return
		case "playback":
			if s.state.Selected == "" {
				rejected(w, http.StatusConflict, "请先选择音箱。")
				return
			}
			if s.cloudBlocked() {
				rejected(w, http.StatusBadGateway, "小米服务暂时不可用，正在自动重试。")
				return
			}
			auth, selected := s.auth, s.state.Selected
			s.mu.Unlock()
			locked = false
			status, err := a.xiaomi.playbackStatus(r.Context(), auth, selected)
			if err != nil && auth.passToken != "" {
				s.mu.Lock()
				kept, definitive := a.refreshAuthForce(r.Context(), s, true)
				s.mu.Unlock()
				if kept && !definitive {
					status, err = a.xiaomi.playbackStatus(r.Context(), auth, selected)
				}
			}
			var titleErr error
			if err == nil {
				titleErr = a.populatePlaybackTitle(r.Context(), status, auth, selected)
			}
			s.mu.Lock()
			locked = true
			if s.auth != auth || s.state.Selected != selected {
				rejected(w, http.StatusConflict, "音箱选择已变化，请刷新后重试。")
				return
			}
			if errors.Is(err, errExpired) {
				if a.expireSession(r.Context(), s) {
					rejected(w, http.StatusServiceUnavailable, retryAfterRefresh)
				} else {
					rejected(w, http.StatusUnauthorized, expiredMessage)
				}
				return
			}
			if err != nil {
				s.cloudFailed()
				s.logCloud("playback", err)
				s.markPlaybackFailure(s.state.Selected, time.Now())
				rejected(w, http.StatusBadGateway, "读取音箱状态失败。")
				return
			}
			s.cloudOK()
			s.markPlaybackOK(s.state.Selected, time.Now())
			status.SelectedDevice = s.state.Selected
			if err := titleErr; errors.Is(err, errExpired) {
				if a.expireSession(r.Context(), s) {
					rejected(w, http.StatusServiceUnavailable, retryAfterRefresh)
				} else {
					rejected(w, http.StatusUnauthorized, expiredMessage)
				}
				return
			}
			s.attachSpeakerQueue(status)
			a.persistQueueIfChanged(s)
			a.startQueueWatcherLocked(s)
			writeJSON(w, http.StatusOK, status)
			return
		case "queue":
			var input struct {
				Action   string `json:"action"`
				Index    int    `json:"index"`
				QueueID  string `json:"queueId,omitempty"`
				DeviceID string `json:"deviceId,omitempty"`
			}
			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
			decoder.DisallowUnknownFields()
			if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
				rejected(w, http.StatusBadRequest, "队列指令无效。")
				return
			}
			if input.DeviceID != "" && input.DeviceID != s.state.Selected {
				rejected(w, http.StatusConflict, "音箱选择已变化，请刷新后重试。")
				return
			}
			if input.Action != "clear" {
				if input.QueueID == "" {
					rejected(w, http.StatusBadRequest, "队列操作无效。")
					return
				}
				input.Index = -1
				for index, item := range s.speakerQueue {
					if item.QueueID == input.QueueID {
						input.Index = index
						break
					}
				}
				if input.Index < 0 {
					rejected(w, http.StatusConflict, "队列已变化，请刷新后重试。")
					return
				}
			}
			switch input.Action {
			case "remove":
				if input.Index < 0 || input.Index >= len(s.speakerQueue) {
					rejected(w, http.StatusBadRequest, "队列序号超出范围。")
					return
				}
				if !s.speakerQueueStopped && input.Index == s.speakerIndex {
					rejected(w, http.StatusConflict, "正在播放，不能移除。")
					return
				}
				s.speakerQueue = append(s.speakerQueue[:input.Index], s.speakerQueue[input.Index+1:]...)
				if input.Index < s.speakerIndex {
					s.speakerIndex--
				}
			case "clear":
				// Keep the current song; drop only pending songs. A
				// finished queue has no current song, so clear it all.
				if s.speakerQueueStopped {
					s.speakerQueue, s.speakerIndex, s.speakerAudioID = nil, -1, ""
					s.speakerQueueStopped, s.speakerQueueFinished = false, false
				} else if s.speakerIndex >= 0 && s.speakerIndex < len(s.speakerQueue) {
					s.speakerQueue = s.speakerQueue[:s.speakerIndex+1]
				} else {
					s.speakerQueue, s.speakerIndex, s.speakerAudioID = nil, -1, ""
				}
			case "retry":
				if input.Index < 0 || input.Index >= len(s.speakerQueue) {
					rejected(w, http.StatusBadRequest, "队列序号超出范围。")
					return
				}
				item := s.speakerQueue[input.Index]
				if item.URL == "" && item.Raw != nil {
					s.speakerQueue[input.Index].Status = "pending"
					s.speakerQueue[input.Index].ResolveErr = ""
					defer a.resolveQueueItemBackground(s, s.speakerQueue[input.Index])
				}
			case "play":
				if s.state.Selected == "" {
					rejected(w, http.StatusConflict, "请先选择音箱。")
					return
				}
				if input.Index < 0 || input.Index >= len(s.speakerQueue) {
					rejected(w, http.StatusBadRequest, "队列序号超出范围。")
					return
				}
				if err := a.ensureQueueItemURL(r.Context(), s, input.Index); err != nil {
					log.Printf("mihome queue resolve failed: %v", err)
					rejected(w, http.StatusBadGateway, "解析失败。")
					return
				}
				item := s.speakerQueue[input.Index]
				if err := a.dispatchSpeakerQueueLocked(r.Context(), s, s.auth, s.state.Selected, []queueItem{item}); err != nil {
					if errors.Is(err, errExpired) {
						if a.expireSession(r.Context(), s) {
							rejected(w, http.StatusServiceUnavailable, retryAfterRefresh)
						} else {
							rejected(w, http.StatusUnauthorized, expiredMessage)
						}
						return
					}
					log.Printf("mihome queue play failed: %v", err)
					rejected(w, http.StatusBadGateway, "音箱没有接受这条播放指令，请稍后重试。")
					return
				}
				s.speakerIndex = input.Index
				s.speakerAudioID = item.AudioID
				s.speakerDispatchAt = time.Now()
				s.speakerQueueStopped, s.speakerQueueFinished = false, false
				a.rememberRemote(item.AudioID, item.Title)
			default:
				rejected(w, http.StatusBadRequest, "不支持的队列指令。")
				return
			}
			a.startQueueWatcherLocked(s)
			a.persistQueueIfChanged(s)
			payload := s.speakerQueuePayload()
			payload["ok"] = true
			writeJSON(w, http.StatusOK, payload)
			return
		case "control":
			if s.state.Selected == "" {
				rejected(w, http.StatusConflict, "请先选择音箱。")
				return
			}
			var input struct {
				Action   string `json:"action"`
				Value    int    `json:"value"`
				Seed     bool   `json:"seed,omitempty"`
				DeviceID string `json:"deviceId,omitempty"`
			}
			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
			decoder.DisallowUnknownFields()
			if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
				rejected(w, http.StatusBadRequest, "控制指令无效。")
				return
			}
			if input.DeviceID != "" && input.DeviceID != s.state.Selected {
				rejected(w, http.StatusConflict, "音箱选择已变化，请刷新后重试。")
				return
			}
			if input.Action == "volume" {
				if input.Value < 0 {
					input.Value = 0
				}
				if input.Value > 100 {
					input.Value = 100
				}
			}
			if input.Action == "seek" && (input.Value < 0 || input.Value > 86400000) {
				rejected(w, http.StatusBadRequest, "进度无效。")
				return
			}
			if input.Action == "loop" && (input.Value < 0 || input.Value > 3) {
				rejected(w, http.StatusBadRequest, "循环模式只能是 0 到 3。")
				return
			}
			switch input.Action {
			case "play", "pause", "next", "prev", "seek", "volume", "loop":
			default:
				rejected(w, http.StatusBadRequest, "不支持的控制指令。")
				return
			}
			if input.Action == "loop" {
				if input.Seed && s.speakerLoopKnown {
					payload := s.speakerQueuePayload()
					payload["ok"] = true
					payload["loopSeeded"] = false
					writeJSON(w, http.StatusOK, payload)
					return
				}
				// Tinggelizi's selected mode is authoritative for its
				// queue. Save it first, then sync the device; if the
				// sync fails the watcher retries and still honours the
				// mode, so sequential playback cannot wrap meanwhile.
				s.setDesiredLoopTypeLocked(input.Value)
				a.mu.Lock()
				a.saveCredentials(s)
				a.mu.Unlock()
				err := a.syncSpeakerLoopLocked(r.Context(), s, s.auth, s.state.Selected)
				if errors.Is(err, errExpired) {
					if a.expireSession(r.Context(), s) {
						rejected(w, http.StatusServiceUnavailable, retryAfterRefresh)
					} else {
						rejected(w, http.StatusUnauthorized, expiredMessage)
					}
					return
				}
				a.startQueueWatcherLocked(s)
				payload := s.speakerQueuePayload()
				payload["ok"] = true
				payload["loopSynced"] = err == nil
				if input.Seed {
					payload["loopSeeded"] = true
				}
				writeJSON(w, http.StatusOK, payload)
				return
			}
			var err error
			queueTarget := -1
			desiredLoop := s.desiredLoopTypeLocked()
			if (input.Action == "next" || input.Action == "prev") && len(s.speakerQueue) > 0 && s.speakerIndex >= 0 {
				direction := 1
				if input.Action == "prev" {
					direction = -1
				}
				queueTarget = manualQueueTarget(s.speakerIndex, len(s.speakerQueue), desiredLoop, direction, func(n int) int {
					return int(time.Now().UnixNano() % int64(n))
				})
				if queueTarget < 0 {
					// Sequential mode at a queue end: never delegate to
					// the device, whose stale list-loop would wrap or
					// repeat the single dispatched song.
					if input.Action == "next" {
						s.finishSpeakerQueueLocked()
						_ = a.xiaomi.control(r.Context(), s.auth, s.state.Selected, "pause", 0)
					} else {
						s.queueMessage = "已是队列第一首"
					}
					payload := s.speakerQueuePayload()
					payload["ok"] = true
					writeJSON(w, http.StatusOK, payload)
					return
				}
			} else if input.Action == "play" && s.speakerQueueFinished && len(s.speakerQueue) > 0 {
				queueTarget = 0 // replay the finished queue from the start
			} else if input.Action == "play" && s.speakerQueueStopped && s.speakerIndex+1 < len(s.speakerQueue) {
				queueTarget = s.speakerIndex + 1
			}
			if queueTarget >= 0 {
				if resolveErr := a.ensureQueueItemURL(r.Context(), s, queueTarget); resolveErr != nil {
					log.Printf("mihome queue resolve failed: %v", resolveErr)
					rejected(w, http.StatusBadGateway, "解析失败。")
					return
				}
				next := s.speakerQueue[queueTarget]
				err = a.dispatchSpeakerQueueLocked(r.Context(), s, s.auth, s.state.Selected, []queueItem{next})
				if err == nil {
					s.speakerIndex = queueTarget
					s.speakerAudioID = next.AudioID
					s.speakerDispatchAt = time.Now()
					s.speakerQueueStopped, s.speakerQueueFinished = false, false
					a.rememberRemote(next.AudioID, next.Title)
				}
			} else {
				// Play/pause/seek/volume are single ubus round trips;
				// don't hold the session lock across the network so a
				// status poll (or a second control) isn't stalled.
				auth, selected := s.auth, s.state.Selected
				s.mu.Unlock()
				locked = false
				err = a.xiaomi.control(r.Context(), auth, selected, input.Action, input.Value)
				s.mu.Lock()
				locked = true
			}
			if errors.Is(err, errExpired) {
				if a.expireSession(r.Context(), s) {
					rejected(w, http.StatusServiceUnavailable, retryAfterRefresh)
				} else {
					rejected(w, http.StatusUnauthorized, expiredMessage)
				}
				return
			}
			if err != nil {
				log.Printf("mihome control %s failed: %v", input.Action, err)
				rejected(w, http.StatusBadGateway, "音箱没有确认这条指令，请稍后重试。")
				return
			}
			if input.Action == "seek" {
				s.speakerSeekAt, s.speakerSeekPos = time.Now(), int64(input.Value)
			}
			a.startQueueWatcherLocked(s)
			a.persistQueueIfChanged(s)
			payload := s.speakerQueuePayload()
			payload["ok"] = true
			writeJSON(w, http.StatusOK, payload)
			return
		case "play":
			if s.state.Selected == "" {
				rejected(w, http.StatusConflict, "请先选择音箱。")
				return
			}
			var input struct {
				Index    int    `json:"index"`
				DeviceID string `json:"deviceId"`
			}
			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
			decoder.DisallowUnknownFields()
			if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF {
				rejected(w, http.StatusBadRequest, "曲目序号无效。")
				return
			}
			if input.DeviceID != "" && input.DeviceID != s.state.Selected {
				rejected(w, http.StatusConflict, "音箱选择已变化，请刷新后重试。")
				return
			}
			if a.base == "" || !a.lanReady {
				rejected(w, http.StatusConflict, "音箱访问地址未就绪。")
				return
			}
			tracks := a.media.refresh()
			if input.Index < 0 || input.Index >= len(tracks) {
				rejected(w, http.StatusBadRequest, "曲目序号超出范围。")
				return
			}
			items := make([]queueItem, 0, len(tracks)-input.Index)
			for i := input.Index; i < len(tracks); i++ {
				item, ok := a.media.urlFor(a.base, i)
				if !ok {
					continue
				}
				items = append(items, item)
			}
			err := a.dispatchSpeakerQueueLocked(r.Context(), s, s.auth, s.state.Selected, items)
			if errors.Is(err, errExpired) {
				if a.expireSession(r.Context(), s) {
					rejected(w, http.StatusServiceUnavailable, retryAfterRefresh)
				} else {
					rejected(w, http.StatusUnauthorized, expiredMessage)
				}
				return
			}
			if err != nil {
				log.Printf("mihome play failed: %v", err)
				rejected(w, http.StatusBadGateway, "音箱没有接受播放指令，请稍后重试。")
				return
			}
			s.speakerQueue = items
			s.queueDeviceID = s.state.Selected
			s.queueRestored = false
			s.speakerIndex = 0
			s.speakerAudioID = items[0].AudioID
			s.speakerDispatchAt = time.Now()
			s.speakerQueueStopped, s.speakerQueueFinished = false, false
			a.startQueueWatcherLocked(s)
			a.persistQueueIfChanged(s)
			payload := s.speakerQueuePayload()
			payload["ok"] = true
			payload["queued"] = len(items) - 1
			payload["title"] = tracks[input.Index].Name
			writeJSON(w, http.StatusOK, payload)
			return
		}
		rejected(w, http.StatusNotFound, "未知操作。")
	}
}

// tokenRefreshLoop proactively renews the serviceToken every 30 minutes
// when expiry is near, so background voice takeover never dies at the
// ~12h mark (plugin: 2h refresh timer + passToken relogin).
func (a *app) tokenRefreshLoop() {
	for {
		time.Sleep(30 * time.Minute)
		a.mu.Lock()
		sessions := make([]*browserSession, 0, len(a.sessions))
		for _, s := range a.sessions {
			sessions = append(sessions, s)
		}
		a.mu.Unlock()
		for _, s := range sessions {
			if !s.mu.TryLock() {
				continue
			}
			if s.auth != nil && s.auth.passToken != "" && !s.auth.expiresAt.IsZero() &&
				time.Until(s.auth.expiresAt) < 3*time.Hour {
				a.refreshAuth(context.Background(), s)
			}
			s.mu.Unlock()
		}
	}
}

func newApp(host string, provider xiaomi, media *mediaStore, lx *lxClient, lxPassword, base string, lanReady bool) http.Handler {
	return newAppWithStore(host, provider, media, lx, lxPassword, base, lanReady, nil)
}

func newAppWithStore(host string, provider xiaomi, media *mediaStore, lx *lxClient, lxPassword, base string, lanReady bool, credentials credentialStore) http.Handler {
	return newConfiguredApp(host, provider, media, lx, lxPassword, base, lanReady, credentials, nil)
}

func newConfiguredApp(host string, provider xiaomi, media *mediaStore, lx *lxClient, lxPassword, base string, lanReady bool, credentials credentialStore, lxStore *lxAddressStore) http.Handler {
	// Callers passing an explicit client count as configured (tests, embeds).
	return newBootstrapApp(host, provider, media, lx, lxPassword, base, lanReady, credentials, lxStore, lxBootstrap{addressExplicit: true})
}

func newBootstrapApp(host string, provider xiaomi, media *mediaStore, lx *lxClient, lxPassword, base string, lanReady bool, credentials credentialStore, lxStore *lxAddressStore, bootstrap lxBootstrap) http.Handler {
	a := &app{host: host, xiaomi: provider, sessions: map[string]*browserSession{}, media: media, base: base, lanReady: lanReady,
		lx: lx, lxPasswordDefault: lxPassword, songs: map[string]songEntry{}, remoteTitles: map[string]string{}, remoteRequests: map[string]time.Time{}, credentials: credentials, lxStore: lxStore}
	if saved, loadErr := lxStore.Load(); loadErr == nil && saved != "" {
		if savedClient, parseErr := newLXClient(saved); parseErr == nil {
			a.lx = savedClient
			a.lxSaved = true
		} else {
			log.Printf("已保存的洛雪地址无效，使用启动参数: %v", parseErr)
		}
	} else if loadErr != nil && !errors.Is(loadErr, os.ErrNotExist) {
		log.Printf("洛雪地址读取失败: %v", loadErr)
	}
	// Saved setup config wins over env/flag seeds (SSOT: data file > env >
	// default guess). Admin password is optional and only loaded if saved.
	if savedPassword, pwErr := lxStore.LoadPassword(); pwErr == nil && savedPassword != "" {
		a.lxPasswordDefault = savedPassword
	}
	a.lxConfiguredFlag = a.lxSaved || bootstrap.addressExplicit
	if a.lxConfiguredFlag && a.lx != nil {
		log.Printf("洛雪: %s", a.lx.base.String())
	} else {
		log.Printf("洛雪: 未配置")
	}
	byUser, legacy, err := loadCredentialsMap(credentials)
	if err != nil {
		log.Printf("mihome session unavailable: %v", err)
		a.clearCredentials()
	} else {
		a.persistedByUser = byUser
		a.legacyPersisted = legacy
		if len(byUser) > 0 || legacy != nil {
		}
	}
	go a.tokenRefreshLoop()
	mux := http.NewServeMux()
	for path, contentType := range map[string]string{
		"index.html": "text/html; charset=utf-8", "mihome.css": "text/css; charset=utf-8",
		"mihome.js": "text/javascript; charset=utf-8", "online.js": "text/javascript; charset=utf-8",
		"icon.png": "image/png",
	} {
		pattern := "/" + path
		if path == "index.html" {
			pattern = "/{$}"
		}
		asset, err := web.ReadFile(path)
		if err != nil {
			panic(err)
		}
		mux.HandleFunc("GET "+pattern, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", contentType)
			_, _ = w.Write(asset)
		})
	}
	// Favicon/app icon: user-chosen twin-chestnut Gemini earcups logo (icon.png,
	// embedded so the app stays a single binary).
	mux.HandleFunc("GET /favicon.ico", func(w http.ResponseWriter, r *http.Request) {
		icon, err := web.ReadFile("icon.png")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(icon)
	})
	for _, action := range []string{"state", "start", "reauth", "cancel-reauth", "qr", "poll", "refresh", "select", "voice", "logout"} {
		method := "POST"
		if action == "state" || action == "qr" {
			method = "GET"
		}
		mux.HandleFunc(method+" "+api+"/"+action, a.endpoint(action))
	}
	for _, action := range []string{"tracks", "playback"} {
		mux.HandleFunc("GET "+api+"/"+action, a.mediaEndpoint(action))
	}
	for _, action := range []string{"control", "play", "queue"} {
		mux.HandleFunc("POST "+api+"/"+action, a.mediaEndpoint(action))
	}
	mux.HandleFunc("GET "+api+"/songs", a.onlineEndpoint("songs"))
	mux.HandleFunc("GET "+api+"/discover", a.discoverSearch)
	mux.HandleFunc("GET "+api+"/artist", a.artistDetail)
	mux.HandleFunc("GET "+api+"/album", a.albumDetail)
	mux.HandleFunc("GET "+api+"/playlist-tags", a.playlistTags)
	mux.HandleFunc("GET "+api+"/playlists", a.playlists)
	mux.HandleFunc("GET "+api+"/playlist", a.playlistDetail)
	mux.HandleFunc("GET "+api+"/charts", a.chartBoards)
	mux.HandleFunc("GET "+api+"/chart", a.chartSongs)
	mux.HandleFunc("GET "+api+"/sources", a.onlineEndpoint("sources"))
	mux.HandleFunc("GET "+api+"/lyrics", a.lyrics)
	mux.HandleFunc("GET "+api+"/cover", a.cover)
	mux.HandleFunc("POST "+api+"/song", a.onlineEndpoint("song"))
	mux.HandleFunc("POST "+api+"/source/import", a.onlineEndpoint("import"))
	mux.HandleFunc("POST "+api+"/source/toggle", a.onlineEndpoint("toggle"))
	mux.HandleFunc("GET "+api+"/lx", a.lxEndpoint("address"))
	mux.HandleFunc("GET "+api+"/lx-status", a.lxEndpoint("status"))
	mux.HandleFunc("POST "+api+"/lx", a.lxEndpoint("set"))
	mux.HandleFunc("POST /api/setup/lx", a.setupLX)
	mux.HandleFunc("GET /api/auth/lx-status", a.authLXStatus)
	mux.HandleFunc("POST /api/auth/login", a.authLogin)
	mux.HandleFunc("POST /api/auth/admin-password", a.authAdminPassword)
	mux.HandleFunc("POST /api/auth/change-password", a.authChangePassword)
	mux.HandleFunc("POST /api/auth/logout", a.authLogout)
	mux.HandleFunc("GET /api/auth/me", a.authMe)
	mux.HandleFunc("GET /api/play-mode", a.playModeEndpoint)
	mux.HandleFunc("GET /api/favorites", a.favoritesEndpoint)
	mux.HandleFunc("POST /api/favorites", a.favoritesEndpoint)
	mux.HandleFunc("POST /api/play-mode", a.playModeEndpoint)
	mux.HandleFunc("GET /api/auth/users", a.authUsers)
	mux.HandleFunc("GET "+api+"/bindings", a.bindingsEndpoint)
	mux.HandleFunc("POST "+api+"/bindings", a.bindingsEndpoint)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self'; media-src 'self' blob: http: https:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		if r.URL.Path == "/healthz" {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("ok"))
			return
		}
		// a.host == "*" means LAN/Docker mode (-bind 0.0.0.0): any Host is
		// accepted, but API Origin must still match the request Host.
		effectiveHost := a.host
		if effectiveHost == "*" {
			effectiveHost = r.Host
		} else if r.Host != a.host {
			rejected(w, 403, "请使用本地启动地址访问。")
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			origin := r.Header.Get("Origin")
			site := r.Header.Get("Sec-Fetch-Site")
			if (origin != "" && origin != "http://"+effectiveHost && origin != "https://"+effectiveHost) || (r.Method == "POST" && origin != "http://"+effectiveHost && origin != "https://"+effectiveHost) || (site != "" && site != "same-origin" && site != "none") {
				rejected(w, 403, "禁止跨站请求。")
				return
			}
		}
		// First-run setup before login: without a configured lxserver
		// address no account can be validated, so every page is the setup
		// page and only setup/status/health/icon APIs are open.
		if !a.lxConfigured() {
			switch r.URL.Path {
			case "/healthz", "/icon.png", "/favicon.ico", "/api/setup/lx", "/api/auth/lx-status":
			default:
				if strings.HasPrefix(r.URL.Path, "/api/") {
					writeJSON(w, http.StatusConflict, map[string]any{"message": "洛雪服务尚未配置。", "needsSetup": true})
				} else {
					a.serveSetupPage(w)
				}
				return
			}
		} else {
			// Login required for everything except login/setup/health/icon.
			switch r.URL.Path {
			case "/healthz", "/icon.png", "/favicon.ico", "/api/auth/login", "/api/setup/lx", "/api/auth/lx-status", "/api/auth/me":
			default:
				if u, ok := a.currentUser(r); ok {
					r = r.WithContext(withUser(r.Context(), u))
				} else {
					if strings.HasPrefix(r.URL.Path, "/api/") {
						rejected(w, http.StatusUnauthorized, "请先登录。")
					} else {
						serveLoginPage(w)
					}
					return
				}
			}
		}
		mux.ServeHTTP(w, r)
	})
}

func envOr(name, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return fallback
}

func main() {
	port := flag.Int("port", 9528, "local HTTP port")
	lanPort := flag.Int("lan-port", 9529, "LAN port that serves audio to the speaker")
	music := flag.String("music", envOr("MUSIC_DIR", "music"), "folder with local audio files")
	public := flag.String("public", envOr("PUBLIC_URL", ""), "base URL the speaker can reach, e.g. http://192.168.1.20:9529 (env PUBLIC_URL, or STREAM_HOST=<NAS LAN IP>)")
	lxAddress := flag.String("lx", envOr("LX_ADDRESS", "http://127.0.0.1:9527"), "base URL of a running lxserver instance (env LX_ADDRESS)")
	lxPassword := flag.String("lx-password", os.Getenv("LX_ADMIN_PASSWORD"), "lxserver admin password (defaults to LX_ADMIN_PASSWORD)")
	bind := flag.String("bind", envOr("BIND_ADDR", "127.0.0.1"), "web bind address; 0.0.0.0 for Docker/LAN access (env BIND_ADDR)")
	dataDir := flag.String("data", envOr("DATA_DIR", ""), "directory for session + lx address persistence, e.g. /data in Docker (env DATA_DIR)")
	flag.Parse()
	visited := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { visited[f.Name] = true })
	addressExplicit := visited["lx"] || strings.TrimSpace(os.Getenv("LX_ADDRESS")) != ""
	// 拉流地址优先级：STREAM_HOST > -public/PUBLIC_URL > 自动识别（物理网卡优先）。
	streamBase, _ := resolveStreamBase(os.Getenv("STREAM_HOST"), *public, *lanPort)
	lx, err := newLXClient(*lxAddress)
	if err != nil {
		log.Fatalf("洛雪服务地址无效: %v", err)
	}
	listener, err := net.Listen("tcp4", *bind+":"+strconv.Itoa(*port))
	if err != nil {
		log.Fatal(err)
	}
	host := listener.Addr().String()
	if *bind == "0.0.0.0" || *bind == "::" {
		host = "*" // LAN/Docker: accept any Host, Origin still checked
	}

	media, err := newMediaStore(*music)
	if err != nil {
		log.Fatalf("music folder: %v", err)
	}
	media.refresh()
	base := streamBase
	lanReady := false
	if lanListener, err := net.Listen("tcp4", "0.0.0.0:"+strconv.Itoa(*lanPort)); err != nil {
		log.Printf("推流端口不可用: %v", err)
	} else {
		if base == "" {
			if best, _, ok := detectLanAddress(); ok {
				base = "http://" + best.IP + ":" + strconv.Itoa(*lanPort)
			}
		}
		lanServer := &http.Server{Handler: media.streamHandler(), ReadHeaderTimeout: 4 * time.Second, IdleTimeout: 60 * time.Second}
		go func() {
			if err := lanServer.Serve(lanListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Printf("推流服务退出: %v", err)
			}
		}()
		lanReady = base != ""
	}
	if base == "" {
		log.Printf("音箱拉流地址: 未找到")
	} else {
		log.Printf("音箱拉流地址: %s", base)
	}

	credentials := defaultCredentialStore()
	lxStorePath := filepath.Join(filepath.Dir(*music), ".tinggelizi-lx-address")
	if *dataDir != "" {
		if err := os.MkdirAll(*dataDir, 0o700); err != nil {
			log.Fatalf("data dir: %v", err)
		}
		credentials = newPlatformCredentialStore(filepath.Join(*dataDir, "mihome-session"))
		lxStorePath = filepath.Join(*dataDir, ".tinggelizi-lx-address")
	}
	server := &http.Server{
		Handler: newBootstrapApp(host, xiaomi{}, media, lx, *lxPassword, base, lanReady, credentials, &lxAddressStore{path: lxStorePath}, lxBootstrap{addressExplicit: addressExplicit}), ReadHeaderTimeout: 4 * time.Second, ReadTimeout: 9 * time.Second,
		WriteTimeout: 65 * time.Second, IdleTimeout: 75 * time.Second, MaxHeaderBytes: 16 * 1024,
	}
	log.Printf("听个栗子: http://%s/", host)
	if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func rejected(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"message": message})
}
