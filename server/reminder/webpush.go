package reminder

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"smallgo/server/response"
	"smallgo/server/sysconfig"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// Web Push（RFC 8030 + RFC 8291 + RFC 8292）。浏览器订阅后，即使页面已经关闭，
// 系统通知也能由浏览器推送服务送达。VAPID 私钥自动生成并保存在 internal 配置中，
// 不需要管理员手工配置；同一对密钥必须长期稳定，否则所有已有订阅都会收到 401/403。
const (
	webPushVAPIDPrivateKey = "webpush_vapid_private"
	webPushVAPIDPublicKey  = "webpush_vapid_public"
	webPushVAPIDSubjectEnv = "REMINDER_VAPID_SUBJECT"
	webPushDefaultSubject  = "mailto:admin@example.com"
	webPushRecordSize      = 4096
	webPushTTLSeconds      = 24 * 60 * 60
	// maxWebPushPayload 是明文上限：除明文外，aes128gcm 记录还包含 16 字节
	// salt、4 字节记录长度、1 字节密钥长度、65 字节临时公钥、1 字节分隔符与
	// 16 字节认证标签；推送服务对请求体的上限是 4096 字节，这里再留余量。
	maxWebPushPayload = 3900
)

type webPushSubscription struct {
	Endpoint string                  `json:"endpoint"`
	Keys     webPushSubscriptionKeys `json:"keys"`
}

type webPushSubscriptionKeys struct {
	P256DH string `json:"p256dh"`
	Auth   string `json:"auth"`
}

type webPushPayload struct {
	Title      string `json:"title"`
	Body       string `json:"body"`
	URL        string `json:"url"`
	Tag        string `json:"tag"`
	ReminderID uint   `json:"reminder_id,omitempty"`
}

func webPushChannelStatus(db *gorm.DB) ChannelStatus {
	return ChannelStatus{
		Channel: ChannelWebPush, Label: "浏览器推送", Configured: webPushConfigured(db),
		Description: "在浏览器后台接收系统通知，无需安装 App；需要 HTTPS 或 localhost 环境",
	}
}

func webPushConfigured(db *gorm.DB) bool {
	_, _, err := webPushVAPIDKeys(db)
	return err == nil
}

// parseWebPushSubscription 校验并规范化浏览器 PushSubscription。端点必须是
// 公网 HTTPS（测试/自建场景可为管理员显式放行的 http 主机），防止用户把推送
// 绑定当成 SSRF 入口。
func parseWebPushSubscription(raw string) (webPushSubscription, error) {
	var sub webPushSubscription
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &sub); err != nil {
		return sub, errors.New("浏览器推送订阅信息格式无效")
	}
	sub.Endpoint = strings.TrimSpace(sub.Endpoint)
	if sub.Endpoint == "" {
		return sub, errors.New("浏览器推送订阅缺少 endpoint")
	}
	if err := validateOutboundEndpointURL(sub.Endpoint); err != nil {
		return sub, err
	}
	parsed, err := url.Parse(sub.Endpoint)
	if err != nil {
		return sub, errors.New("浏览器推送订阅地址格式无效")
	}
	if parsed.Scheme != "https" && !webPushInsecureHostAllowed(parsed.Hostname()) {
		return sub, errors.New("浏览器推送订阅地址必须使用 https")
	}
	p256dh, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(sub.Keys.P256DH))
	if err != nil || len(p256dh) != 65 || p256dh[0] != 4 {
		return sub, errors.New("浏览器推送订阅公钥无效")
	}
	auth, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(sub.Keys.Auth))
	if err != nil || len(auth) != 16 {
		return sub, errors.New("浏览器推送订阅认证密钥无效")
	}
	// 重新序列化，只保留协议要求的字段，避免把浏览器的 expirationTime 等
	// 易变字段也加密存库。
	sub.Keys.P256DH = base64.RawURLEncoding.EncodeToString(p256dh)
	sub.Keys.Auth = base64.RawURLEncoding.EncodeToString(auth)
	return sub, nil
}

// webPushInsecureHostAllowed 仅用于管理员显式放行的自建/测试场景：浏览器
// 订阅本身始终是 HTTPS，但本地联调需要允许 allowlist 内的 http 端点。
func webPushInsecureHostAllowed(host string) bool {
	allow := loadOutboundAllowlist()
	if allow.allowsHost(host) {
		return true
	}
	if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil {
		return allow.allowsIP(ip)
	}
	return false
}

