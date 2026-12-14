package main

// Artist / album / leaderboard discovery. All data comes from lxserver's
// HTTP API (/api/music/search?type=singer|album, artistSongs, albumSongs,
// leaderboard/boards|list); 听个栗子 only proxies and normalises display fields.
// Raw platform ids stay server-side behind opaque ids, like search songs.

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	entityCacheCap = 2000
	detailSongCap  = 100
)

type lxEntity struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"` // singer | album | chart
	Name   string `json:"name"`
	Singer string `json:"singer,omitempty"`
	Detail string `json:"detail,omitempty"`
	Source string `json:"source"`
	Cover  string `json:"cover,omitempty"`
}

type entityEntry struct {
	entity  lxEntity
	rawID   string
	pic     string
	expires time.Time
}

func (a *app) storeEntity(entry entityEntry) {
	a.entityMu.Lock()
	defer a.entityMu.Unlock()
	if a.entities == nil || len(a.entities) >= entityCacheCap {
		a.entities = map[string]entityEntry{}
	}
	a.entities[entry.entity.ID] = entry
}

func (a *app) takeEntity(id string) (entityEntry, bool) {
	a.entityMu.Lock()
	defer a.entityMu.Unlock()
	entry, ok := a.entities[id]
	if !ok || time.Now().After(entry.expires) {
		return entityEntry{}, false
	}
	return entry, true
}

func opaqueID(parts ...string) string {
	sum := sha1.Sum([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:8])
}

// decodeEntity normalises singer/album/chart rows from every platform.
// Field names follow lxserver's extendSearch/leaderboard handlers.
func decodeEntity(kind, source string, raw json.RawMessage) (entityEntry, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return entityEntry{}, false
	}
	name := text(fields["name"])
	if name == "" {
		for _, field := range []string{"singerName", "artistName", "AuthorName", "author_name", "artist", "ARTIST"} {
			if name = text(fields[field]); name != "" {
				break
			}
		}
	}
	rawID := ""
	for _, field := range []string{"id", "mid", "singerMID", "artistId", "artistid", "ARTISTID", "author_id", "AuthorId", "singerId", "bangid"} {
		if rawID = text(fields[field]); rawID != "" {
			break
		}
	}
	if kind == "chart" {
		// Board ids look like "kw__123"; the list endpoint wants bangid.
		if bangid := text(fields["bangid"]); bangid != "" {
			rawID = bangid
		}
	}
	if name == "" || rawID == "" {
		return entityEntry{}, false
	}
	pic := ""
	for _, field := range []string{"picUrl", "singerPicUrl", "img", "pic", "avatar", "Avatar", "cover"} {
		if pic = text(fields[field]); pic != "" {
			break
		}
	}
	singer := text(fields["artistName"])
	if singer == "" {
		singer = text(fields["singer"])
	}
	var details []string
	num := func(field string) int {
		value, _ := strconv.Atoi(text(fields[field]))
		return value
	}
	switch kind {
	case "singer":
		// NetEase aliases arrive as a string list; show the first one.
		var aliases []string
		if json.Unmarshal(fields["alias"], &aliases) == nil && len(aliases) > 0 && aliases[0] != "" {
			details = append(details, aliases[0])
		} else if alias := text(fields["alias"]); alias != "" {
			details = append(details, alias)
		}
		if n := num("musicSize"); n > 0 {
			details = append(details, fmt.Sprintf("%d 首歌", n))
		}
		if n := num("albumSize"); n > 0 {
			details = append(details, fmt.Sprintf("%d 张专辑", n))
		}
	case "album":
		if n := num("size"); n > 0 {
			details = append(details, fmt.Sprintf("%d 首", n))
		}
		if when := text(fields["publishTime"]); when != "" {
			if len(when) > 10 {
				// Epoch millis from some platforms.
				if ms, err := strconv.ParseInt(when, 10, 64); err == nil && ms > 1e11 {
					when = time.UnixMilli(ms).Format("2006-01-02")
				} else {
					when = when[:10]
				}
			}
			details = append(details, when)
		}
	}
	entity := lxEntity{
		ID: opaqueID(kind, source, rawID), Kind: kind, Name: name,
		Singer: singer, Detail: strings.Join(details, " · "), Source: source,
	}
	if pic != "" {
		entity.Cover = "/api/mihome/cover?entity=" + url.QueryEscape(entity.ID)
	}
	return entityEntry{entity: entity, rawID: rawID, pic: pic, expires: time.Now().Add(songCacheTTL)}, true
}

// storeSongs caches raw song rows for playback and returns display rows.
func (a *app) storeSongs(source string, list []json.RawMessage, cap int) []lxSong {
	songs := make([]lxSong, 0, len(list))
	expires := time.Now().Add(songCacheTTL)
	for _, raw := range list {
		if cap > 0 && len(songs) >= cap {
			break
		}
		song, ok := decodeSong(source, raw)
		if !ok {
			continue
		}
		songs = append(songs, song)
		a.storeSong(songEntry{song: song, raw: raw, duration: intervalMillis(song.Interval), expires: expires})
	}
	return songs
}

