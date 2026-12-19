package main

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// The LX Music server (lxserver) is the local search/source engine. This client
// only speaks its HTTP API; lxserver itself is never modified or embedded.
const maxLXReply = 4 << 20

var lxSources = map[string]string{
	"kw": "酷我", "wy": "网易云", "tx": "QQ音乐", "kg": "酷狗", "mg": "咪咕",
}

var lxQualities = map[string]bool{"128k": true, "320k": true, "flac": true, "flac24bit": true}

type lxClient struct {
	base *url.URL
	http *http.Client
}

type lxSong struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Singer   string `json:"singer"`
	Album    string `json:"album,omitempty"`
	Interval string `json:"interval,omitempty"`
	Source   string `json:"source"`
	Cover    string `json:"cover,omitempty"`
	Quality  string `json:"quality,omitempty"`
}

type lxSource struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Version       string   `json:"version,omitempty"`
	Author        string   `json:"author,omitempty"`
	Description   string   `json:"description,omitempty"`
	Enabled       bool     `json:"enabled"`
	Supported     []string `json:"supported,omitempty"`
	Status        string   `json:"status,omitempty"`
	Error         string   `json:"error,omitempty"`
	RequireUnsafe bool     `json:"requireUnsafe,omitempty"`
	Owner         string   `json:"owner,omitempty"`
	IsPublic      bool     `json:"isPublic,omitempty"`
}

type lxImportResult struct {
	Success       bool     `json:"success"`
	Error         string   `json:"error,omitempty"`
	Message       string   `json:"message,omitempty"`
	ID            string   `json:"id,omitempty"`
	Filename      string   `json:"filename,omitempty"`
	RequireUnsafe bool     `json:"requireUnsafe,omitempty"`
	DisabledVM    bool     `json:"disabledVM,omitempty"`
	Supported     []string `json:"supportedSources,omitempty"`
	Owner         string   `json:"owner,omitempty"`
}

func newLXClient(raw string) (*lxClient, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return nil, errors.New("LX server address must be an http(s) URL")
	}
	return &lxClient{
		base: &url.URL{Scheme: u.Scheme, Host: u.Host, Path: strings.TrimRight(u.Path, "/")},
		http: &http.Client{Timeout: 25 * time.Second},
	}, nil
}

func (l *lxClient) do(ctx context.Context, method, path string, query url.Values, body any, password string) (int, []byte, error) {
	return l.doAs(ctx, method, path, query, body, password, "", "")
}

// doAs additionally sends the lxserver user identity (x-user-name +
// x-user-token) so per-user custom sources are visible/usable.
func (l *lxClient) doAs(ctx context.Context, method, path string, query url.Values, body any, password, username, token string) (int, []byte, error) {
	address := *l.base
	address.Path += path
	if query != nil {
		address.RawQuery = query.Encode()
	}
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, address.String(), reader)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if password != "" {
		req.Header.Set("x-frontend-auth", password)
	}
	if username != "" && token != "" {
		req.Header.Set("x-user-name", username)
		req.Header.Set("x-user-token", token)
	}
	res, err := l.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	reply, err := io.ReadAll(io.LimitReader(res.Body, maxLXReply+1))
	if err != nil {
		return 0, nil, err
	}
	if len(reply) > maxLXReply {
		return 0, nil, errors.New("LX server reply too large")
	}
	return res.StatusCode, reply, nil
}

type lxRequestError struct {
	Status  int
	Message string
}

func (e *lxRequestError) Error() string { return e.Message }

func lxError(status int, body []byte) error {
	var detail struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &detail)
	message := strings.TrimSpace(detail.Error)
	if message == "" {
		message = strings.TrimSpace(detail.Message)
	}
	if message == "" {
		message = fmt.Sprintf("LX server HTTP %d", status)
	}
	// Never surface lxserver's raw English auth error to the page.
	if strings.EqualFold(message, "Unauthorized") || strings.EqualFold(message, "Forbidden") ||
		((status == http.StatusUnauthorized || status == http.StatusForbidden) && strings.HasPrefix(message, "LX server HTTP")) {
		if status != http.StatusUnauthorized && status != http.StatusForbidden {
			status = http.StatusUnauthorized
		}
		message = "洛雪登录已失效，请退出后重新登录。"
	}
	return &lxRequestError{Status: status, Message: message}
}

