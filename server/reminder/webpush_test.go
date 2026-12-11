package reminder

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/hkdf"
)

// testWebPushSubscription 生成一份浏览器侧真实的 P-256 订阅密钥。
func testWebPushSubscription(t *testing.T, endpoint string) (webPushSubscription, *ecdh.PrivateKey, []byte) {
	t.Helper()
	curve := ecdh.P256()
	priv, err := curve.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := make([]byte, 16)
	if _, err := rand.Read(auth); err != nil {
		t.Fatal(err)
	}
	return webPushSubscription{
		Endpoint: endpoint,
		Keys: webPushSubscriptionKeys{
			P256DH: base64.RawURLEncoding.EncodeToString(priv.PublicKey().Bytes()),
			Auth:   base64.RawURLEncoding.EncodeToString(auth),
		},
	}, priv, auth
}

func hkdfForTest(secret, salt []byte, info string) []byte {
	reader := hkdf.New(sha256.New, secret, salt, append([]byte(info), 0))
	out := make([]byte, 32)
	if _, err := io.ReadFull(reader, out); err != nil {
		panic(err)
	}
	return out
}

// decryptWebPushPayload 在测试侧独立实现 RFC 8291 解密，验证服务端编码正确。
func decryptWebPushPayload(t *testing.T, record []byte, uaPriv *ecdh.PrivateKey, auth []byte) []byte {
	t.Helper()
	if len(record) < 16+4+1+65 {
		t.Fatalf("record too short: %d", len(record))
	}
	salt := record[:16]
	if rs := int(record[16])<<24 | int(record[17])<<16 | int(record[18])<<8 | int(record[19]); rs != 4096 {
		t.Fatalf("record size = %d, want 4096", rs)
	}
	idLen := int(record[20])
	if idLen != 65 {
		t.Fatalf("key id length = %d, want 65", idLen)
	}
	asPublicRaw := record[21 : 21+idLen]
	ciphertext := record[21+idLen:]
	asPublic, err := ecdh.P256().NewPublicKey(asPublicRaw)
	if err != nil {
		t.Fatal(err)
	}
	shared, err := uaPriv.ECDH(asPublic)
	if err != nil {
		t.Fatal(err)
	}
	keyInfo := append([]byte("WebPush: info"), 0)
	keyInfo = append(keyInfo, uaPriv.PublicKey().Bytes()...)
	keyInfo = append(keyInfo, asPublicRaw...)
	ikmReader := hkdf.New(sha256.New, shared, auth, keyInfo)
	ikm := make([]byte, 32)
	if _, err := io.ReadFull(ikmReader, ikm); err != nil {
		t.Fatal(err)
	}
	prk := hkdfForTest(ikm, salt, "Content-Encoding: aes128gcm")
	nonce := hkdfForTest(ikm, salt, "Content-Encoding: nonce")[:12]
	block, err := aes.NewCipher(prk[:16])
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(plain) == 0 || plain[len(plain)-1] != 0x02 {
		t.Fatalf("missing padding delimiter: %x", plain)
	}
	return plain[:len(plain)-1]
}

func TestEncryptWebPushPayloadRoundTrip(t *testing.T) {
	sub, uaPriv, auth := testWebPushSubscription(t, "https://push.example.com/abc")
	payload := []byte(`{"title":"提醒","body":"喝水"}`)

	record, err := encryptWebPushPayload(sub, payload)
	if err != nil {
		t.Fatal(err)
	}
	got := decryptWebPushPayload(t, record, uaPriv, auth)
	if !bytes.Equal(got, payload) {
		t.Fatalf("decrypted payload = %s, want %s", got, payload)
	}
}

func TestEncryptWebPushPayloadRejectsOversizedPayload(t *testing.T) {
	sub, _, _ := testWebPushSubscription(t, "https://push.example.com/abc")
	if _, err := encryptWebPushPayload(sub, make([]byte, maxWebPushPayload+1)); err == nil {
		t.Fatal("expected oversized payload to be rejected")
	}
}

