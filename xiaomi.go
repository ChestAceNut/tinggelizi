package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1" // Xiaomi's service-ticket protocol requires this digest.
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	accountURL = "https://account.xiaomi.com"
	minaURL    = "https://api2.mina.mi.com"
	maxReply   = 1 << 20
)

// Xiaomi hands out regional hosts per account (for example a login poll on
// c3.lp.account.xiaomi.com). Allow only its own domains, still over HTTPS on
// the default port, so a tampered reply cannot point this process at another host.
var trustedDomains = []string{"xiaomi.com", "mi.com", "mijia.tech", "xiaoaisound.com"}

func trustedHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, domain := range trustedDomains {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return true
		}
	}
	return false
}

var (
	errProvider = errors.New("xiaomi service unavailable or unexpected reply")
	errExpired  = errors.New("xiaomi authorization expired or denied")
)

type xiaomi struct{ transport http.RoundTripper }

type challenge struct {
	deviceID  string
	pollURL   string
	jar       http.CookieJar
	image     []byte
	imageType string
	expires   time.Time
	nonzero   int
	lastPoll  time.Time
	polling   bool // Guarded by browserSession.mu; only one long poll per QR challenge.
}

type authorization struct {
	deviceID, userID, serviceToken string
	// passToken/cUserID are the long-lived account grant from QR login.
	// serviceToken only lives ~12h (songloft-plugin-miot
	// SERVICE_TOKEN_VALID_HOURS); the plugin persists passToken and
	// exchanges it for a fresh serviceToken instead of dropping login.
	passToken, cUserID string
	expiresAt          time.Time
}

type speaker struct {
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Hardware   string   `json:"hardware,omitempty"`
	Model      string   `json:"model,omitempty"`
	Presence   string   `json:"presence,omitempty"`
	IP         string   `json:"ip,omitempty"`
	MAC        string   `json:"mac,omitempty"`
	SSID       string   `json:"ssid,omitempty"`
	Signal     string   `json:"signal,omitempty"`
	Owner      string   `json:"owner,omitempty"`
	SharedWith []string `json:"sharedWith,omitempty"`
	Accessible bool     `json:"accessible,omitempty"` // server-computed: this user may control it
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("system random source unavailable")
	}
	return hex.EncodeToString(b)
}

func fromProvider(base, ref string) (*url.URL, error) {
	if strings.TrimSpace(ref) == "" {
		return nil, errProvider
	}
	origin, err := url.Parse(base)
	if err != nil {
		return nil, errProvider
	}
	u, err := origin.Parse(ref)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Fragment != "" || (u.Port() != "" && u.Port() != "443") || !trustedHost(u.Hostname()) {
		return nil, errProvider
	}
	return u, nil
}

// stageError keeps a short, secret-free marker of where the upstream flow stopped.
func stageError(stage string, err error) error {
	return fmt.Errorf("%s: %w", stage, err)
}

func (x xiaomi) get(ctx context.Context, address, deviceID string, jar http.CookieJar, cookies ...*http.Cookie) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, nil, errProvider
	}
	req.Header.Set("User-Agent", "Android-7.1.1-1.0.0-ONEPLUS A3010-136-"+deviceID+" APP/xiaomi.smarthome APPV/62830")
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	client := http.Client{Transport: x.transport, Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return nil, nil, errProvider
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxReply+1))
	if err != nil || len(body) > maxReply {
		return nil, nil, errProvider
	}
	return res, body, nil
}

func cookie(name, value string) *http.Cookie { return &http.Cookie{Name: name, Value: value} }

func decodeReply(body []byte, out any) error {
	body = bytes.TrimSpace(bytes.TrimPrefix(bytes.TrimSpace(body), []byte("&&&START&&&")))
	if json.Unmarshal(body, out) != nil {
		return errProvider
	}
	return nil
}

// Some responses use JSON numbers and some use strings. Never round an opaque ID or nonce.
func text(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		return n.String()
	}
	return ""
}

func serviceLogin(sid string) string {
	return accountURL + "/pass/serviceLogin?sid=" + sid + "&_json=true"
}

// QR-only sign-in, following the user-confirmed mijia → micoapi flow in songloft-plugin-miot.
func (x xiaomi) begin(ctx context.Context) (*challenge, error) {
	ctx, cancel := context.WithTimeout(ctx, 18*time.Second)
	defer cancel()
	device := randomHex(16)
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, errProvider
	}
	sdk := cookie("sdkVersion", "3.8.6")
	deviceCookie := cookie("deviceId", device)
	res, body, err := x.get(ctx, serviceLogin("mijia"), device, jar, sdk, deviceCookie)
	var init struct {
		Sign     string `json:"_sign"`
		QS       string `json:"qs"`
		Callback string `json:"callback"`
	}
	if err != nil || res.StatusCode != http.StatusOK || decodeReply(body, &init) != nil || init.Sign == "" || init.QS == "" || init.Callback == "" {
		return nil, stageError("serviceLogin", errProvider)
	}
	query := url.Values{
		"sid": {"mijia"}, "_qrsize": {"240"}, "_json": {"true"},
		"_dc":   {strconv.FormatInt(time.Now().UnixMilli(), 10)},
		"_sign": {init.Sign}, "qs": {init.QS}, "callback": {init.Callback},
	}
	res, body, err = x.get(ctx, accountURL+"/longPolling/loginUrl?"+query.Encode(), device, jar, sdk, deviceCookie)
	var qr struct {
		Code    json.RawMessage `json:"code"`
		QR      string          `json:"qr"`
		LP      string          `json:"lp"`
		Timeout json.RawMessage `json:"timeout"`
	}
	if err != nil || res.StatusCode != http.StatusOK || decodeReply(body, &qr) != nil || (len(qr.Code) > 0 && text(qr.Code) != "0") {
		return nil, stageError("loginUrl", errProvider)
	}
	pollURL, err := fromProvider(accountURL, qr.LP)
	if err != nil {
		return nil, stageError("poll address", err)
	}
	imageURL, err := fromProvider(accountURL, qr.QR)
	if err != nil {
		return nil, stageError("QR image address", err)
	}
	ttl := 2 * time.Minute
	if n, err := strconv.Atoi(text(qr.Timeout)); err == nil && n > 0 && n <= 300 {
		ttl = time.Duration(n) * time.Second
	}
	expires := time.Now().Add(ttl)
	res, image, err := x.get(ctx, imageURL.String(), device, jar, sdk, deviceCookie)
	if err != nil || res.StatusCode != http.StatusOK {
		return nil, stageError("QR image", errProvider)
	}
	imageType := http.DetectContentType(image)
	switch imageType {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
	default:
		return nil, stageError("QR image type", errProvider)
	}
	return &challenge{deviceID: device, jar: jar, pollURL: pollURL.String(), image: image, imageType: imageType, expires: expires}, nil
}