func (l *lxClient) search(ctx context.Context, name, source string, limit int) ([]json.RawMessage, error) {
	return l.searchPage(ctx, name, source, limit, 1)
}

func (l *lxClient) searchPage(ctx context.Context, name, source string, limit, page int) ([]json.RawMessage, error) {
	return l.searchType(ctx, name, source, "song", limit, page)
}

// searchType covers lxserver's song/singer/album/playlist search (type parameter).
func (l *lxClient) searchType(ctx context.Context, name, source, kind string, limit, page int) ([]json.RawMessage, error) {
	list, _, _, err := l.searchTypeMeta(ctx, name, source, kind, limit, page)
	return list, err
}

func (l *lxClient) searchTypeMeta(ctx context.Context, name, source, kind string, limit, page int) ([]json.RawMessage, int, bool, error) {
	query := url.Values{
		"name": {name}, "source": {source}, "type": {kind},
		"limit": {strconv.Itoa(limit)}, "page": {strconv.Itoa(page)},
	}
	status, body, err := l.do(ctx, http.MethodGet, "/api/music/search", query, nil, "")
	if err != nil {
		return nil, 0, false, err
	}
	if status != http.StatusOK {
		return nil, 0, false, lxError(status, body)
	}
	var result struct {
		List    []json.RawMessage `json:"list"`
		Total   int               `json:"total"`
		AllPage int               `json:"allPage"`
		HasMore *bool             `json:"hasMore"`
	}
	if json.Unmarshal(body, &result) != nil {
		return nil, 0, false, errors.New("LX search reply is not valid JSON")
	}
	hasMore := len(result.List) >= limit
	if result.HasMore != nil {
		hasMore = *result.HasMore
	} else if result.AllPage > 0 {
		hasMore = page < result.AllPage
	}
	return result.List, result.Total, hasMore, nil
}

// getList reads a lxserver endpoint returning {"list": [...]} or a bare array.
func (l *lxClient) getList(ctx context.Context, path string, query url.Values) ([]json.RawMessage, map[string]json.RawMessage, error) {
	status, body, err := l.do(ctx, http.MethodGet, path, query, nil, "")
	if err != nil {
		return nil, nil, err
	}
	if status != http.StatusOK {
		return nil, nil, lxError(status, body)
	}
	var bare []json.RawMessage
	if json.Unmarshal(body, &bare) == nil {
		return bare, nil, nil
	}
	var result struct {
		List []json.RawMessage `json:"list"`
	}
	var meta map[string]json.RawMessage
	if json.Unmarshal(body, &result) != nil || json.Unmarshal(body, &meta) != nil {
		return nil, nil, errors.New("LX reply is not valid JSON")
	}
	return result.List, meta, nil
}

func (l *lxClient) artistSongs(ctx context.Context, id, source string) ([]json.RawMessage, error) {
	return l.artistSongsPage(ctx, id, source, 1, 100)
}

// artistSongsPage passes page/limit for lxserver builds that honour them;
// builds that loop internally ignore them and return the same first page,
// which callers dedupe.
func (l *lxClient) artistSongsPage(ctx context.Context, id, source string, page, limit int) ([]json.RawMessage, error) {
	list, _, err := l.getList(ctx, "/api/music/artistSongs", url.Values{
		"id": {id}, "source": {source}, "order": {"hot"},
		"page": {strconv.Itoa(page)}, "limit": {strconv.Itoa(limit)},
	})
	return list, err
}

func (l *lxClient) albumSongs(ctx context.Context, id, source string) (map[string]json.RawMessage, []json.RawMessage, error) {
	list, meta, err := l.getList(ctx, "/api/music/albumSongs", url.Values{"id": {id}, "source": {source}})
	return meta, list, err
}

