package main

// Artist / album / leaderboard discovery. All data comes from lxserver's
// HTTP API (/api/music/search?type=singer|album, artistSongs, albumSongs,
// leaderboard/boards|list); 听个栗子 only proxies and normalises display fields.
// Raw platform ids stay server-side behind opaque ids, like search songs.

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	entityCacheCap = 2000
	detailSongCap  = 500
)

type lxEntity struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"` // singer | album | playlist | chart
	Name      string `json:"name"`
	Singer    string `json:"singer,omitempty"`
	Detail    string `json:"detail,omitempty"`
	Source    string `json:"source"`
	Cover     string `json:"cover,omitempty"`
	PlayCount string `json:"playCount,omitempty"`
	Count     int    `json:"count,omitempty"`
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
	if singer == "" {
		singer = text(fields["author"])
	}
	if singer == "" {
		singer = text(fields["creator"])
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
		} else if n := num("AudioCount"); n > 0 {
			details = append(details, fmt.Sprintf("%d 首歌", n))
		} else if n := num("songCount"); n > 0 {
			details = append(details, fmt.Sprintf("%d 首歌", n))
		}
		if n := num("albumSize"); n > 0 {
			details = append(details, fmt.Sprintf("%d 张专辑", n))
		}
	case "playlist":
		if n := num("total"); n > 0 {
			details = append(details, fmt.Sprintf("%d 首", n))
		} else if n := num("trackCount"); n > 0 {
			details = append(details, fmt.Sprintf("%d 首", n))
		}
		if desc := strings.TrimSpace(text(fields["desc"])); desc != "" {
			if len([]rune(desc)) > 120 {
				desc = string([]rune(desc)[:120]) + "…"
			}
			details = append(details, desc)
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
	if kind == "singer" {
		for _, field := range []string{"musicSize", "AudioCount", "songCount", "songSize", "total"} {
			if entity.Count = num(field); entity.Count > 0 {
				break
			}
		}
	}
	if kind == "playlist" {
		entity.PlayCount = text(fields["play_count"])
		if entity.PlayCount == "" {
			entity.PlayCount = text(fields["playCount"])
		}
		entity.Count = num("total")
		if entity.Count == 0 {
			entity.Count = num("trackCount")
		}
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
	if kind != "singer" && kind != "album" && kind != "playlist" {
		rejected(w, http.StatusBadRequest, "搜索类型只能是歌手、专辑或歌单。")
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if query == "" || len(query) > 120 {
		rejected(w, http.StatusBadRequest, "请输入 1 到 120 个字符的搜索词。")
		return
	}
	source := discoverSource(r)
	page := discoverPage(r)
	var list []json.RawMessage
	var total int
	var hasMore bool
	var err error
	if kind == "playlist" {
		var meta map[string]json.RawMessage
		list, meta, err = a.lxClient().songListSearch(r.Context(), source, query, page)
		if err == nil {
			total, _ = strconv.Atoi(text(meta["total"]))
			hasMore = len(list) >= 20 && (total == 0 || page*20 < total)
		}
	} else {
		list, total, hasMore, err = a.lxClient().searchTypeMeta(r.Context(), query, source, kind, 20, page)
	}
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
	list, err := a.gatherArtistSongs(r.Context(), entry)
	if err != nil {
		lxFailure(w, err)
		return
	}
	songs := a.storeSongs(entry.entity.Source, list, detailSongCap)
	total := len(songs)
	if entry.entity.Count > total {
		total = entry.entity.Count
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"artist": entry.entity, "songs": songs, "total": total,
		"page": 1, "pageSize": 20, "hasMore": len(songs) < total,
	})
}

// gatherArtistSongs returns as many of an artist's songs as lxserver will
// give. Some platforms cap artistSongs at 20 (Kuwo) while the singer row
// reports hundreds, so: probe page 2 (builds honouring page/limit), then
// supplement from singer-name song search filtered to this artist.
func (a *app) gatherArtistSongs(ctx context.Context, entry entityEntry) ([]json.RawMessage, error) {
	source := entry.entity.Source
	first, err := a.lxClient().artistSongs(ctx, entry.rawID, source)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var all []json.RawMessage
	add := func(list []json.RawMessage, filterArtist bool) int {
		added := 0
		for _, raw := range list {
			song, ok := decodeSong(source, raw)
			if !ok || seen[song.ID] {
				continue
			}
			if filterArtist && !singerMatches(entry.entity.Name, song.Singer) {
				continue
			}
			seen[song.ID] = true
			all = append(all, raw)
			added++
			if len(all) >= detailSongCap {
				break
			}
		}
		return added
	}
	add(first, false)
	target := entry.entity.Count
	if target <= 0 || len(all) >= target || len(first) < 20 {
		return all, nil
	}
	if target > detailSongCap {
		target = detailSongCap
	}
	// Probe whether this lxserver honours page: page 2 with new songs
	// means real pagination; fetch the rest in parallel batches.
	if page2, err := a.lxClient().artistSongsPage(ctx, entry.rawID, source, 2, 20); err == nil && add(page2, false) > 0 {
		pages := (target + 19) / 20
		for start := 3; start <= pages && len(all) < target; start += 5 {
			lists := make([][]json.RawMessage, 5)
			var wg sync.WaitGroup
			for i := 0; i < 5 && start+i <= pages; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					lists[i], _ = a.lxClient().artistSongsPage(ctx, entry.rawID, source, start+i, 20)
				}(i)
			}
			wg.Wait()
			added := 0
			for _, list := range lists {
				added += add(list, false)
			}
			if added == 0 {
				break
			}
		}
		if len(all) >= target {
			return all, nil
		}
	}
	// Supplement via song search (Kuwo etc.): pages in parallel batches,
	// keep only this artist's songs, dedupe against artistSongs.
	for start := 1; len(all) < target && start <= 30; start += 5 {
		lists := make([][]json.RawMessage, 5)
		var wg sync.WaitGroup
		for i := 0; i < 5; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				lists[i], _ = a.lxClient().searchPage(ctx, entry.entity.Name, source, 20, start+i)
			}(i)
		}
		wg.Wait()
		added, rows := 0, 0
		for _, list := range lists {
			rows += len(list)
			added += add(list, true)
		}
		if rows == 0 || added == 0 {
			break
		}
	}
	return all, nil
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