func (x xiaomi) poll(ctx context.Context, qr *challenge) (*authorization, error) {
	if !time.Now().Before(qr.expires) {
		return nil, errExpired
	}
	wait, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	res, body, err := x.get(wait, qr.pollURL, qr.deviceID, qr.jar, cookie("sdkVersion", "3.8.6"), cookie("deviceId", qr.deviceID))
	if err != nil {
		if errors.Is(wait.Err(), context.DeadlineExceeded) {
			return nil, nil
		}
		return nil, stageError("poll", err)
	}
	if res.StatusCode == http.StatusForbidden {
		return nil, errExpired
	}
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusNoContent {
		return nil, errProvider
	}
	if res.StatusCode == http.StatusNoContent || len(bytes.TrimSpace(body)) == 0 {
		return nil, nil
	}
	var grant struct {
		Code  json.RawMessage `json:"code"`
		User  json.RawMessage `json:"userId"`
		CUser json.RawMessage `json:"cUserId"`
		Pass  string          `json:"passToken"`
	}
	if decodeReply(body, &grant) != nil {
		return nil, errProvider
	}
	if len(grant.Code) > 0 && text(grant.Code) != "0" {
		qr.nonzero++
		if qr.nonzero >= 2 {
			return nil, errExpired
		}
		return nil, nil
	}
	qr.nonzero = 0
	user := text(grant.User)
	if user == "" || grant.Pass == "" {
		return nil, nil
	}
	return x.exchange(ctx, qr.deviceID, user, text(grant.CUser), grant.Pass)
}

func (x xiaomi) exchange(ctx context.Context, device, user, cuser, grant string) (*authorization, error) {
	token, _, uid, err := x.exchangeSID(ctx, "micoapi", device, user, cuser, grant)
	if err != nil {
		return nil, err
	}
	return &authorization{deviceID: device, userID: uid, serviceToken: token,
		passToken: grant, cUserID: cuser, expiresAt: time.Now().Add(12 * time.Hour)}, nil
}

// refresh exchanges the persisted passToken for a fresh micoapi
// serviceToken, like songloft-plugin-miot refreshByPassToken/relogin.
func (x xiaomi) refresh(ctx context.Context, auth *authorization) (*authorization, error) {
	if auth == nil || auth.passToken == "" {
		return nil, errExpired
	}
	return x.exchange(ctx, auth.deviceID, auth.userID, auth.cUserID, auth.passToken)
}

func (x xiaomi) exchangeSID(ctx context.Context, sid, device, user, cuser, grant string) (string, string, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	cookies := []*http.Cookie{cookie("passToken", grant), cookie("userId", user), cookie("deviceId", device), cookie("sdkVersion", "3.8.6")}
	if cuser != "" {
		cookies = append(cookies, cookie("cUserId", cuser))
	}
	res, body, err := x.get(ctx, serviceLogin(sid), device, nil, cookies...)
	var ticket struct {
		Code     json.RawMessage `json:"code"`
		User     json.RawMessage `json:"userId"`
		Nonce    json.RawMessage `json:"nonce"`
		Key      string          `json:"ssecurity"`
		Location string          `json:"location"`
	}
	if err != nil || res.StatusCode != http.StatusOK || decodeReply(body, &ticket) != nil {
		return "", "", "", errProvider
	}
	if text(ticket.Code) == "70016" {
		return "", "", "", errExpired
	}
	if text(ticket.Code) != "0" || ticket.Key == "" || text(ticket.Nonce) == "" {
		return "", "", "", errProvider
	}
	if uid := text(ticket.User); uid != "" {
		user = uid
	}
	next, err := fromProvider(accountURL, ticket.Location)
	if err != nil {
		return "", "", "", stageError("ticket location", err)
	}
	sum := sha1.Sum([]byte("nonce=" + text(ticket.Nonce) + "&" + ticket.Key))
	// Keep the original provider query intact; it may include a signed value.
	if next.RawQuery != "" {
		next.RawQuery += "&"
	}
	next.RawQuery += url.Values{"_userIdNeedEncrypt": {"true"}, "clientSign": {base64.StdEncoding.EncodeToString(sum[:])}}.Encode()
	for hop := 0; hop < 6; hop++ {
		ret, _, err := x.get(ctx, next.String(), device, nil) // Never forward the account grant to the callback.
		if err != nil || ret.StatusCode < 200 || ret.StatusCode >= 400 {
			return "", "", "", errProvider
		}
		for _, c := range ret.Cookies() {
			if c.Name == "serviceToken" && c.Value != "" && c.Value != "EXPIRED" && c.MaxAge >= 0 {
				return c.Value, ticket.Key, user, nil
			}
		}
		if ret.StatusCode < 300 {
			break
		}
		next, err = fromProvider(next.String(), ret.Header.Get("Location"))
		if err != nil {
			return "", "", "", err
		}
	}
	return "", "", "", errProvider
}

