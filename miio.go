package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/rc4"
	"crypto/sha1" // MiIO protocol signature digest.
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// MiIO (xiaomiio) device list, following songloft-plugin-miot's MiIOClient:
// exchange passToken for an xiaomiio serviceToken+ssecurity, then POST
// api.io.mi.com/app/home/device_list with RC4-encrypted form data. Mi Home
// rows carry localip/ssid/mac, which Mina device_list leaves empty for
// some accounts. Best effort: any failure only loses net info.

func miioSignNonce(ssecurity, nonce string) string {
	sec, err1 := base64.StdEncoding.DecodeString(ssecurity)
	non, err2 := base64.StdEncoding.DecodeString(nonce)
	if err1 != nil || err2 != nil {
		return ""
	}
	sum := sha256.Sum256(append(sec, non...))
	return base64.StdEncoding.EncodeToString(sum[:])
}

func miioRC4Hash(method, uri string, data map[string]string, snonce string) string {
	parts := []string{strings.ToUpper(method), uri}
	for _, k := range []string{"data", "rc4_hash__"} {
		if v, ok := data[k]; ok {
			parts = append(parts, k+"="+v)
		}
	}
	parts = append(parts, snonce)
	sum := sha1.Sum([]byte(strings.Join(parts, "&")))
	return base64.StdEncoding.EncodeToString(sum[:])
}

func miioRC4Drop(key, data []byte) []byte {
	cipher, err := rc4.NewCipher(key)
	if err != nil {
		return nil
	}
	drop := make([]byte, 1024)
	cipher.XORKeyStream(drop, drop)
	out := make([]byte, len(data))
	cipher.XORKeyStream(out, data)
	return out
}

func miioEncode(uri, dataText, ssecurity string) url.Values {
	nonceBytes := make([]byte, 12)
	if _, err := rand.Read(nonceBytes[:8]); err != nil {
		panic("system random source unavailable")
	}
	binary.BigEndian.PutUint32(nonceBytes[8:], uint32(time.Now().Unix()/60))
	nonce := base64.StdEncoding.EncodeToString(nonceBytes)
	snonce := miioSignNonce(ssecurity, nonce)
	key, _ := base64.StdEncoding.DecodeString(snonce)
	plain := map[string]string{"data": dataText}
	plain["rc4_hash__"] = miioRC4Hash("POST", uri, plain, snonce)
	enc := map[string]string{
		// Xiaomi initializes RC4-drop1024 independently for every field.
		"data":       base64.StdEncoding.EncodeToString(miioRC4Drop(key, []byte(plain["data"]))),
		"rc4_hash__": base64.StdEncoding.EncodeToString(miioRC4Drop(key, []byte(plain["rc4_hash__"]))),
	}
	return url.Values{
		"data":       {enc["data"]},
		"rc4_hash__": {enc["rc4_hash__"]},
		"signature":  {miioRC4Hash("POST", uri, enc, snonce)},
		"_nonce":     {nonce},
		"ssecurity":  {ssecurity},
	}
}

func miioDecode(ssecurity, nonce, body string, gz bool) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(miioSignNonce(ssecurity, nonce))
	if err != nil {
		return nil, errProvider
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(body))
	if err != nil {
		return nil, errProvider
	}
	plain := miioRC4Drop(key, raw)
	if gz {
		reader, err := gzip.NewReader(bytes.NewReader(plain))
		if err != nil {
			return nil, errProvider
		}
		defer reader.Close()
		return io.ReadAll(io.LimitReader(reader, maxReply))
	}
	return plain, nil
}

func (x xiaomi) miioDevices(ctx context.Context, auth *authorization) ([]map[string]any, string) {
	if auth == nil || auth.passToken == "" {
		return nil, "nopass"
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	token, ssecurity, _, err := x.exchangeSID(ctx, "xiaomiio", auth.deviceID, auth.userID, auth.cUserID, auth.passToken)
	if err != nil || token == "" || ssecurity == "" {
		return nil, "exchange-fail"
	}
	uri := "/home/device_list"
	form := miioEncode(uri, `{"getVirtualModel":true,"getHuamiDevices":1}`, ssecurity)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.io.mi.com/app"+uri, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, "fail"
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", "MICO/AndroidApp/@SHIP.TO.2A2FE0D7@/2.4.40")
	req.Header.Set("x-xiaomi-protocal-flag-cli", "PROTOCAL-HTTP2")
	req.Header.Set("miot-accept-encoding", "GZIP")
	req.Header.Set("miot-encrypt-algorithm", "ENCRYPT-RC4")
	for _, c := range []*http.Cookie{
		cookie("countryCode", "CN"), cookie("locale", "zh_CN"),
		cookie("timezone", "GMT+08:00"), cookie("timezone_id", "Asia/Shanghai"),
		cookie("userId", auth.userID), cookie("PassportDeviceId", auth.deviceID),
		cookie("serviceToken", token), cookie("yetAnotherServiceToken", token),
	} {
		req.AddCookie(c)
	}
	client := http.Client{Transport: x.httpTransport()}
	res, err := client.Do(req)
	if err != nil {
		return nil, "fail"
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, maxReply+1))
	if err != nil || len(body) > maxReply {
		return nil, "fail"
	}
	if res.StatusCode != http.StatusOK {
		return nil, "http" + strconv.Itoa(res.StatusCode)
	}
	gz := strings.EqualFold(res.Header.Get("miot-content-encoding"), "GZIP")
	plain, err := miioDecode(ssecurity, form.Get("_nonce"), string(body), gz)
	if err != nil {
		// Some deployments reply plain JSON.
		plain = body
	}
	var reply struct {
		Code   json.RawMessage `json:"code"`
		Result json.RawMessage `json:"result"`
	}
	if decodeReply(plain, &reply) != nil {
		return nil, "badjson"
	}
	if len(reply.Code) > 0 && text(reply.Code) != "0" {
		return nil, "code" + sanitizeDiagToken(text(reply.Code))
	}
	rows := parseMijiaDevices(plain)
	if len(rows) == 0 {
		return nil, "empty"
	}
	return rows, "ok"
}