func (l *lxClient) songListTags(ctx context.Context, source string) (map[string]json.RawMessage, error) {
	_, meta, err := l.getList(ctx, "/api/music/songList/tags", url.Values{"source": {source}})
	return meta, err
}

func (l *lxClient) songList(ctx context.Context, source, sortID, tagID string, page int) ([]json.RawMessage, map[string]json.RawMessage, error) {
	return l.getList(ctx, "/api/music/songList/list", url.Values{
		"source": {source}, "sortId": {sortID}, "tagId": {tagID}, "page": {strconv.Itoa(page)},
	})
}

func (l *lxClient) songListSearch(ctx context.Context, source, text string, page int) ([]json.RawMessage, map[string]json.RawMessage, error) {
	return l.getList(ctx, "/api/music/songList/search", url.Values{
		"source": {source}, "text": {text}, "page": {strconv.Itoa(page)},
	})
}

func (l *lxClient) songListDetail(ctx context.Context, source, id string, page int) ([]json.RawMessage, map[string]json.RawMessage, error) {
	return l.getList(ctx, "/api/music/songList/detail", url.Values{
		"source": {source}, "id": {id}, "page": {strconv.Itoa(page)},
	})
}

func (l *lxClient) chartBoards(ctx context.Context, source string) ([]json.RawMessage, error) {
	list, _, err := l.getList(ctx, "/api/music/leaderboard/boards", url.Values{"source": {source}})
	return list, err
}

func (l *lxClient) chartList(ctx context.Context, bangid, source string, page int) ([]json.RawMessage, int, error) {
	list, meta, err := l.getList(ctx, "/api/music/leaderboard/list", url.Values{
		"source": {source}, "bangid": {bangid}, "page": {strconv.Itoa(page)},
	})
	total := 0
	if meta != nil {
		total, _ = strconv.Atoi(text(meta["total"]))
	}
	return list, total, err
}

// resolve turns a search item into a playable URL through the user's imported
// LX source scripts.
func (l *lxClient) resolve(ctx context.Context, songInfo json.RawMessage, quality string) (string, error) {
	body, err := json.Marshal(map[string]any{"songInfo": songInfo, "quality": quality})
	if err != nil {
		return "", err
	}
	username, token := "", ""
	if u, ok := userFromCtx(ctx); ok && !u.Admin {
		username, token = u.Name, u.LXToken
	}
	status, reply, err := l.doAs(ctx, http.MethodPost, "/api/music/url", nil, json.RawMessage(body), "", username, token)
	if err != nil {
		return "", err
	}
	// A named user with an expired lxserver token (e.g. lxserver restarted
	// and dropped its in-memory sessions) gets 401 even though the public
	// sources need no identity. Retry once anonymously so playback keeps
	// working through public sources instead of failing with Unauthorized.
	if (status == http.StatusUnauthorized || status == http.StatusForbidden) && username != "" && token != "" {
		status, reply, err = l.doAs(ctx, http.MethodPost, "/api/music/url", nil, json.RawMessage(body), "", "", "")
		if err != nil {
			return "", err
		}
	}
	if status != http.StatusOK {
		return "", lxError(status, reply)
	}
	var result struct {
		URL string `json:"url"`
	}
	if json.Unmarshal(reply, &result) != nil || result.URL == "" {
		return "", errors.New("LX source did not return an audio URL")
	}
	return playableURL(result.URL)
}

func playableURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "//") {
		raw = "https:" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil ||
		strings.EqualFold(u.Hostname(), "localhost") {
		return "", errors.New("LX source returned an unsupported audio URL")
	}
	if ip := net.ParseIP(u.Hostname()); ip != nil && !publicIP(ip) {
		return "", errors.New("LX source returned an unsupported audio URL")
	}
	return u.String(), nil
}