func (x xiaomi) speakers(ctx context.Context, auth *authorization) ([]speaker, error) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	cookies := []*http.Cookie{cookie("userId", auth.userID), cookie("serviceToken", auth.serviceToken), cookie("channel", "MI_APP_STORE")}
	// fetch returns a short secret-free status (ok/httpNNN/codeNNN/badjson)
	// so the diagnostic line can say why an extra source failed (the
	// user's v3 device_list fails while v2 works; mijia 401 is expected
	// for a micoapi token).
	fetch := func(version string, master bool) ([]map[string]any, string, error) {
		address := minaURL + "/admin/" + version + "/device_list?requestId=app_android_" + randomHex(12)
		if master {
			address += "&master=1"
		}
		res, body, err := x.get(ctx, address, auth.deviceID, nil, cookies...)
		if err != nil {
			return nil, "fail", err
		}
		if res.StatusCode == 401 || res.StatusCode == 403 {
			return nil, "http" + strconv.Itoa(res.StatusCode), errExpired
		}
		var result struct {
			Code json.RawMessage  `json:"code"`
			Data []map[string]any `json:"data"`
		}
		if decodeReply(body, &result) != nil {
			return nil, "badjson", errProvider
		}
		if res.StatusCode != http.StatusOK {
			return nil, "http" + strconv.Itoa(res.StatusCode), errProvider
		}
		if text(result.Code) != "0" {
			if text(result.Code) == "401" {
				return nil, "code401", errExpired
			}
			return nil, "code" + sanitizeDiagToken(text(result.Code)), errProvider
		}
		return result.Data, "ok", nil
	}
	rows, _, err := fetch("v2", true)
	if err != nil {
		return nil, err
	}
	// Capture doc notes /admin/v3/device_list carries extra device fields
	// and api.mijia.tech is the Mi Home device-list source. Some accounts
	// return mac only from v2/v3 (ip/ssid empty), so merge every extra
	// source by deviceID/mac and deep-search the merged row. Extra sources
	// beyond v3 are only queried while net info is still missing.
	sources := []string{}
	merge := func(extra []map[string]any) { mergeDeviceRows(rows, extra) }
	missingNet := func() bool {
		for _, r := range rows {
			if n := deepNetInfo(r); n.ip == "" || n.ssid == "" || n.signal == "" {
				return true
			}
		}
		return len(rows) == 0
	}
	if extra, status, err := fetch("v3", true); err == nil {
		merge(extra)
		sources = append(sources, "v3:ok")
	} else {
		sources = append(sources, "v3:"+status)
	}
	if missingNet() {
		for _, version := range []string{"v3", "v2"} {
			if extra, status, err := fetch(version, false); err == nil {
				merge(extra)
				sources = append(sources, version+"-nomaster:ok")
			} else {
				sources = append(sources, version+"-nomaster:"+status)
			}
			if !missingNet() {
				break
			}
		}
	}
	if missingNet() && auth.passToken != "" {
		if extra, status := x.miioDevices(ctx, auth); len(extra) > 0 {
			merge(extra)
			sources = append(sources, "miio:ok")
		} else {
			sources = append(sources, "miio:"+status)
		}
	}
	if missingNet() && auth.passToken != "" {
		if extra, status := x.mijiaDevices(ctx, auth); len(extra) > 0 {
			merge(extra)
			sources = append(sources, "mijia:ok")
		} else {
			sources = append(sources, "mijia:"+status)
		}
	}
	devices := make([]speaker, 0, len(rows))
	seen := map[string]bool{}
	for _, d := range rows {
		id := strField(d, "deviceID", "deviceId", "id")
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		name := strField(d, "alias", "name")
		if name == "" {
			name = "小爱音箱"
		}
		presence := strings.ToLower(strField(d, "presence"))
		if presence != "online" && presence != "offline" {
			presence = ""
		}
		netInfo := deepNetInfo(d)
		if netInfo.ip == "" || netInfo.ssid == "" || netInfo.signal == "" {
			missing := []string{}
			if netInfo.ip == "" {
				missing = append(missing, "ip")
			}
			if netInfo.ssid == "" {
				missing = append(missing, "ssid")
			}
			if netInfo.signal == "" {
				missing = append(missing, "signal")
			}
			// Diagnostic: raw field key paths only, never values, so the
			// user can paste this line to identify the real field names.
			keys := keyPaths(d)
			shapes := valueShapes(d, "address", "ssid", "deviceProfile", "brokerEndpoint", "presence")
			logNetDiag(strings.Join(missing, ",")+strings.Join(keys, ",")+strings.Join(shapes, ","),
				fmt.Sprintf("mihome device net diag missing=%s sources=%s shapes=[%s] keys=[%s]",
					strings.Join(missing, ","), strings.Join(sources, " "), strings.Join(shapes, " "), strings.Join(keys, " ")))
		}
		devices = append(devices, speaker{
			ID: id, Name: name, Hardware: strField(d, "hardware"), Model: strField(d, "model"), Presence: presence,
			IP: netInfo.ip, MAC: strField(d, "mac"), SSID: netInfo.ssid, Signal: netInfo.signal,
		})
	}
	return devices, nil
}

func rowKeys(r map[string]any) []string {
	keys := []string{}
	for _, k := range []string{
		strField(r, "deviceID"), strField(r, "deviceId"), strField(r, "id"),
		strField(r, "did"), strField(r, "miotDID"), strField(r, "miotDid"),
		normalizeMAC(strField(r, "mac")),
	} {
		if k != "" {
			keys = append(keys, k)
		}
	}
	return keys
}

// mergeDeviceRows merges extra-source rows into the main rows by DID,
// deviceID or MAC. Conflicting DIDs prevent a weaker key from joining rows.
// Empty values in the main row (the user's v2 row carries
// ssid:"" / address:"") must not block a real value from another source,
// so empties are overwritten; nested maps merge recursively.
func mergeDeviceRows(rows, extra []map[string]any) {
	for _, r := range rows {
		for _, e := range extra {
			if sameDeviceRow(r, e) {
				mergeRow(r, e)
			}
		}
	}
}

func sameDeviceRow(a, b map[string]any) bool {
	didA := strField(a, "miotDID", "miotDid", "did")
	didB := strField(b, "miotDID", "miotDid", "did")
	if didA != "" && didB != "" && didA != didB {
		return false
	}
	keys := make(map[string]struct{}, len(rowKeys(a)))
	for _, key := range rowKeys(a) {
		keys[key] = struct{}{}
	}
	for _, key := range rowKeys(b) {
		if _, ok := keys[key]; ok {
			return true
		}
	}
	return false
}

