package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// credentialStore deliberately handles bytes so credential fields never cross
// the HTTP boundary. The production implementation is protected per OS user.
type credentialStore interface {
	Load() ([]byte, error)
	Save([]byte) error
	Clear() error
}

type persistedCredentials struct {
	Version      int    `json:"version"`
	Owner        string `json:"owner,omitempty"` // 听个栗子 username; empty = legacy global session
	DeviceID     string `json:"deviceId"`
	UserID       string `json:"userId"`
	ServiceToken string `json:"serviceToken"`
	// PassToken/CUserID: long-lived grant used to refresh ServiceToken
	// (~12h) without re-scanning, as songloft-plugin-miot persists it.
	PassToken string `json:"passToken,omitempty"`
	CUserID   string `json:"cUserId,omitempty"`
	ExpiresAt int64  `json:"expiresAt,omitempty"` // serviceToken expiry, unix seconds
	Selected  string `json:"selected,omitempty"`
	// Voice is the explicit takeover preference: nil = never chosen
	// (default on), false = user turned it off and it must stay off.
	Voice *bool `json:"voice,omitempty"`
	// LoopType is the selected playback mode (official device values);
	// nil = never chosen (default sequential). Server is authoritative:
	// browsers render it from the queue snapshot instead of each keeping
	// their own localStorage copy that can clobber the others.
	LoopType *int `json:"loopType,omitempty"`
	// Queue is the XiaoAi queue for Queue.DeviceID. Stream URLs are
	// deliberately excluded; Raw metadata re-resolves after restart.
	Queue *persistedSpeakerQueue `json:"queue,omitempty"`
}

type persistedSpeakerQueue struct {
	DeviceID string               `json:"deviceId"`
	Index    int                  `json:"index"`
	AudioID  string               `json:"audioId,omitempty"`
	Stopped  bool                 `json:"stopped,omitempty"`
	Finished bool                 `json:"finished,omitempty"`
	Items    []persistedQueueItem `json:"items"`
}
type persistedQueueItem struct {
	QueueID  string          `json:"queueId"`
	AudioID  string          `json:"audioId,omitempty"`
	Title    string          `json:"title,omitempty"`
	Name     string          `json:"name,omitempty"`
	Artist   string          `json:"artist,omitempty"`
	Album    string          `json:"album,omitempty"`
	Cover    string          `json:"cover,omitempty"`
	Duration int64           `json:"duration,omitempty"`
	SongID   string          `json:"songId,omitempty"`
	Raw      json.RawMessage `json:"raw,omitempty"`
	Quality  string          `json:"quality,omitempty"`
	Status   string          `json:"status,omitempty"`
}