func (l *lxClient) lyric(ctx context.Context, song json.RawMessage) (map[string]any, error) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(song, &fields) != nil {
		return nil, errors.New("LX song is not valid JSON")
	}
	query := url.Values{"preferLocal": {"1"}}
	// Keep the complete song identity expected by lxserver. Empty fields are
	// meaningful for some source scripts, so do not silently omit them.
	for _, field := range []string{"source", "songmid", "songId", "id", "hash", "copyrightId", "albumId", "strMediaMid", "name", "singer", "interval", "lrcUrl", "mrcUrl", "trcUrl"} {
		if _, present := fields[field]; present || field == "hash" || field == "copyrightId" || field == "lrcUrl" || field == "mrcUrl" || field == "trcUrl" {
			query.Set(field, text(fields[field]))
		}
	}
	status, body, err := l.do(ctx, http.MethodGet, "/api/music/lyric", query, nil, "")
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, lxError(status, body)
	}
	var result map[string]any
	if json.Unmarshal(body, &result) != nil {
		return nil, errors.New("LX lyric reply is not valid JSON")
	}
	return result, nil
}

// Source management always uses the Luoxue admin/public scope
// (username=default, stored as owner=open), verified by admin password.
const sourceScope = "default"
const expectedSourceOwner = "open"

func (l *lxClient) sources(ctx context.Context, u userIdentity, password string) ([]lxSource, error) {
	status, body, err := l.doAs(ctx, http.MethodGet, "/api/custom-source/list", url.Values{"username": {sourceScope}}, nil, password, "", "")
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, lxError(status, body)
	}
	var raw []struct {
		ID        string   `json:"id"`
		Name      string   `json:"name"`
		Version   string   `json:"version"`
		Author    string   `json:"author"`
		Desc      string   `json:"description"`
		Enabled   bool     `json:"enabled"`
		Supported []string `json:"supportedSources"`
		Status    string   `json:"status"`
		Error     string   `json:"error"`
		RequireVM bool     `json:"requireUnsafe"`
		Owner     string   `json:"owner"`
		IsPublic  bool     `json:"isPublic"`
	}
	if json.Unmarshal(body, &raw) != nil {
		return nil, errors.New("LX source list is not valid JSON")
	}
	sources := make([]lxSource, 0, len(raw))
	for _, item := range raw {
		if item.Owner != expectedSourceOwner && !item.IsPublic {
			continue
		}
		sources = append(sources, lxSource{
			ID: item.ID, Name: item.Name, Version: item.Version, Author: item.Author,
			Description: item.Desc, Enabled: item.Enabled, Supported: item.Supported,
			Status: item.Status, Error: item.Error, RequireUnsafe: item.RequireVM,
			Owner: item.Owner, IsPublic: item.IsPublic,
		})
	}
	return sources, nil
}

func (l *lxClient) importSource(ctx context.Context, u userIdentity, password string, script, filename, scriptURL string, unsafe bool) (lxImportResult, error) {
	var path string
	var body any
	if strings.TrimSpace(script) != "" {
		path = "/api/custom-source/upload"
		body = map[string]any{"filename": filename, "content": script, "type": "file", "username": sourceScope, "allowUnsafeVM": unsafe}
	} else {
		path = "/api/custom-source/import"
		body = map[string]any{"url": scriptURL, "username": sourceScope, "allowUnsafeVM": unsafe}
	}
	status, reply, err := l.doAs(ctx, http.MethodPost, path, nil, body, password, "", "")
	if err != nil {
		return lxImportResult{}, err
	}
	var result lxImportResult
	if json.Unmarshal(reply, &result) != nil {
		if status != http.StatusOK {
			return lxImportResult{}, lxError(status, reply)
		}
		return lxImportResult{}, errors.New("LX import reply is not valid JSON")
	}
	if status != http.StatusOK {
		if result.Error != "" || result.Message != "" {
			if result.Error == "" {
				result.Error = result.Message
			}
			return result, errors.New(result.Error)
		}
		return result, lxError(status, reply)
	}
	if !result.Success {
		message := result.Message
		if message == "" {
			message = result.Error
		}
		if message == "" {
			message = "LX server rejected the source"
		}
		return result, errors.New(message)
	}
	return result, nil
}