func mergeRow(dst, src map[string]any) {
	for key, v := range src {
		if cur, exists := dst[key]; exists {
			curMap, curIsMap := cur.(map[string]any)
			srcMap, srcIsMap := v.(map[string]any)
			if curIsMap && srcIsMap {
				mergeRow(curMap, srcMap)
				continue
			}
			if !isEmptyValue(cur) {
				continue
			}
		}
		dst[key] = v
	}
}

func isEmptyValue(v any) bool {
	switch typed := v.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(typed) == ""
	case map[string]any:
		return len(typed) == 0
	case []any:
		return len(typed) == 0
	}
	return false
}

// sanitizeDiagToken keeps a provider code safe for the one-line diag log.
func sanitizeDiagToken(v string) string {
	var b strings.Builder
	for _, r := range v {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '-' {
			b.WriteRune(r)
		}
		if b.Len() >= 12 {
			break
		}
	}
	if b.Len() == 0 {
		return "?"
	}
	return b.String()
}

// valueShapes describes the shape (never the value) of selected fields:
// type, length and structural flags, so a pasted diag line shows whether
// address/ssid/deviceProfile are empty, an IP, JSON-ish, quoted, etc.
func valueShapes(row map[string]any, fields ...string) []string {
	shapes := []string{}
	for _, field := range fields {
		v, ok := row[field]
		if !ok {
			shapes = append(shapes, field+"=absent")
			continue
		}
		switch typed := v.(type) {
		case nil:
			shapes = append(shapes, field+"=null")
		case string:
			trimmed := strings.TrimSpace(typed)
			flags := []string{}
			switch {
			case trimmed == "":
				flags = append(flags, "empty")
			case net.ParseIP(trimmed) != nil:
				flags = append(flags, "ip")
			default:
				if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
					flags = append(flags, "jsonish")
				}
				if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
					flags = append(flags, "quoted")
				}
				if ipv4Pattern.MatchString(trimmed) {
					flags = append(flags, "has-ipv4")
				}
				if strings.Contains(trimmed, ":") {
					flags = append(flags, "has-colon")
				}
				if strings.Contains(trimmed, ".") {
					flags = append(flags, "has-dot")
				}
				if len(flags) == 0 {
					flags = append(flags, "text")
				}
			}
			shapes = append(shapes, fmt.Sprintf("%s=str:len%d:%s", field, len([]rune(typed)), strings.Join(flags, ",")))
		case map[string]any:
			shapes = append(shapes, fmt.Sprintf("%s=map:keys%d", field, len(typed)))
		case []any:
			shapes = append(shapes, fmt.Sprintf("%s=array:len%d", field, len(typed)))
		case float64:
			shapes = append(shapes, field+"=num")
		case bool:
			shapes = append(shapes, field+"=bool")
		default:
			shapes = append(shapes, field+"=other")
		}
	}
	return shapes
}

var ipv4Pattern = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)

func normalizeMAC(mac string) string {
	return strings.ToLower(strings.NewReplacer(":", "", "-", "", ".", "").Replace(strings.TrimSpace(mac)))
}

// mijiaDevices tries the Mi Home device list (api.mijia.tech, per capture
// doc). Its rows commonly carry localip/mac/ssid. Best effort only: the
// micoapi token may not authorize it, and failure never breaks speakers().
func (x xiaomi) mijiaDevices(ctx context.Context, auth *authorization) ([]map[string]any, string) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	form := url.Values{"data": {`{"getVirtualModel":true,"getHuamiDevices":1,"get_split_device":false,"support_smart_home":true}`}}
	res, body, err := x.postForm(ctx, "https://api.mijia.tech/app/home/device_list", auth.deviceID, form,
		cookie("userId", auth.userID), cookie("serviceToken", auth.serviceToken), cookie("channel", "MI_APP_STORE"))
	if err != nil {
		return nil, "fail"
	}
	if res.StatusCode != http.StatusOK {
		return nil, "http" + strconv.Itoa(res.StatusCode)
	}
	rows := parseMijiaDevices(body)
	if len(rows) == 0 {
		return nil, "empty"
	}
	return rows, "ok"
}

// parseMijiaDevices collects device-shaped objects (mac/localip/ssid/did)
// anywhere in the reply, without assuming one exact envelope.
func parseMijiaDevices(body []byte) []map[string]any {
	var root any
	if decodeReply(body, &root) != nil {
		return nil
	}
	rows := []map[string]any{}
	seen := map[string]bool{}
	var walk func(any, int)
	walk = func(node any, depth int) {
		if depth > 8 {
			return
		}
		switch typed := node.(type) {
		case map[string]any:
			if strField(typed, "mac") != "" || strField(typed, "localip", "localIp", "ip") != "" || strField(typed, "ssid") != "" {
				key := normalizeMAC(strField(typed, "mac")) + "|" + strField(typed, "did", "deviceID", "id")
				if !seen[key] {
					seen[key] = true
					rows = append(rows, typed)
				}
			}
			for _, v := range typed {
				walk(v, depth+1)
			}
		case []any:
			for _, v := range typed {
				walk(v, depth+1)
			}
		}
	}
	walk(root, 0)
	return rows
}

type netInfo struct{ ip, ssid, signal string }

// deepNetInfo recursively searches a device row (nested maps, arrays and
// JSON-encoded strings) for ip/ssid/signal under any plausible key name.
// Gateway/DNS/server IPs and BSSID are excluded; private LAN IPs win.
func deepNetInfo(row map[string]any) netInfo {
	type candidate struct {
		value string
		score int
	}
	best := map[string]candidate{}
	consider := func(kind, value string, score int) {
		if cur, ok := best[kind]; !ok || score > cur.score {
			best[kind] = candidate{value, score}
		}
	}
	var walk func(node any, path []string, depth int)
	walk = func(node any, path []string, depth int) {
		if depth > 8 {
			return
		}
		switch typed := node.(type) {
		case map[string]any:
			keys := make([]string, 0, len(typed))
			for k := range typed {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				walk(typed[k], append(path, k), depth+1)
			}
		case []any:
			for _, v := range typed {
				walk(v, path, depth+1)
			}
		case string:
			trimmed := strings.TrimSpace(typed)
			if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
				var parsed any
				if json.Unmarshal([]byte(trimmed), &parsed) == nil {
					walk(parsed, path, depth+1)
					return
				}
			}
			evaluateNetLeaf(path, trimmed, consider)
		case float64:
			evaluateNetLeaf(path, strconv.FormatFloat(typed, 'f', -1, 64), consider)
		}
	}
	walk(row, nil, 0)
	return netInfo{ip: best["ip"].value, ssid: best["ssid"].value, signal: best["signal"].value}
}