type playlistTag struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func decodeTags(raw json.RawMessage) []playlistTag {
	var rows []map[string]json.RawMessage
	if json.Unmarshal(raw, &rows) != nil {
		// Some platforms group tags: {"语种":[{id,name}], ...}
		var groups map[string][]map[string]json.RawMessage
		if json.Unmarshal(raw, &groups) != nil {
			return nil
		}
		for _, group := range groups {
			rows = append(rows, group...)
		}
	}
	// Grouped tags: [{name: group, list: [{id, name}]}]
	flat := []map[string]json.RawMessage{}
	for _, row := range rows {
		var children []map[string]json.RawMessage
		if json.Unmarshal(row["list"], &children) == nil && len(children) > 0 {
			flat = append(flat, children...)
		} else {
			flat = append(flat, row)
		}
	}
	rows = flat
	seen := map[string]bool{}
	tags := []playlistTag{}
	for _, row := range rows {
		id := text(row["id"])
		name := text(row["name"])
		if id == "" || name == "" || seen[id] {
			continue
		}
		seen[id] = true
		tags = append(tags, playlistTag{ID: id, Name: name})
		if len(tags) >= 80 {
			break
		}
	}
	return tags
}

// GET /api/mihome/playlist-tags?source=
func (a *app) playlistTags(w http.ResponseWriter, r *http.Request) {
	source := discoverSource(r)
	meta, err := a.lxClient().songListTags(r.Context(), source)
	if err != nil {
		lxFailure(w, err)
		return
	}
	tags := decodeTags(meta["hotTag"])
	if len(tags) == 0 {
		tags = decodeTags(meta["tags"])
	}
	// sortList ids may be numbers (tx); decodeTags normalises via text().
	sorts := decodeTags(meta["sortList"])
	writeJSON(w, http.StatusOK, map[string]any{"source": source, "tags": tags, "sorts": sorts})
}

