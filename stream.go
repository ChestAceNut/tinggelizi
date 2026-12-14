package main

import (
	"crypto/sha1"
	"encoding/binary"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

var audioExtensions = map[string]bool{".mp3": true, ".wav": true, ".m4a": true, ".aac": true, ".flac": true, ".ogg": true, ".opus": true}

type track struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	Duration int64  `json:"durationMs"`
	file     string
}

type mediaToken struct {
	file    string
	expires time.Time
}

// mediaStore owns the local music folder and the short-lived URLs handed to the speaker.
type mediaStore struct {
	dir    string
	mu     sync.Mutex
	tracks []track
	tokens map[string]mediaToken
}

func newMediaStore(dir string) (*mediaStore, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &mediaStore{dir: dir, tokens: map[string]mediaToken{}}, nil
}

func (m *mediaStore) list() []track {
	entries, err := os.ReadDir(m.dir)
	if err != nil {
		return nil
	}
	tracks := make([]track, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !audioExtensions[strings.ToLower(filepath.Ext(entry.Name()))] {
			continue
		}
		info, err := entry.Info()
		if err != nil || info.Size() == 0 {
			continue
		}
		name := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
		file := filepath.Join(m.dir, entry.Name())
		digest := sha1.Sum([]byte(entry.Name()))
		tracks = append(tracks, track{
			ID:   strconv.FormatUint(binary.BigEndian.Uint64(digest[:8]), 10),
			Name: name, Size: info.Size(), Duration: probeDuration(file, info.Size()), file: file,
		})
	}
	sort.Slice(tracks, func(i, j int) bool { return strings.ToLower(tracks[i].Name) < strings.ToLower(tracks[j].Name) })
	m.mu.Lock()
	m.tracks = tracks
	m.mu.Unlock()
	return tracks
}

func (m *mediaStore) snapshot() []track {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]track(nil), m.tracks...)
}

func (m *mediaStore) refresh() []track { return m.list() }

func (m *mediaStore) title(audioID string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range m.tracks {
		if t.ID == audioID {
			return t.Name
		}
	}
	return ""
}

// urlFor hides the file path behind a random, expiring token.
func (m *mediaStore) urlFor(base string, index int) (queueItem, bool) {
	tracks := m.snapshot()
	if index < 0 || index >= len(tracks) {
		return queueItem{}, false
	}
	item := tracks[index]
	token := randomHex(24)
	m.mu.Lock()
	now := time.Now()
	for key, value := range m.tokens {
		if now.After(value.expires) {
			delete(m.tokens, key)
		}
	}
	m.tokens[token] = mediaToken{file: item.file, expires: now.Add(3 * time.Hour)}
	m.mu.Unlock()
	return queueItem{AudioID: item.ID, Title: item.Name, Duration: item.Duration, URL: base + "/stream/" + token}, true
}

func (m *mediaStore) open(token string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	value, ok := m.tokens[token]
	if !ok || time.Now().After(value.expires) {
		delete(m.tokens, token)
		return "", false
	}
	return value.file, true
}

// streamHandler is mounted on the LAN listener; it exposes nothing except token URLs.
func (m *mediaStore) streamHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		token, ok := strings.CutPrefix(r.URL.Path, "/stream/")
		if !ok || token == "" || strings.Contains(token, "/") {
			http.NotFound(w, r)
			return
		}
		file, ok := m.open(token)
		if !ok {
			http.NotFound(w, r)
			return
		}
		f, err := os.Open(file)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			http.Error(w, "read failed", http.StatusInternalServerError)
			return
		}
		if contentType := mime.TypeByExtension(filepath.Ext(file)); contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		w.Header().Set("Cache-Control", "no-store")
		http.ServeContent(w, r, filepath.Base(file), info.ModTime(), f)
	})
}

// Best-effort duration for the device queue. Unknown formats return 0 and the
// speaker fills in the real length from the stream itself.
func probeDuration(file string, size int64) int64 {
	f, err := os.Open(file)
	if err != nil {
		return 0
	}
	defer f.Close()
	header := make([]byte, 44)
	if n, _ := io.ReadFull(f, header); n < 44 {
		return 0
	}
	if string(header[0:4]) == "RIFF" && string(header[8:12]) == "WAVE" {
		byteRate := binary.LittleEndian.Uint32(header[28:32])
		dataSize := binary.LittleEndian.Uint32(header[40:44])
		if byteRate > 0 && dataSize > 0 {
			return int64(dataSize) * 1000 / int64(byteRate)
		}
		return 0
	}
	if strings.EqualFold(filepath.Ext(file), ".mp3") {
		return probeMP3(f, size)
	}
	return 0
}

func probeMP3(f *os.File, size int64) int64 {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0
	}
	head := make([]byte, 10)
	if n, _ := io.ReadFull(f, head); n == 10 && string(head[0:3]) == "ID3" {
		tag := int64(head[6])<<21 | int64(head[7])<<14 | int64(head[8])<<7 | int64(head[9])
		if _, err := f.Seek(10+tag, io.SeekStart); err != nil {
			return 0
		}
	}
	frame := make([]byte, 4)
	if n, _ := io.ReadFull(f, frame); n < 4 || frame[0] != 0xFF || frame[1]&0xE0 != 0xE0 {
		return 0
	}
	bitrates := []int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0}
	index := int(frame[2] >> 4)
	if index == 0 || index == 15 {
		return 0
	}
	bitrate := bitrates[index] * 1000
	if bitrate == 0 {
		return 0
	}
	return size * 8 * 1000 / int64(bitrate)
}

var errNoPublicAddress = errors.New("no LAN address for the speaker")