func evaluateNetLeaf(path []string, value string, consider func(string, string, int)) {
	if len(path) == 0 || value == "" {
		return
	}
	key := path[len(path)-1]
	tokens := keyTokens(key)
	joined := strings.Join(tokens, "")
	pathJoined := strings.Join(keyTokens(strings.Join(path, " ")), "")
	has := func(words ...string) bool {
		for _, w := range words {
			for _, t := range tokens {
				if t == w {
					return true
				}
			}
		}
		return false
	}
	// Mina rows carry the speaker LAN address in a plain "address" field
	// (bare IP, host:port, URL or JSON-ish text) and sometimes nested in
	// deviceProfile. Extract a private IPv4 from such fields; broker /
	// endpoint fields point at Xiaomi cloud and are excluded.
	if has("address", "addr") && !has("broker", "remote", "server", "gateway", "dns", "wan", "public", "external", "mac") {
		for _, found := range ipv4Pattern.FindAllString(value, -1) {
			if parsed := net.ParseIP(found); parsed != nil && parsed.IsPrivate() {
				consider("ip", found, 4)
				break
			}
		}
	}
	// IP: ip/ipv4 token in key, or a private IPv4 under a network-ish path.
	if parsed := net.ParseIP(value); parsed != nil && parsed.To4() != nil && value != "0.0.0.0" {
		excluded := has("gateway", "dns", "server", "wan", "public", "external", "host", "remote", "broadcast", "mask", "subnet")
		if !excluded {
			score := 0
			switch {
			case has("ip", "ipv4") || strings.HasPrefix(joined, "ip") ||
				(strings.HasSuffix(joined, "ip") && !strings.HasSuffix(joined, "ship")):
				score = 2
			case strings.Contains(pathJoined, "wifi") || strings.Contains(pathJoined, "network") || strings.Contains(pathJoined, "lan") || strings.Contains(pathJoined, "deviceprofile") || strings.Contains(pathJoined, "profile"):
				score = 1
			}
			if score > 0 {
				if parsed.IsPrivate() {
					score += 2
				}
				if has("local", "lan", "wifi", "device") {
					score++
				}
				consider("ip", value, score)
			}
		}
		return
	}
	// SSID: ssid (not bssid), wifi name, ap name. Never a MAC/IP lookalike.
	if (strings.Contains(joined, "ssid") && !strings.Contains(joined, "bssid")) ||
		joined == "wifiname" || joined == "apname" || (has("wifi") && has("name")) {
		ssid := strings.TrimSpace(value)
		if len(ssid) >= 2 && ssid[0] == '"' && ssid[len(ssid)-1] == '"' {
			if unquoted, err := strconv.Unquote(ssid); err == nil {
				ssid = strings.TrimSpace(unquoted)
			} else {
				ssid = strings.Trim(ssid, "\"")
			}
		}
		lower := strings.ToLower(ssid)
		if ssid != "" && len(ssid) <= 64 && !looksLikeMAC(ssid) &&
			lower != "<unknown ssid>" && lower != "unknown" && lower != "null" && ssid != "0" {
			consider("ssid", ssid, 2)
		}
		return
	}
	// Signal: rssi/signal numeric, dBm negative preferred.
	if strings.Contains(joined, "rssi") || has("signal") {
		if n, err := strconv.ParseFloat(value, 64); err == nil && n != 0 && n >= -100 && n <= 100 {
			score := 1
			if n < 0 {
				score = 2
			}
			consider("signal", strconv.FormatFloat(n, 'f', -1, 64), score)
		}
	}
}

func looksLikeMAC(value string) bool {
	parts := strings.FieldsFunc(value, func(r rune) bool { return r == ':' || r == '-' })
	if len(parts) != 6 {
		return false
	}
	for _, p := range parts {
		if len(p) != 2 {
			return false
		}
		if _, err := strconv.ParseUint(p, 16, 8); err != nil {
			return false
		}
	}
	return true
}

// keyTokens splits camelCase / snake_case / dotted keys into lowercase words.
func keyTokens(key string) []string {
	var tokens []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			tokens = append(tokens, strings.ToLower(cur.String()))
			cur.Reset()
		}
	}
	runes := []rune(key)
	for i, r := range runes {
		switch {
		case r == '_' || r == '-' || r == '.' || r == ' ':
			flush()
		case r >= 'A' && r <= 'Z' && cur.Len() > 0 && i+1 < len(runes) && runes[i+1] >= 'a' && runes[i+1] <= 'z':
			flush()
			cur.WriteRune(r)
		case r >= 'A' && r <= 'Z' && cur.Len() > 0 && runes[i-1] >= 'a' && runes[i-1] <= 'z':
			flush()
			cur.WriteRune(r)
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return tokens
}

// keyPaths lists nested field key paths (names only, no values) for the
// diagnostic log line.
func keyPaths(row map[string]any) []string {
	seen := map[string]bool{}
	paths := []string{}
	var walk func(node any, path string, depth int)
	walk = func(node any, path string, depth int) {
		if depth > 6 || len(paths) >= 160 {
			return
		}
		switch typed := node.(type) {
		case map[string]any:
			keys := make([]string, 0, len(typed))
			for k := range typed {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				p := k
				if path != "" {
					p = path + "." + k
				}
				if !seen[p] {
					seen[p] = true
					paths = append(paths, p)
				}
				walk(typed[k], p, depth+1)
			}
		case []any:
			for _, v := range typed {
				walk(v, path+"[]", depth+1)
			}
		case string:
			trimmed := strings.TrimSpace(typed)
			if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
				var parsed any
				if json.Unmarshal([]byte(trimmed), &parsed) == nil {
					walk(parsed, path, depth+1)
				}
			}
		}
	}
	walk(row, "", 0)
	sort.Strings(paths)
	return paths
}