// GET /api/mihome/playlists?source=&tag=&sort=&page=&q=
func (a *app) playlists(w http.ResponseWriter, r *http.Request) {
	source := discoverSource(r)
	page := discoverPage(r)
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	var list []json.RawMessage
	var meta map[string]json.RawMessage
	var err error
	if query != "" {
		if len(query) > 120 {
			rejected(w, http.StatusBadRequest, "请输入 1 到 120 个字符的搜索词。")
			return
		}
		list, meta, err = a.lxClient().songListSearch(r.Context(), source, query, page)
	} else {
		sortID := strings.TrimSpace(r.URL.Query().Get("sort"))
		if sortID == "" {
			sortID = "hot"
		}
		if len(sortID) > 40 || len(r.URL.Query().Get("tag")) > 120 {
			rejected(w, http.StatusBadRequest, "歌单参数无效。")
			return
		}
		list, meta, err = a.lxClient().songList(r.Context(), source, sortID, r.URL.Query().Get("tag"), page)
	}
	if err != nil {
		lxFailure(w, err)
		return
	}
	items := make([]lxEntity, 0, len(list))
	for _, raw := range list {
		if entry, ok := decodeEntity("playlist", source, raw); ok {
			a.storeEntity(entry)
			items = append(items, entry.entity)
		}
	}
	total, _ := strconv.Atoi(text(meta["total"]))
	limit, _ := strconv.Atoi(text(meta["limit"]))
	if limit <= 0 {
		limit = len(list)
	}
	hasMore := len(list) > 0 && (total == 0 || page*limit < total)
	if total >= 99999 {
		hasMore = len(list) > 0
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items": items, "source": source, "page": page, "total": total, "limit": limit, "hasMore": hasMore,
	})
}

// GET /api/mihome/playlist?id=<opaque>&page=
func (a *app) playlistDetail(w http.ResponseWriter, r *http.Request) {
	entry, ok := a.takeEntity(r.URL.Query().Get("id"))
	if !ok || entry.entity.Kind != "playlist" {
		rejected(w, http.StatusNotFound, "歌单结果已过期，请重新打开。")
		return
	}
	page := discoverPage(r)
	list, meta, err := a.lxClient().songListDetail(r.Context(), entry.entity.Source, entry.rawID, page)
	if err != nil {
		lxFailure(w, err)
		return
	}
	playlist := entry.entity
	var info map[string]json.RawMessage
	if json.Unmarshal(meta["info"], &info) == nil {
		if name := text(info["name"]); name != "" {
			playlist.Name = name
		}
		if author := text(info["author"]); author != "" {
			playlist.Singer = author
		}
		if desc := strings.TrimSpace(text(info["desc"])); desc != "" {
			if len([]rune(desc)) > 300 {
				desc = string([]rune(desc)[:300]) + "…"
			}
			playlist.Detail = desc
		}
		if play := text(info["play_count"]); play != "" {
			playlist.PlayCount = play
		}
	}
	total, _ := strconv.Atoi(text(meta["total"]))
	limit, _ := strconv.Atoi(text(meta["limit"]))
	songs := a.storeSongs(entry.entity.Source, list, 0)
	if total < len(songs) {
		total = len(songs)
	}
	// Page size is the platform limit, not len(list): a short final page
	// must not look like more pages, and total==0 with a full page must
	// not truncate. Platforms ignoring page are deduped by the client.
	hasMore := false
	if len(list) > 0 {
		if limit > 0 {
			hasMore = len(list) >= limit && (total == 0 || page*limit < total)
		} else {
			hasMore = total > page*len(list)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"playlist": playlist, "songs": songs, "page": page, "total": total,
		"hasMore": hasMore,
	})
}