func TestParseWebPushSubscriptionValidation(t *testing.T) {
	_, _, _ = testWebPushSubscription(t, "https://push.example.com/abc")
	valid, _, _ := testWebPushSubscription(t, "https://push.example.com/abc")
	encoded, err := json.Marshal(valid)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseWebPushSubscription(string(encoded)); err != nil {
		t.Fatalf("valid subscription rejected: %v", err)
	}

	cases := map[string]string{
		"malformed json":    "not-json",
		"missing endpoint":  `{"keys":{"p256dh":"` + valid.Keys.P256DH + `","auth":"` + valid.Keys.Auth + `"}}`,
		"insecure http":     `{"endpoint":"http://push.example.com/abc","keys":{"p256dh":"` + valid.Keys.P256DH + `","auth":"` + valid.Keys.Auth + `"}}`,
		"loopback endpoint": `{"endpoint":"https://127.0.0.1/abc","keys":{"p256dh":"` + valid.Keys.P256DH + `","auth":"` + valid.Keys.Auth + `"}}`,
		"userinfo endpoint": `{"endpoint":"https://user:x@push.example.com/abc","keys":{"p256dh":"` + valid.Keys.P256DH + `","auth":"` + valid.Keys.Auth + `"}}`,
		"short p256dh":      `{"endpoint":"https://push.example.com/abc","keys":{"p256dh":"AAAA","auth":"` + valid.Keys.Auth + `"}}`,
		"short auth":        `{"endpoint":"https://push.example.com/abc","keys":{"p256dh":"` + valid.Keys.P256DH + `","auth":"AAAA"}}`,
	}
	for name, raw := range cases {
		if _, err := parseWebPushSubscription(raw); err == nil {
			t.Fatalf("%s: expected error", name)
		}
	}

	t.Setenv(outboundAllowHostsEnv, "127.0.0.1")
	raw := `{"endpoint":"http://127.0.0.1:8080/abc","keys":{"p256dh":"` + valid.Keys.P256DH + `","auth":"` + valid.Keys.Auth + `"}}`
	if _, err := parseWebPushSubscription(raw); err != nil {
		t.Fatalf("allowlisted http endpoint rejected: %v", err)
	}
}

func TestSignWebPushVAPIDJWT(t *testing.T) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0)
	token, err := signWebPushVAPIDJWT(priv, "https://push.example.com", now)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("JWT segments = %d, want 3", len(parts))
	}

	headerRaw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatal(err)
	}
	var header map[string]string
	if err := json.Unmarshal(headerRaw, &header); err != nil {
		t.Fatal(err)
	}
	if header["alg"] != "ES256" || header["typ"] != "JWT" {
		t.Fatalf("unexpected JWT header: %#v", header)
	}

	claimsRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims struct {
		Aud string `json:"aud"`
		Exp int64  `json:"exp"`
		Sub string `json:"sub"`
	}
	if err := json.Unmarshal(claimsRaw, &claims); err != nil {
		t.Fatal(err)
	}
	if claims.Aud != "https://push.example.com" {
		t.Fatalf("aud = %q", claims.Aud)
	}
	if claims.Exp <= now.Unix() || claims.Exp > now.Add(24*time.Hour).Unix() {
		t.Fatalf("exp = %d is outside the RFC 8292 window", claims.Exp)
	}
	if !strings.HasPrefix(claims.Sub, "mailto:") && !strings.HasPrefix(claims.Sub, "https://") {
		t.Fatalf("sub = %q", claims.Sub)
	}

	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	if len(signature) != 64 {
		t.Fatalf("signature length = %d, want 64", len(signature))
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	r := new(big.Int).SetBytes(signature[:32])
	s := new(big.Int).SetBytes(signature[32:])
	if !ecdsa.Verify(&priv.PublicKey, digest[:], r, s) {
		t.Fatal("VAPID signature verification failed")
	}
}