var (
	netDiagMu   sync.Mutex
	netDiagSeen = map[string]time.Time{}
)

// logNetDiag throttles the missing-net diagnostic to once per signature
// per 10 minutes so device refreshes do not spam the server log.
func logNetDiag(signature, message string) {
	netDiagMu.Lock()
	defer netDiagMu.Unlock()
	if last, ok := netDiagSeen[signature]; ok && time.Since(last) < 10*time.Minute {
		return
	}
	netDiagSeen[signature] = time.Now()
	log.Print(message)
}

// strField reads the first non-empty string/number among keys, also looking
// inside nested wifi/network objects some firmware returns.
func strField(d map[string]any, keys ...string) string {
	for _, k := range keys {
		switch v := d[k].(type) {
		case string:
			if strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		case float64:
			return strconv.FormatFloat(v, 'f', -1, 64)
		}
	}
	for _, nest := range []string{"wifi", "network", "wlan"} {
		if sub, ok := d[nest].(map[string]any); ok {
			if v := strField(sub, keys...); v != "" {
				return v
			}
		}
	}
	return ""
}

// ---- Speaker control (ubus) ----

type playback struct {
	Status         int                 `json:"status"` // 1 playing, 2 paused/transitioning
	Volume         int                 `json:"volume"`
	LoopType       int                 `json:"loopType"`
	SelectedDevice string              `json:"selectedDevice,omitempty"`
	AudioID        string              `json:"audioId,omitempty"`
	Title          string              `json:"title,omitempty"`
	Name           string              `json:"name,omitempty"`
	Artist         string              `json:"artist,omitempty"`
	Album          string              `json:"album,omitempty"`
	Cover          string              `json:"cover,omitempty"`
	LyricID        string              `json:"lyricId,omitempty"`
	Position       int64               `json:"positionMs"`
	Duration       int64               `json:"durationMs"`
	Tracks         []string            `json:"tracks,omitempty"`
	Queue          []speakerQueueEntry `json:"queue"`
	QueueIndex     int                 `json:"queueIndex"`
	QueueRevision  uint64              `json:"queueRevision"`
	QueueMessage   string              `json:"queueMessage,omitempty"`
	// QueueLoopType is 听个栗子's desired mode (official values), which
	// may differ from LoopType until the device applies player_set_loop.
	QueueLoopType int `json:"queueLoopType"`
	// QueueLoopKnown distinguishes an explicit user choice from the
	// sequential default, so a browser may seed its saved preference
	// once without later clobbering the server value.
	QueueLoopKnown bool `json:"queueLoopKnown,omitempty"`
	QueueFinished  bool `json:"queueFinished,omitempty"`
	QueueStopped   bool `json:"queueStopped,omitempty"`
}

type queueItem struct {
	QueueID  string // unique per enqueue; AudioID may repeat for the same song
	AudioID  string
	Title    string
	Name     string
	Artist   string
	Album    string
	Cover    string
	URL      string
	Duration int64
	// Lazy resolution for queued online songs: the item is enqueued with
	// metadata only and the stream URL is resolved in the background (or
	// at play time). Status: pending|resolving|ready|failed ("" = ready
	// when URL is set, e.g. local/voice items).
	SongID     string
	Raw        json.RawMessage
	Quality    string
	Status     string
	ResolveErr string
}

func (x xiaomi) postForm(ctx context.Context, address, deviceID string, form url.Values, cookies ...*http.Cookie) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, address, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, nil, errProvider
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", "Android-7.1.1-1.0.0-ONEPLUS A3010-136-"+deviceID+" APP/xiaomi.smarthome APPV/62830")
	for _, c := range cookies {
		req.AddCookie(c)
	}
	client := http.Client{Transport: x.transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return nil, nil, errProvider
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxReply+1))
	if err != nil || len(body) > maxReply {
		return nil, nil, errProvider
	}
	return res, body, nil
}