func (l *lxClient) toggleSource(ctx context.Context, u userIdentity, password, id string, enabled bool, unsafe bool) error {
	body := map[string]any{"sourceId": id, "enabled": enabled, "username": sourceScope, "allowUnsafeVM": unsafe}
	status, reply, err := l.doAs(ctx, http.MethodPost, "/api/custom-source/toggle", nil, body, password, "", "")
	if err != nil {
		return err
	}
	var result struct {
		Success bool   `json:"success"`
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(reply, &result) != nil {
		if status != http.StatusOK {
			return lxError(status, reply)
		}
		return errors.New("LX toggle reply is not valid JSON")
	}
	if status != http.StatusOK || !result.Success {
		message := result.Message
		if message == "" {
			message = result.Error
		}
		if message == "" {
			message = "LX server rejected the toggle"
		}
		return errors.New(message)
	}
	return nil
}

func (l *lxClient) deleteSource(ctx context.Context, u userIdentity, password, id string) error {
	body := map[string]any{"id": id, "username": sourceScope}
	status, reply, err := l.doAs(ctx, http.MethodPost, "/api/custom-source/delete", nil, body, password, "", "")
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return lxError(status, reply)
	}
	var result struct {
		Success bool   `json:"success"`
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(reply, &result) != nil {
		return errors.New("LX delete reply is not valid JSON")
	}
	if !result.Success {
		message := result.Message
		if message == "" {
			message = result.Error
		}
		if message == "" {
			message = "LX server rejected the delete"
		}
		return errors.New(message)
	}
	return nil
}

// decodeSong keeps only display fields; the full platform object stays on the
// server so the browser cannot feed arbitrary songInfo back into lxserver.
func decodeSong(source string, raw json.RawMessage) (lxSong, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return lxSong{}, false
	}
	name := text(fields["name"])
	if name == "" {
		return lxSong{}, false
	}
	key := ""
	for _, field := range []string{"songmid", "songId", "id", "hash", "copyrightId", "strMediaMid"} {
		if key = text(fields[field]); key != "" {
			break
		}
	}
	if key == "" {
		key = name + "\x00" + text(fields["singer"])
	}
	sum := sha1.Sum([]byte(source + "\x00" + key))
	id := hex.EncodeToString(sum[:8])
	singer := text(fields["singer"])
	if singer == "" {
		singer = text(fields["artist"])
	}
	album := text(fields["albumName"])
	if album == "" {
		album = text(fields["album"])
	}
	cover := ""
	if text(fields["img"]) != "" || text(fields["picUrl"]) != "" || text(fields["cover"]) != "" {
		cover = "/api/mihome/cover?id=" + id
	}
	return lxSong{
		ID: id, Name: name, Singer: singer, Album: album,
		Interval: text(fields["interval"]), Source: source,
		Cover: cover, Quality: bestQuality(fields["types"]),
	}, true
}

func intervalMillis(value string) int64 {
	parts := strings.Split(strings.TrimSpace(value), ":")
	if len(parts) != 2 {
		return 0
	}
	minutes, err1 := strconv.Atoi(parts[0])
	seconds, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || minutes < 0 || seconds < 0 {
		return 0
	}
	return int64(minutes*60+seconds) * 1000
}

// bestQuality picks the highest advertised quality from a song's types list.
func bestQuality(raw json.RawMessage) string {
	var types []struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &types) != nil {
		return ""
	}
	rank := map[string]int{"128k": 1, "320k": 2, "flac": 3, "flac24bit": 4}
	best, bestRank := "", 0
	for _, item := range types {
		if rank[item.Type] > bestRank {
			best, bestRank = item.Type, rank[item.Type]
		}
	}
	if best == "flac24bit" {
		return "Hi-Res"
	}
	if best == "flac" {
		return "无损"
	}
	return best
}

// probe reports whether the lxserver HTTP service answers at all. Search does
// not need the admin password, so source-list auth failure must not be shown
// as "not connected" when search/playback actually work.
func (l *lxClient) probe(ctx context.Context) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	status, _, err := l.do(ctx, http.MethodGet, "/", nil, nil, "")
	return status, err
}