func TestSendWebPushDeliversAndDropsGoneSubscription(t *testing.T) {
	cleanup := testDB(t)
	defer cleanup()
	t.Setenv("REMINDER_DATA_KEY", "test-webpush-key")

	type captured struct {
		body            []byte
		authorization   string
		contentEncoding string
		ttl             string
	}
	requests := map[string]captured{}
	oldTransport := outboundHTTPClient.Transport
	outboundHTTPClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		requests[req.URL.Path] = captured{
			body: body, authorization: req.Header.Get("Authorization"),
			contentEncoding: req.Header.Get("Content-Encoding"), ttl: req.Header.Get("TTL"),
		}
		status := http.StatusCreated
		if req.URL.Path == "/gone" {
			status = http.StatusGone
		}
		return &http.Response{
			StatusCode: status,
			Body:       io.NopCloser(strings.NewReader("")),
			Header:     make(http.Header),
			Request:    req,
		}, nil
	})
	defer func() { outboundHTTPClient.Transport = oldTransport }()

	live, livePriv, liveAuth := testWebPushSubscription(t, "https://push.example.com/live")
	goneSub, _, _ := testWebPushSubscription(t, "https://push.example.com/gone")

	for _, sub := range []webPushSubscription{live, goneSub} {
		raw, err := json.Marshal(sub)
		if err != nil {
			t.Fatal(err)
		}
		sealed, err := encryptTarget(appDB, string(raw))
		if err != nil {
			t.Fatal(err)
		}
		binding := ChannelBinding{
			UserID: 9, Channel: ChannelWebPush, Target: sealed,
			TargetMasked: maskTarget(ChannelWebPush, string(raw)), Status: "active",
		}
		if err := appDB.Create(&binding).Error; err != nil {
			t.Fatal(err)
		}
	}

	result, err := sendWebPush(context.Background(), appDB, 9, outboundMessage{Title: "喝水", Body: "该喝水了"})
	if err != nil {
		t.Fatalf("sendWebPush() error = %v", err)
	}
	if result.ExternalID != "1/2" {
		t.Fatalf("ExternalID = %q, want 1/2", result.ExternalID)
	}
	liveRequest, ok := requests["/live"]
	if !ok {
		t.Fatalf("live endpoint was not called: %#v", requests)
	}
	if !strings.HasPrefix(liveRequest.authorization, "vapid t=") {
		t.Fatalf("Authorization = %q", liveRequest.authorization)
	}
	if liveRequest.contentEncoding != "aes128gcm" {
		t.Fatalf("Content-Encoding = %q", liveRequest.contentEncoding)
	}
	if liveRequest.ttl != "86400" {
		t.Fatalf("TTL = %q", liveRequest.ttl)
	}
	plain := decryptWebPushPayload(t, liveRequest.body, livePriv, liveAuth)
	var pushed webPushPayload
	if err := json.Unmarshal(plain, &pushed); err != nil {
		t.Fatal(err)
	}
	if pushed.Title != "喝水" || pushed.Body == "" {
		t.Fatalf("unexpected payload: %#v", pushed)
	}

	var remaining int64
	if err := appDB.Model(&ChannelBinding{}).Where("user_id = ? AND channel = ?", 9, ChannelWebPush).Count(&remaining).Error; err != nil {
		t.Fatal(err)
	}
	if remaining != 1 {
		t.Fatalf("remaining bindings = %d, want 1 (gone subscription removed)", remaining)
	}
}

func TestSendWebPushWithoutBinding(t *testing.T) {
	cleanup := testDB(t)
	defer cleanup()

	_, err := sendWebPush(context.Background(), appDB, 11, outboundMessage{Title: "x"})
	var delivery *deliveryError
	if !errors.As(err, &delivery) || delivery.Code != "CHANNEL_NOT_BOUND" {
		t.Fatalf("error = %v, want CHANNEL_NOT_BOUND", err)
	}
}