func discoverSource(r *http.Request) string {
	source := r.URL.Query().Get("source")
	if _, ok := lxSources[source]; !ok {
		return "kw"
	}
	return source
}

func discoverPage(r *http.Request) int {
	page := 1
	if value, err := parsePositiveInt(r.URL.Query().Get("page")); err == nil {
		page = value
	}
	if page > 10000 {
		page = 10000
	}
	return page
}

// GET /api/mihome/discover?type=singer|album&q=&source=&page=
func (a *app) discoverSearch(w http.ResponseWriter, r *http.Request) {
	kind := r.URL.Query().Get("type")
	if kind != "singer" && kind != "album" {
		rejected(w, http.StatusBadRequest, "搜索类型只能是歌手或专辑。")
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if query == "" || len(query) > 120 {
		rejected(w, http.StatusBadRequest, "请输入 1 到 120 个字符的搜索词。")
		return
	}
	source := discoverSource(r)
	page := discoverPage(r)
	list, total, hasMore, err := a.lxClient().searchTypeMeta(r.Context(), query, source, kind, 20, page)
	if err != nil {
		lxFailure(w, err)
		return
	}
	items := make([]lxEntity, 0, len(list))
	for _, raw := range list {
		if entry, ok := decodeEntity(kind, source, raw); ok {
			a.storeEntity(entry)
			items = append(items, entry.entity)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items": items, "kind": kind, "source": source, "page": page, "hasMore": hasMore, "total": total,
	})
}

// GET /api/mihome/artist?id=<opaque> — hot songs for a searched singer.
func (a *app) artistDetail(w http.ResponseWriter, r *http.Request) {
	entry, ok := a.takeEntity(r.URL.Query().Get("id"))
	if !ok || entry.entity.Kind != "singer" {
		rejected(w, http.StatusNotFound, "歌手结果已过期，请重新搜索。")
		return
	}
	list, err := a.lxClient().artistSongs(r.Context(), entry.rawID, entry.entity.Source)
	if err != nil {
		lxFailure(w, err)
		return
	}
	songs := a.storeSongs(entry.entity.Source, list, detailSongCap)
	writeJSON(w, http.StatusOK, map[string]any{"artist": entry.entity, "songs": songs, "total": len(songs)})
}

// GET /api/mihome/album?id=<opaque> — tracklist for a searched album.
func (a *app) albumDetail(w http.ResponseWriter, r *http.Request) {
	entry, ok := a.takeEntity(r.URL.Query().Get("id"))
	if !ok || entry.entity.Kind != "album" {
		rejected(w, http.StatusNotFound, "专辑结果已过期，请重新搜索。")
		return
	}
	meta, list, err := a.lxClient().albumSongs(r.Context(), entry.rawID, entry.entity.Source)
	if err != nil {
		lxFailure(w, err)
		return
	}
	album := entry.entity
	if name := text(meta["name"]); name != "" {
		album.Name = name
	}
	if singer := text(meta["artistName"]); singer != "" {
		album.Singer = singer
	}
	if desc := strings.TrimSpace(text(meta["desc"])); desc != "" {
		if len([]rune(desc)) > 300 {
			desc = string([]rune(desc)[:300]) + "…"
		}
		album.Detail = desc
	}
	songs := a.storeSongs(entry.entity.Source, list, 0)
	writeJSON(w, http.StatusOK, map[string]any{"album": album, "songs": songs, "total": len(songs)})
}

// GET /api/mihome/charts?source= — leaderboard boards for a platform.
func (a *app) chartBoards(w http.ResponseWriter, r *http.Request) {
	source := discoverSource(r)
	list, err := a.lxClient().chartBoards(r.Context(), source)
	if err != nil {
		lxFailure(w, err)
		return
	}
	items := make([]lxEntity, 0, len(list))
	for _, raw := range list {
		if entry, ok := decodeEntity("chart", source, raw); ok {
			a.storeEntity(entry)
			items = append(items, entry.entity)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "source": source})
}

// GET /api/mihome/chart?id=<opaque>&page= — songs on one board.
func (a *app) chartSongs(w http.ResponseWriter, r *http.Request) {
	entry, ok := a.takeEntity(r.URL.Query().Get("id"))
	if !ok || entry.entity.Kind != "chart" {
		rejected(w, http.StatusNotFound, "榜单已过期，请重新打开排行榜。")
		return
	}
	page := discoverPage(r)
	list, total, err := a.lxClient().chartList(r.Context(), entry.rawID, entry.entity.Source, page)
	if err != nil {
		lxFailure(w, err)
		return
	}
	songs := a.storeSongs(entry.entity.Source, list, 0)
	if total < len(songs) {
		total = len(songs)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"chart": entry.entity, "songs": songs, "page": page, "total": total,
		"hasMore": len(list) >= 100 || (total > 0 && page*len(list) < total && len(list) > 0),
	})
}