func webPushTargetExists(db *gorm.DB, userID uint, endpoint string) (bool, error) {
	var bindings []ChannelBinding
	if err := db.Where("user_id = ? AND channel = ?", userID, ChannelWebPush).Find(&bindings).Error; err != nil {
		return false, err
	}
	for _, binding := range bindings {
		plain, err := decryptTarget(db, binding.Target)
		if err != nil {
			continue
		}
		sub, err := parseWebPushSubscription(plain)
		if err == nil && strings.EqualFold(sub.Endpoint, endpoint) {
			return true, nil
		}
	}
	return false, nil
}

func maskWebPushTarget(raw string) string {
	sub, err := parseWebPushSubscription(raw)
	if err != nil {
		return "浏览器推送（已加密）"
	}
	parsed, err := url.Parse(sub.Endpoint)
	if err != nil || parsed.Host == "" {
		return "浏览器推送（已加密）"
	}
	return "浏览器 · " + parsed.Host
}

func webPushConfigValue(db *gorm.DB, key string) string {
	value, err := sysconfig.GetConfig(db, key, 0)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(value)
}

// webPushVAPIDKeys 读取（首次访问时生成）长期 VAPID 密钥对。公私钥同时保存，
// 公钥会通过已登录接口下发给前端用于订阅。
func webPushVAPIDKeys(db *gorm.DB) (*ecdsa.PrivateKey, string, error) {
	encoded := webPushConfigValue(db, webPushVAPIDPrivateKey)
	if encoded != "" {
		raw, err := base64.RawURLEncoding.DecodeString(encoded)
		if err != nil || len(raw) != 32 {
			return nil, "", errors.New("VAPID 私钥格式无效")
		}
		d := new(big.Int).SetBytes(raw)
		if d.Sign() <= 0 || d.Cmp(elliptic.P256().Params().N) >= 0 {
			return nil, "", errors.New("VAPID 私钥超出曲线范围")
		}
		x, y := elliptic.P256().ScalarBaseMult(raw)
		priv := &ecdsa.PrivateKey{
			PublicKey: ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y},
			D:         d,
		}
		public := base64.RawURLEncoding.EncodeToString(elliptic.Marshal(elliptic.P256(), x, y))
		return priv, public, nil
	}
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, "", fmt.Errorf("生成 VAPID 密钥失败: %w", err)
	}
	d := make([]byte, 32)
	priv.D.FillBytes(d)
	public := base64.RawURLEncoding.EncodeToString(elliptic.Marshal(elliptic.P256(), priv.X, priv.Y))
	if err := sysconfig.UpdateConfig(db, webPushVAPIDPrivateKey, base64.RawURLEncoding.EncodeToString(d), 0); err != nil {
		return nil, "", fmt.Errorf("保存 VAPID 私钥失败: %w", err)
	}
	if err := sysconfig.UpdateConfig(db, webPushVAPIDPublicKey, public, 0); err != nil {
		return nil, "", fmt.Errorf("保存 VAPID 公钥失败: %w", err)
	}
	return priv, public, nil
}

func webPushVAPIDSubject() string {
	value := strings.TrimSpace(os.Getenv(webPushVAPIDSubjectEnv))
	if strings.HasPrefix(value, "mailto:") || strings.HasPrefix(value, "https://") {
		return value
	}
	return webPushDefaultSubject
}