func loadCredentials(store credentialStore) (*persistedCredentials, error) {
	if store == nil {
		return nil, nil
	}
	data, err := store.Load()
	if errors.Is(err, os.ErrNotExist) || len(data) == 0 {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var credentials persistedCredentials
	if json.Unmarshal(data, &credentials) != nil || credentials.Version != 1 || credentials.DeviceID == "" || credentials.UserID == "" || (credentials.ServiceToken == "" && credentials.PassToken == "") {
		return nil, errors.New("invalid stored credentials")
	}
	return &credentials, nil
}

func saveCredentials(store credentialStore, credentials *persistedCredentials) error {
	if store == nil || credentials == nil {
		return nil
	}
	data, err := json.Marshal(credentials)
	if err != nil {
		return err
	}
	return store.Save(data)
}

type fileCredentialStore struct{ path string }

func (s fileCredentialStore) Load() ([]byte, error) { return os.ReadFile(s.path) }
func (s fileCredentialStore) Save(data []byte) error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(s.path), "mihome-session-*")
	if err != nil {
		return err
	}
	name := temporary.Name()
	defer os.Remove(name)
	if err = temporary.Chmod(0o600); err == nil {
		_, err = temporary.Write(data)
	}
	if err == nil {
		err = temporary.Sync()
	}
	if closeErr := temporary.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(name, s.path)
}
func (s fileCredentialStore) Clear() error {
	err := os.Remove(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func defaultCredentialStore() credentialStore {
	config, err := os.UserConfigDir()
	if err != nil {
		return nil
	}
	path := filepath.Join(config, "Tinggelizi", "mihome-session")
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		// Migrate the pre-rename credential file if present.
		if data, readErr := os.ReadFile(filepath.Join(config, "SoundIsle", "mihome-session")); readErr == nil {
			_ = os.MkdirAll(filepath.Dir(path), 0o700)
			_ = os.WriteFile(path, data, 0o600)
		}
	}
	return newPlatformCredentialStore(path)
}

// --- Encryption at rest (Linux/Docker) ---
// MiHome credentials and the lx admin password are AES-256-GCM encrypted.
// Key: TINGGELIZI_SECRET_KEY env (base64/hex 32 bytes, or any passphrase,
// hashed with SHA-256) if set; otherwise a random key file beside the data
// file, created 0600. Windows uses DPAPI instead (session_windows.go).
// Legacy plaintext files still load once and are re-encrypted on next save.
// Losing the key file/env makes saved sessions unreadable (re-scan QR).

var encMagic = []byte("TGLZ1")

func encryptionKey(keyPath string) ([]byte, error) {
	if v := strings.TrimSpace(os.Getenv("TINGGELIZI_SECRET_KEY")); v != "" {
		if raw, err := base64.StdEncoding.DecodeString(v); err == nil && len(raw) == 32 {
			return raw, nil
		}
		if raw, err := hex.DecodeString(v); err == nil && len(raw) == 32 {
			return raw, nil
		}
		sum := sha256.Sum256([]byte(v))
		return sum[:], nil
	}
	if data, err := os.ReadFile(keyPath); err == nil && len(data) == 32 {
		return data, nil
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(keyPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		// Another writer won; read theirs.
		return os.ReadFile(keyPath)
	}
	if _, err := f.Write(key); err != nil {
		f.Close()
		return nil, err
	}
	return key, f.Close()
}

func encryptBytes(keyPath string, plain []byte) ([]byte, error) {
	key, err := encryptionKey(keyPath)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	out := append([]byte{}, encMagic...)
	out = append(out, nonce...)
	return gcm.Seal(out, nonce, plain, nil), nil
}

func decryptBytes(keyPath string, data []byte) ([]byte, error) {
	if !bytes.HasPrefix(data, encMagic) {
		return data, nil // legacy plaintext, migrated on next save
	}
	key, err := encryptionKey(keyPath)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	rest := data[len(encMagic):]
	if len(rest) < gcm.NonceSize() {
		return nil, errors.New("encrypted credentials truncated")
	}
	return gcm.Open(nil, rest[:gcm.NonceSize()], rest[gcm.NonceSize():], nil)
}

// encryptedFileStore is the Linux/Docker credential store.
type encryptedFileStore struct{ path string }

func (s encryptedFileStore) keyPath() string {
	return filepath.Join(filepath.Dir(s.path), ".tinggelizi-key")
}
func (s encryptedFileStore) Load() ([]byte, error) {
	data, err := os.ReadFile(s.path)
	if err != nil {
		return nil, err
	}
	return decryptBytes(s.keyPath(), data)
}
func (s encryptedFileStore) Save(data []byte) error {
	enc, err := encryptBytes(s.keyPath(), data)
	if err != nil {
		return err
	}
	return fileCredentialStore{path: s.path}.Save(enc)
}
func (s encryptedFileStore) Clear() error { return fileCredentialStore{path: s.path}.Clear() }

// loadCredentialsMap reads per-user credentials. Legacy single-object files
// return as legacy (unassigned) for first-claim migration.
func loadCredentialsMap(store credentialStore) (map[string]*persistedCredentials, *persistedCredentials, error) {
	if store == nil {
		return map[string]*persistedCredentials{}, nil, nil
	}
	data, err := store.Load()
	if errors.Is(err, os.ErrNotExist) || len(data) == 0 {
		return map[string]*persistedCredentials{}, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var byUser map[string]*persistedCredentials
	if json.Unmarshal(data, &byUser) == nil {
		valid := map[string]*persistedCredentials{}
		for name, c := range byUser {
			if c != nil && c.Version == 1 && ((c.DeviceID != "" && c.UserID != "" && (c.ServiceToken != "" || c.PassToken != "")) || c.LoopType != nil) {
				c.Owner = name
				valid[name] = c
			}
		}
		if len(valid) > 0 {
			return valid, nil, nil
		}
	}
	legacy, err := loadCredentials(store)
	if err != nil || legacy == nil {
		return map[string]*persistedCredentials{}, nil, err
	}
	if legacy.Owner != "" {
		return map[string]*persistedCredentials{legacy.Owner: legacy}, nil, nil
	}
	return map[string]*persistedCredentials{}, legacy, nil
}

func saveCredentialsMap(store credentialStore, byUser map[string]*persistedCredentials) error {
	if store == nil {
		return nil
	}
	if len(byUser) == 0 {
		return store.Clear()
	}
	data, err := json.Marshal(byUser)
	if err != nil {
		return err
	}
	return store.Save(data)
}