type ubusReply struct {
	Code    json.RawMessage `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func (x xiaomi) ubus(ctx context.Context, auth *authorization, device, path, method string, message any, query url.Values) (json.RawMessage, error) {
	encoded, err := json.Marshal(message)
	if err != nil {
		return nil, errProvider
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	form := url.Values{
		"deviceId": {device}, "path": {path}, "method": {method},
		"message": {string(encoded)}, "requestId": {"app_android_" + randomHex(12)},
	}
	address := minaURL + "/remote/ubus"
	if query != nil && len(query) > 0 {
		address += "?" + query.Encode()
	}
	res, body, err := x.postForm(ctx, address, auth.deviceID, form,
		cookie("userId", auth.userID), cookie("serviceToken", auth.serviceToken), cookie("channel", "MI_APP_STORE"))
	if err != nil {
		return nil, err
	}
	if res.StatusCode == 401 || res.StatusCode == 403 {
		return nil, errExpired
	}
	var reply ubusReply
	if res.StatusCode != http.StatusOK || decodeReply(body, &reply) != nil {
		return nil, errProvider
	}
	if code := text(reply.Code); code != "0" {
		if code == "401" {
			return nil, errExpired
		}
		return nil, fmt.Errorf("ubus %s code %s %s", method, code, strings.TrimSpace(reply.Message))
	}
	// The device's own result is nested as a JSON string in data.device_data; code 101/3012
	// means the cloud accepted the command but could not confirm execution.
	if inner := deviceResultCode(reply.Data); inner != 0 && inner != 101 && inner != 3012 {
		return nil, fmt.Errorf("device %s code %d", method, inner)
	}
	return reply.Data, nil
}

func deviceResultCode(data json.RawMessage) int {
	if len(data) == 0 {
		return 0
	}
	var envelope struct {
		DeviceData json.RawMessage `json:"device_data"`
		Code       json.RawMessage `json:"code"`
	}
	if json.Unmarshal(data, &envelope) != nil {
		return 0
	}
	raw := envelope.DeviceData
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		raw = data
	}
	var inner struct {
		Code json.RawMessage `json:"code"`
	}
	if json.Unmarshal(raw, &inner) == nil && len(inner.Code) > 0 {
		if n, err := strconv.Atoi(text(inner.Code)); err == nil {
			return n
		}
	}
	if n, err := strconv.Atoi(text(envelope.Code)); err == nil {
		return n
	}
	return 0
}

func (x xiaomi) playbackStatus(ctx context.Context, auth *authorization, device string) (*playback, error) {
	data, err := x.ubus(ctx, auth, device, "mediaplayer", "player_get_play_status", map[string]any{}, nil)
	if err != nil {
		return nil, err
	}
	var holder struct {
		Info string `json:"info"`
	}
	if len(data) > 0 {
		_ = json.Unmarshal(data, &holder)
	}
	if holder.Info == "" {
		return nil, errProvider
	}
	var info struct {
		Status   json.RawMessage `json:"status"`
		Volume   json.RawMessage `json:"volume"`
		LoopType json.RawMessage `json:"loop_type"`
		Song     struct {
			AudioID    json.RawMessage `json:"audio_id"`
			Position   json.RawMessage `json:"position"`
			Duration   json.RawMessage `json:"duration"`
			Title      string          `json:"title"`
			Name       string          `json:"name"`
			Artist     string          `json:"artist"`
			ArtistName string          `json:"artistName"`
			Album      string          `json:"album"`
			AlbumName  string          `json:"albumName"`
			Cover      string          `json:"cover"`
			CoverURL   string          `json:"coverURL"`
		} `json:"play_song_detail"`
		Tracks []json.RawMessage `json:"track_list"`
	}
	if json.Unmarshal([]byte(holder.Info), &info) != nil {
		return nil, errProvider
	}
	number := func(raw json.RawMessage) int64 {
		n, _ := strconv.ParseInt(text(raw), 10, 64)
		return n
	}
	nativeTitle := strings.TrimSpace(info.Song.Title)
	if nativeTitle == "" {
		nativeTitle = strings.TrimSpace(info.Song.Name)
	}
	nativeArtist := strings.TrimSpace(info.Song.Artist)
	if nativeArtist == "" {
		nativeArtist = strings.TrimSpace(info.Song.ArtistName)
	}
	nativeAlbum := strings.TrimSpace(info.Song.Album)
	if nativeAlbum == "" {
		nativeAlbum = strings.TrimSpace(info.Song.AlbumName)
	}
	nativeCover := strings.TrimSpace(info.Song.Cover)
	if nativeCover == "" {
		nativeCover = strings.TrimSpace(info.Song.CoverURL)
	}
	p := &playback{
		Status:   int(number(info.Status)),
		Volume:   int(number(info.Volume)),
		LoopType: int(number(info.LoopType)),
		AudioID:  text(info.Song.AudioID),
		Name:     nativeTitle,
		Artist:   nativeArtist,
		Album:    nativeAlbum,
		Cover:    nativeCover,
		Position: number(info.Song.Position),
		Duration: number(info.Song.Duration),
	}
	p.Title = p.Name
	if p.Artist != "" {
		p.Title += " - " + p.Artist
	}
	for _, raw := range info.Tracks {
		if id := text(raw); id != "" {
			p.Tracks = append(p.Tracks, id)
		}
	}
	return p, nil
}

type audioInfo struct {
	ID           json.RawMessage `json:"audioId"`
	LegacyID     json.RawMessage `json:"audioID"`
	OriginSongID json.RawMessage `json:"originSongID"`
	Name         string          `json:"name"`
	ArtistName   string          `json:"artistName"`
	AlbumName    string          `json:"albumName"`
	Cover        string          `json:"cover"`
	CoverURL     string          `json:"coverURL"`
}

func (item audioInfo) coverURL() string {
	if strings.TrimSpace(item.Cover) != "" {
		return strings.TrimSpace(item.Cover)
	}
	return strings.TrimSpace(item.CoverURL)
}

func (item audioInfo) audioID() string {
	if id := text(item.ID); id != "" {
		return id
	}
	return text(item.LegacyID)
}

type audioInfoList struct {
	SongList      []audioInfo `json:"songList"`
	AudioInfoList []audioInfo `json:"audioInfoList"`
	AudioInfos    []audioInfo `json:"audioInfos"`
}

func decodeAudioInfo(body []byte, audioID string) (audioInfo, bool) {
	var envelope struct {
		Code json.RawMessage `json:"code"`
		Data json.RawMessage `json:"data"`
		audioInfoList
	}
	if decodeReply(body, &envelope) != nil || (len(envelope.Code) > 0 && text(envelope.Code) != "0") {
		return audioInfo{}, false
	}
	lists := []audioInfoList{envelope.audioInfoList}
	if len(envelope.Data) > 0 {
		var nested audioInfoList
		if json.Unmarshal(envelope.Data, &nested) == nil {
			lists = append(lists, nested)
		}
		var items []audioInfo
		if json.Unmarshal(envelope.Data, &items) == nil {
			lists = append(lists, audioInfoList{SongList: items})
		}
	}
	for _, list := range lists {
		items := append(append(append([]audioInfo{}, list.SongList...), list.AudioInfoList...), list.AudioInfos...)
		for _, item := range items {
			if item.audioID() == audioID && strings.TrimSpace(item.Name) != "" {
				return item, true
			}
		}
	}
	return audioInfo{}, false
}

func (x xiaomi) songInfo(ctx context.Context, auth *authorization, device, audioID string) (audioInfo, error) {
	if audioID == "" {
		return audioInfo{}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	form := url.Values{"audioIdList": {"[" + audioID + "]"}}
	res, body, err := x.postForm(ctx, "https://content-aibox.v.mitvos.com/audio/info", auth.deviceID, form,
		cookie("userId", auth.userID), cookie("serviceToken", auth.serviceToken))
	if err != nil {
		return audioInfo{}, err
	}
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return audioInfo{}, errExpired
	}
	if res.StatusCode != http.StatusOK {
		return audioInfo{}, errProvider
	}
	item, ok := decodeAudioInfo(body, audioID)
	if !ok {
		return audioInfo{}, nil
	}
	return item, nil
}

func (x xiaomi) originSongID(ctx context.Context, auth *authorization, device string, item audioInfo) (string, error) {
	if id := text(item.OriginSongID); id != "" {
		return id, nil
	}
	query := strings.TrimSpace(item.Name + " " + item.ArtistName)
	if item.Name == "" {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	form := url.Values{"query": {query}, "queryType": {"1"}, "offset": {"0"}, "count": {"10"}, "supportPayment": {"true"}}
	res, body, err := x.postForm(ctx, "https://content-aibox.v.mitvos.com/search/content", auth.deviceID, form,
		cookie("userId", auth.userID), cookie("serviceToken", auth.serviceToken))
	if err != nil {
		return "", err
	}
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return "", errExpired
	}
	if res.StatusCode != http.StatusOK {
		return "", errProvider
	}
	var envelope struct {
		Code json.RawMessage `json:"code"`
		Data struct {
			SongList []struct {
				Name         string          `json:"name"`
				OriginSongID json.RawMessage `json:"originSongID"`
				Artist       struct {
					Name string `json:"name"`
				} `json:"artist"`
			} `json:"songList"`
		} `json:"data"`
	}
	if decodeReply(body, &envelope) != nil || (len(envelope.Code) > 0 && text(envelope.Code) != "0") {
		return "", errProvider
	}
	for _, candidate := range envelope.Data.SongList {
		if strings.EqualFold(strings.TrimSpace(candidate.Name), strings.TrimSpace(item.Name)) {
			return text(candidate.OriginSongID), nil
		}
	}
	return "", nil
}

func decodeLyric(body []byte) string {
	raw := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(body)), "&&&START&&&"))
	if strings.HasPrefix(raw, "[") {
		return raw
	}
	var value any
	if json.Unmarshal([]byte(raw), &value) != nil {
		return ""
	}
	var walk func(any, int) string
	walk = func(node any, depth int) string {
		if depth > 6 {
			return ""
		}
		switch typed := node.(type) {
		case string:
			candidate := strings.TrimSpace(typed)
			if strings.HasPrefix(candidate, "[") {
				return candidate
			}
			if strings.HasPrefix(candidate, "{") || strings.HasPrefix(candidate, "[\"") {
				return decodeLyric([]byte(candidate))
			}
		case map[string]any:
			for _, key := range []string{"lyric", "lrc", "lyricContent", "content", "data"} {
				if child, exists := typed[key]; exists {
					if result := walk(child, depth+1); result != "" {
						return result
					}
				}
			}
		}
		return ""
	}
	return walk(value, 0)
}

func (x xiaomi) qqLyric(ctx context.Context, auth *authorization, originSongID string) (string, error) {
	if originSongID == "" {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	query := url.Values{"originSongId": {originSongID}, "userId": {auth.userID}}
	res, body, err := x.get(ctx, "https://content-aibox.v.mitvos.com/lyric/qq?"+query.Encode(), auth.deviceID, nil,
		cookie("userId", auth.userID), cookie("serviceToken", auth.serviceToken))
	if err != nil {
		return "", err
	}
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return "", errExpired
	}
	if res.StatusCode != http.StatusOK {
		return "", errProvider
	}
	return decodeLyric(body), nil
}

func (x xiaomi) control(ctx context.Context, auth *authorization, device, action string, value int) error {
	switch action {
	case "play", "pause", "next", "prev":
		_, err := x.ubus(ctx, auth, device, "mediaplayer", "player_play_operation", map[string]any{"action": action, "media": "app_android"}, nil)
		return err
	case "seek":
		if value < 0 {
			value = 0
		}
		_, err := x.ubus(ctx, auth, device, "mediaplayer", "player_set_positon", map[string]any{"position": value, "media": "app_android"},
			url.Values{"timestamp": {strconv.FormatInt(time.Now().UnixMilli(), 10)}})
		return err
	case "volume":
		if value < 0 {
			value = 0
		}
		if value > 100 {
			value = 100
		}
		_, err := x.ubus(ctx, auth, device, "mediaplayer", "player_set_volume", map[string]any{"volume": value}, nil)
		return err
	case "loop":
		if value < 0 || value > 3 {
			return errors.New("invalid loop type")
		}
		_, err := x.ubus(ctx, auth, device, "mediaplayer", "player_set_loop", map[string]any{"media": "app_android", "type": value}, nil)
		return err
	default:
		return errors.New("unknown control action")
	}
}

// playQueue pushes several local files as one device-side queue, matching the
// message shape captured from the Mi Home app (double-serialized music field).
func (x xiaomi) playQueue(ctx context.Context, auth *authorization, device string, items []queueItem) error {
	if len(items) == 0 {
		return errors.New("empty queue")
	}
	audio := make([]any, 0, len(items))
	for _, item := range items {
		audio = append(audio, map[string]any{
			"item_id": map[string]any{
				"audio_id": item.AudioID,
				"cp":       map[string]any{"album_id": "-1", "episode_index": 0, "id": "5016168", "name": "xiaowei"},
			},
			"offset": -1,
			"stream": map[string]any{
				"authentication": false, "redirect": false,
				"duration_in_ms": item.Duration, "offset_in_ms": 0, "url": item.URL,
			},
		})
	}
	music, err := json.Marshal(map[string]any{
		"payload": map[string]any{
			"audio_items": audio, "audio_type": "MUSIC", "needs_loadmore": false, "play_behavior": "REPLACE_ALL",
			"list_params": map[string]any{"listId": "-1", "loadmore_offset": 0, "origin": "xiaowei", "type": "SONGBOOK"},
		},
	})
	if err != nil {
		return errProvider
	}
	message := map[string]any{
		"dialog_id": "app_android_" + randomHex(8), "loadMoreOffset": 0, "media": "app_android",
		"music": string(music), "startOffset": 0, "startaudioid": items[0].AudioID,
	}
	_, err = x.ubus(ctx, auth, device, "mediaplayer", "player_play_music", message, nil)
	return err
}