// signWebPushVAPIDJWT 按 RFC 8292 生成 ES256 JWT，受众是推送服务的 origin。
func signWebPushVAPIDJWT(priv *ecdsa.PrivateKey, audience string, now time.Time) (string, error) {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"typ":"JWT","alg":"ES256"}`))
	claims, err := json.Marshal(map[string]interface{}{
		"aud": audience,
		"exp": now.Add(12 * time.Hour).Unix(),
		"sub": webPushVAPIDSubject(),
	})
	if err != nil {
		return "", err
	}
	signingInput := header + "." + base64.RawURLEncoding.EncodeToString(claims)
	digest := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, priv, digest[:])
	if err != nil {
		return "", err
	}
	signature := make([]byte, 64)
	r.FillBytes(signature[:32])
	s.FillBytes(signature[32:])
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

func hkdfSHA256(secret, salt, info []byte, length int) []byte {
	if len(salt) == 0 {
		salt = make([]byte, sha256.Size)
	}
	extract := hmac.New(sha256.New, salt)
	extract.Write(secret)
	prk := extract.Sum(nil)
	out := make([]byte, 0, length)
	block := make([]byte, 0, sha256.Size)
	for counter := byte(1); len(out) < length; counter++ {
		mac := hmac.New(sha256.New, prk)
		mac.Write(block)
		mac.Write(info)
		mac.Write([]byte{counter})
		block = mac.Sum(nil)
		out = append(out, block...)
	}
	return out[:length]
}

// encryptWebPushPayload 实现 RFC 8291 的 aes128gcm 内容编码。返回的字节流就是
// 推送给浏览器的请求体：salt(16) | rs(4) | idlen(1) | as_public(65) | ciphertext。
func encryptWebPushPayload(sub webPushSubscription, payload []byte) ([]byte, error) {
	if len(payload) > maxWebPushPayload {
		return nil, errors.New("推送内容过长")
	}
	uaPublicRaw, err := base64.RawURLEncoding.DecodeString(sub.Keys.P256DH)
	if err != nil {
		return nil, err
	}
	authSecret, err := base64.RawURLEncoding.DecodeString(sub.Keys.Auth)
	if err != nil {
		return nil, err
	}
	curve := ecdh.P256()
	uaPublic, err := curve.NewPublicKey(uaPublicRaw)
	if err != nil {
		return nil, errors.New("订阅公钥无效")
	}
	ephemeral, err := curve.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	shared, err := ephemeral.ECDH(uaPublic)
	if err != nil {
		return nil, err
	}
	asPublic := ephemeral.PublicKey().Bytes()

	keyInfo := append([]byte("WebPush: info\x00"), uaPublicRaw...)
	keyInfo = append(keyInfo, asPublic...)
	ikm := hkdfSHA256(shared, authSecret, keyInfo, 32)

	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	prk := hkdfSHA256(ikm, salt, []byte("Content-Encoding: aes128gcm\x00"), 32)
	cek := prk[:16]
	nonce := hkdfSHA256(ikm, salt, []byte("Content-Encoding: nonce\x00"), 12)

	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	plaintext := append(append([]byte{}, payload...), 0x02)
	ciphertext := gcm.Seal(nil, nonce, plaintext, nil)

	record := make([]byte, 0, 16+4+1+len(asPublic)+len(ciphertext))
	record = append(record, salt...)
	record = append(record, 0, 0, 0x10, 0x00) // rs = 4096，大端
	record = append(record, byte(len(asPublic)))
	record = append(record, asPublic...)
	record = append(record, ciphertext...)
	return record, nil
}

func pushWebPush(ctx context.Context, sub webPushSubscription, payload webPushPayload, priv *ecdsa.PrivateKey, publicKey string) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return &deliveryError{Code: "WEBPUSH_PAYLOAD_INVALID", Message: "构造推送内容失败", Permanent: true}
	}
	encrypted, err := encryptWebPushPayload(sub, body)
	if err != nil {
		return &deliveryError{Code: "WEBPUSH_ENCRYPT_FAILED", Message: "加密推送内容失败：" + safeError(err), Permanent: true}
	}
	parsed, err := url.Parse(sub.Endpoint)
	if err != nil {
		return &deliveryError{Code: "WEBPUSH_ENDPOINT_INVALID", Message: "推送订阅地址无效", Permanent: true}
	}
	audience := parsed.Scheme + "://" + parsed.Host
	jwt, err := signWebPushVAPIDJWT(priv, audience, time.Now())
	if err != nil {
		return &deliveryError{Code: "WEBPUSH_SIGN_FAILED", Message: "生成推送鉴权失败"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.Endpoint, bytes.NewReader(encrypted))
	if err != nil {
		return &deliveryError{Code: "WEBPUSH_ENDPOINT_INVALID", Message: "推送订阅地址无效", Permanent: true}
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("TTL", strconv.Itoa(webPushTTLSeconds))
	req.Header.Set("Urgency", "high")
	req.Header.Set("Authorization", "vapid t="+jwt+", k="+publicKey)
	resp, err := outboundHTTPClient.Do(req)
	if err != nil {
		if errors.Is(err, errOutboundBlocked) {
			return &deliveryError{Code: "OUTBOUND_BLOCKED", Message: "推送订阅地址指向本机或内网，已拒绝连接", Permanent: true}
		}
		return &deliveryError{Code: "PROVIDER_UNAVAILABLE", Message: "浏览器推送服务暂时不可用：" + safeError(err)}
	}
	defer resp.Body.Close()
	// 只读取有限长度用于连接复用，不把推送服务响应回显给客户端。
	_, _ = io.CopyN(io.Discard, resp.Body, 512)
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return &deliveryError{Code: "WEBPUSH_GONE", Message: "浏览器推送订阅已失效，请重新启用", Permanent: true}
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return &deliveryError{Code: "WEBPUSH_AUTH_FAILED", Message: "浏览器推送鉴权失败，请重新启用推送", Permanent: true}
	case resp.StatusCode == http.StatusTooManyRequests:
		return &deliveryError{Code: "WEBPUSH_RATE_LIMITED", Message: "浏览器推送服务限流，稍后重试"}
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		return &deliveryError{Code: "WEBPUSH_REJECTED", Message: fmt.Sprintf("浏览器推送服务拒绝了请求（HTTP %d）", resp.StatusCode), Permanent: true}
	default:
		return &deliveryError{Code: "PROVIDER_HTTP_" + strconv.Itoa(resp.StatusCode), Message: fmt.Sprintf("浏览器推送服务返回 %d", resp.StatusCode)}
	}
}

// sendWebPush 向用户所有已启用的浏览器订阅推送。单个设备失败不会影响其他设备；
// 只有全部失败时才向调度器返回错误。404/410 表示订阅已被浏览器回收，直接删除。
func sendWebPush(ctx context.Context, db *gorm.DB, userID uint, msg outboundMessage) (sendResult, error) {
	var bindings []ChannelBinding
	if err := db.Where("user_id = ? AND channel = ? AND status = ?", userID, ChannelWebPush, "active").Find(&bindings).Error; err != nil {
		return sendResult{}, &deliveryError{Code: "WEBPUSH_READ_FAILED", Message: "读取浏览器推送订阅失败"}
	}
	if len(bindings) == 0 {
		return sendResult{}, &deliveryError{Code: "CHANNEL_NOT_BOUND", Message: "该通知渠道尚未绑定或已停用", Permanent: true}
	}
	priv, publicKey, err := webPushVAPIDKeys(db)
	if err != nil {
		return sendResult{}, &deliveryError{Code: "WEBPUSH_CONFIG_FAILED", Message: "浏览器推送密钥不可用"}
	}
	payload := webPushPayload{
		Title: truncateRunes(msg.Title, 120),
		Body:  truncateRunes(msg.Body, 500),
		URL:   "/",
		Tag:   "webpush-test",
	}
	if msg.Notes != "" {
		payload.Body = strings.TrimSpace(payload.Body + "\n" + truncateRunes(msg.Notes, 300))
	}
	if payload.Title == "" {
		payload.Title = notificationBrand(db)
	}
	if msg.ReminderID != nil && *msg.ReminderID > 0 {
		payload.ReminderID = *msg.ReminderID
		payload.Tag = "reminder-" + strconv.FormatUint(uint64(*msg.ReminderID), 10)
	}
	var expired []uint
	var lastErr error
	sent := 0
	for _, binding := range bindings {
		plain, err := decryptTarget(db, binding.Target)
		if err != nil {
			lastErr = &deliveryError{Code: "TARGET_DECRYPT_FAILED", Message: "读取浏览器推送订阅失败", Permanent: true}
			continue
		}
		sub, err := parseWebPushSubscription(plain)
		if err != nil {
			expired = append(expired, binding.ID)
			lastErr = &deliveryError{Code: "WEBPUSH_SUBSCRIPTION_INVALID", Message: "浏览器推送订阅已损坏，请重新启用", Permanent: true}
			continue
		}
		if err := pushWebPush(ctx, sub, payload, priv, publicKey); err != nil {
			lastErr = err
			var delivery *deliveryError
			if errors.As(err, &delivery) && delivery.Code == "WEBPUSH_GONE" {
				expired = append(expired, binding.ID)
			}
			continue
		}
		sent++
	}
	if len(expired) > 0 {
		_ = db.Where("id IN ?", expired).Delete(&ChannelBinding{}).Error
	}
	if sent == 0 {
		if lastErr != nil {
			return sendResult{}, lastErr
		}
		return sendResult{}, &deliveryError{Code: "WEBPUSH_SEND_FAILED", Message: "浏览器推送发送失败"}
	}
	return sendResult{ExternalID: fmt.Sprintf("%d/%d", sent, len(bindings))}, nil
}

func handleWebPushPublicKey(db *gorm.DB) gin.HandlerFunc {
	return func(c *gin.Context) {
		_, publicKey, err := webPushVAPIDKeys(db)
		if err != nil {
			response.ErrorInternal(c, "浏览器推送尚未就绪")
			return
		}
		response.Success(c, gin.H{"public_key": publicKey})
	}
}
