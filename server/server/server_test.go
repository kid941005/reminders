package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"smallgo/server/auth"
	"smallgo/server/config"
	"smallgo/server/database"
	_ "smallgo/server/examples/qrcode"
	"smallgo/server/reminder"
	"smallgo/server/sysconfig"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// setupTestRouter spins up the full router against a fresh temp-dir SQLite DB.
func setupTestRouter(t *testing.T) (*gin.Engine, *gorm.DB, string) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	dir := t.TempDir()
	db, err := database.InitDB(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("init db: %v", err)
	}
	// 必须显式关闭：Windows 上未释放的 SQLite 句柄会让 t.TempDir() 的
	// RemoveAll 失败，整包测试被判为失败（Linux 上删除打开中的文件不报错）。
	t.Cleanup(func() { _ = database.CloseDB(db) })
	if err := database.AutoMigrate(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := sysconfig.InitDefaultConfigs(db); err != nil {
		t.Fatalf("init configs: %v", err)
	}
	secret, err := sysconfig.GetConfig(db, "jwt_secret", 0)
	if err != nil || secret == "" {
		t.Fatalf("jwt secret: %v", err)
	}

	cfg := config.Config{
		CORSOrigin: "*",
		RateLimit:  0, // unlimited for tests
		UploadDir:  filepath.Join(dir, "uploads"),
	}
	return NewRouter(cfg, db, secret), db, dir
}

func doJSON(r http.Handler, method, path, token string, body interface{}) *httptest.ResponseRecorder {
	var buf io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		buf = bytes.NewReader(b)
	}
	req := httptest.NewRequest(method, path, buf)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func doAPIKey(r http.Handler, method, path, apiKey string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("X-API-Key", apiKey)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func doUpload(r http.Handler, token, filename string, content []byte) *httptest.ResponseRecorder {
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	part, _ := w.CreateFormFile("file", filename)
	_, _ = part.Write(content)
	_ = w.Close()
	req := httptest.NewRequest(http.MethodPost, "/api/upload", &body)
	req.Header.Set("Content-Type", w.FormDataContentType())
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	recorder := httptest.NewRecorder()
	r.ServeHTTP(recorder, req)
	return recorder
}

func decode(t *testing.T, w *httptest.ResponseRecorder) map[string]interface{} {
	t.Helper()
	var m map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode response %q: %v", w.Body.String(), err)
	}
	return m
}

func registerUser(t *testing.T, r http.Handler, username, password string) string {
	t.Helper()
	w := doJSON(r, "POST", "/api/auth/register", "", map[string]string{"username": username, "password": password})
	if w.Code != http.StatusOK {
		t.Fatalf("register %s: status %d body %s", username, w.Code, w.Body.String())
	}
	data := decode(t, w)["data"].(map[string]interface{})
	return data["token"].(string)
}

func TestHealthAndVersion(t *testing.T) {
	r, _, _ := setupTestRouter(t)
	for _, path := range []string{"/api/health", "/api/version"} {
		w := doJSON(r, "GET", path, "", nil)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status %d", path, w.Code)
		}
		if decode(t, w)["code"].(float64) != 0 {
			t.Fatalf("%s: non-zero code", path)
		}
		if csp := w.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "nonce-") {
			t.Fatalf("%s: missing nonce CSP: %q", path, csp)
		}
	}

	// /api/health 是公开接口，不能把数据库或调度任务的错误文本带给匿名调用者。
	health := doJSON(r, "GET", "/api/health", "", nil)
	if strings.Contains(health.Body.String(), "last_error") {
		t.Fatalf("health leaked scheduler errors: %s", health.Body.String())
	}
}

func TestBootstrapReturnsStartupState(t *testing.T) {
	r, _, _ := setupTestRouter(t)

	w := doJSON(r, "GET", "/api/bootstrap", "", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("bootstrap status %d body %s", w.Code, w.Body.String())
	}
	data := decode(t, w)["data"].(map[string]interface{})
	if data["setup_required"] != true {
		t.Fatalf("fresh install must report setup_required=true, got %v", data["setup_required"])
	}
	configs, ok := data["configs"].(map[string]interface{})
	if !ok || len(configs) == 0 {
		t.Fatalf("bootstrap must include public configs, got %v", data["configs"])
	}
	auth := data["auth"].(map[string]interface{})
	if auth["authenticated"] != false {
		t.Fatalf("anonymous bootstrap must not be authenticated")
	}

	token := registerUser(t, r, "admin", "secret123")

	// 带令牌的引导请求必须直接给出登录态，前端因此省掉一次 check 往返。
	w = doJSON(r, "GET", "/api/bootstrap", token, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("authenticated bootstrap status %d", w.Code)
	}
	data = decode(t, w)["data"].(map[string]interface{})
	if data["setup_required"] != false {
		t.Fatalf("setup_required must clear once an account exists")
	}
	auth = data["auth"].(map[string]interface{})
	if auth["authenticated"] != true {
		t.Fatalf("token must resolve to an authenticated session, got %v", auth)
	}
	user := auth["user"].(map[string]interface{})
	if user["role"] != "admin" {
		t.Fatalf("bootstrap user role = %v, want admin", user["role"])
	}

	// 无效令牌不能让引导请求 500/401：它是公开读，按未登录处理即可。
	w = doJSON(r, "GET", "/api/bootstrap", "not-a-token", nil)
	if w.Code != http.StatusOK {
		t.Fatalf("bootstrap with a bad token must still render, got %d", w.Code)
	}
	if decode(t, w)["data"].(map[string]interface{})["auth"].(map[string]interface{})["authenticated"] != false {
		t.Fatalf("bad token must not authenticate")
	}
}

func TestFirstUserBecomesAdminAndLogin(t *testing.T) {
	r, _, _ := setupTestRouter(t)
	registerUser(t, r, "admin", "secret123")

	w := doJSON(r, "POST", "/api/auth/login", "", map[string]string{"username": "admin", "password": "secret123"})
	if w.Code != http.StatusOK {
		t.Fatalf("login status %d", w.Code)
	}
	user := decode(t, w)["data"].(map[string]interface{})["user"].(map[string]interface{})
	if user["role"] != "admin" {
		t.Fatalf("first user role = %v, want admin", user["role"])
	}

	// Wrong password is rejected.
	w = doJSON(r, "POST", "/api/auth/login", "", map[string]string{"username": "admin", "password": "nope"})
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("bad login status = %d, want 401", w.Code)
	}
}

func TestShortPasswordRejected(t *testing.T) {
	r, _, _ := setupTestRouter(t)
	w := doJSON(r, "POST", "/api/auth/register", "", map[string]string{"username": "bob", "password": "123"})
	if w.Code == http.StatusOK {
		t.Fatalf("short password accepted")
	}
}

func TestJWTSecretNeverLeaked(t *testing.T) {
	r, _, _ := setupTestRouter(t)
	token := registerUser(t, r, "admin", "secret123")

	for _, path := range []string{"/api/configs", "/api/configs/system", "/api/configs/public", "/api/configs/meta", "/api/configs/user/meta"} {
		w := doJSON(r, "GET", path, token, nil)
		if strings.Contains(w.Body.String(), "jwt_secret") {
			t.Fatalf("%s leaked jwt_secret: %s", path, w.Body.String())
		}
	}

	// jwt_secret must not be writable via the config API.
	w := doJSON(r, "PUT", "/api/configs", token, map[string]string{"key": "jwt_secret", "value": "hacked"})
	if w.Code != http.StatusForbidden {
		t.Fatalf("updating jwt_secret: status %d, want 403", w.Code)
	}
}

func TestConfigRequiresAuth(t *testing.T) {
	r, _, _ := setupTestRouter(t)
	w := doJSON(r, "GET", "/api/configs", "", nil)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous /configs status = %d, want 401", w.Code)
	}
}

func TestAdminEndpointsForbiddenForNormalUser(t *testing.T) {
	r, _, _ := setupTestRouter(t)
	registerUser(t, r, "admin", "secret123") // first user = admin
	userTok := registerUser(t, r, "bob", "secret123")

	w := doJSON(r, "GET", "/api/users", userTok, nil)
	if w.Code != http.StatusForbidden {
		t.Fatalf("normal user GET /users = %d, want 403", w.Code)
	}
}

func TestCredentialsReflectCurrentUserState(t *testing.T) {
	r, db, _ := setupTestRouter(t)
	adminToken := registerUser(t, r, "admin", "secret123")
	bobToken := registerUser(t, r, "bob", "secret123")

	me := doJSON(r, http.MethodGet, "/api/auth/me", bobToken, nil)
	meData := decode(t, me)["data"].(map[string]interface{})
	if _, leaked := meData["api_key"]; leaked {
		t.Fatalf("me leaked the usable API key: %s", me.Body.String())
	}
	keyRec := doJSON(r, http.MethodPost, "/api/auth/apikey", bobToken, nil)
	apiKey := decode(t, keyRec)["data"].(map[string]interface{})["api_key"].(string)
	if meData["api_key_hint"] == "" {
		t.Fatal("me missing api_key_hint")
	}
	if err := db.Model(&database.User{}).Where("username = ?", "bob").Update("status", 0).Error; err != nil {
		t.Fatal(err)
	}
	if got := doJSON(r, http.MethodGet, "/api/auth/me", bobToken, nil).Code; got != http.StatusUnauthorized {
		t.Fatalf("disabled user's JWT returned %d, want 401", got)
	}
	if got := doAPIKey(r, http.MethodGet, "/api/auth/me", apiKey).Code; got != http.StatusUnauthorized {
		t.Fatalf("disabled user's API key returned %d, want 401", got)
	}

	if got := doJSON(r, http.MethodGet, "/api/users", adminToken, nil).Code; got != http.StatusOK {
		t.Fatalf("active admin token returned %d", got)
	}
}

func TestJWTUsesCurrentRoleAndPasswordVersion(t *testing.T) {
	r, _, _ := setupTestRouter(t)
	adminToken := registerUser(t, r, "admin", "secret123")
	registerUser(t, r, "bob", "secret123")
	role := "admin"
	if got := doJSON(r, http.MethodPut, "/api/users/2", adminToken, map[string]interface{}{"role": role}).Code; got != http.StatusOK {
		t.Fatalf("promote bob returned %d", got)
	}
	bobToken := loginToken(t, r, "bob", "secret123")
	role = "user"
	if got := doJSON(r, http.MethodPut, "/api/users/2", adminToken, map[string]interface{}{"role": role}).Code; got != http.StatusOK {
		t.Fatalf("demote bob returned %d", got)
	}
	if got := doJSON(r, http.MethodGet, "/api/users", bobToken, nil).Code; got != http.StatusForbidden {
		t.Fatalf("demoted user's old JWT returned %d, want 403", got)
	}

	freshToken := loginToken(t, r, "bob", "secret123")
	changed := doJSON(r, http.MethodPut, "/api/auth/password", freshToken, map[string]string{
		"old_password": "secret123", "new_password": "newsecret123",
	})
	if changed.Code != http.StatusOK {
		t.Fatalf("change password returned %d: %s", changed.Code, changed.Body.String())
	}
	if got := doJSON(r, http.MethodGet, "/api/auth/me", freshToken, nil).Code; got != http.StatusUnauthorized {
		t.Fatalf("pre-change JWT returned %d, want 401", got)
	}
	loginToken(t, r, "bob", "newsecret123")
}

func TestLegacyBrowserPasswordMigratesOnLogin(t *testing.T) {
	r, db, _ := setupTestRouter(t)
	sum := sha256.Sum256([]byte("secret123"))
	legacyBrowserPassword := hex.EncodeToString(sum[:])
	registerUser(t, r, "admin", legacyBrowserPassword)

	loginToken(t, r, "admin", "secret123")
	var admin database.User
	if err := db.Where("username = ?", "admin").First(&admin).Error; err != nil {
		t.Fatal(err)
	}
	if !auth.VerifyPassword(admin.Password, "secret123") {
		t.Fatal("legacy browser-side SHA-256 password was not migrated")
	}
}

func TestUserListPaginated(t *testing.T) {
	r, _, _ := setupTestRouter(t)
	token := registerUser(t, r, "admin", "secret123")

	w := doJSON(r, "GET", "/api/users?page=1&pageSize=10", token, nil)
	data := decode(t, w)["data"].(map[string]interface{})
	for _, key := range []string{"items", "total", "page", "pageSize"} {
		if _, ok := data[key]; !ok {
			t.Fatalf("list response missing %q: %v", key, data)
		}
	}
}

func TestUpdateUserMassAssignmentGuard(t *testing.T) {
	r, db, _ := setupTestRouter(t)
	registerUser(t, r, "admin", "secret123")
	registerUser(t, r, "bob", "secret123") // id 2

	token := loginToken(t, r, "admin", "secret123")
	// Attempt to overwrite username + password alongside a legit status change.
	doJSON(r, "PUT", "/api/users/2", token, map[string]interface{}{
		"username": "hacker", "password": "x", "status": 0,
	})

	var bob database.User
	if err := db.First(&bob, 2).Error; err != nil {
		t.Fatal(err)
	}
	if bob.Username != "bob" {
		t.Fatalf("username was mass-assigned to %q", bob.Username)
	}
	if bob.Status != 0 {
		t.Fatalf("legit status change not applied, status = %d", bob.Status)
	}
}

func TestCannotRemoveLastAdmin(t *testing.T) {
	r, _, _ := setupTestRouter(t)
	registerUser(t, r, "admin", "secret123") // id 1, only admin
	token := loginToken(t, r, "admin", "secret123")

	// Demote the only admin -> rejected.
	role := "user"
	w := doJSON(r, "PUT", "/api/users/1", token, map[string]interface{}{"role": role})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("demote last admin status = %d, want 400", w.Code)
	}

	// Disable the only admin via toggle -> rejected.
	w = doJSON(r, "PUT", "/api/users/1/status", token, nil)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("disable last admin status = %d, want 400", w.Code)
	}
}

func TestAuditLogRecordsLogin(t *testing.T) {
	r, _, _ := setupTestRouter(t)
	registerUser(t, r, "admin", "secret123")
	token := loginToken(t, r, "admin", "secret123")

	w := doJSON(r, "GET", "/api/audit-logs", token, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("audit list status %d", w.Code)
	}
	items := decode(t, w)["data"].(map[string]interface{})["items"].([]interface{})
	found := false
	for _, it := range items {
		if it.(map[string]interface{})["action"] == "login" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no login entry in audit log: %s", w.Body.String())
	}
}

// TestRegisterErrorCodeContract locks in the documented error-code mapping
// documented in AGENTS.md: user-exists → HTTP 409 code 1001, register
// disabled → HTTP 403 code 1003. A previous version regressed this contract
// by string-matching English error messages that lived in a different
// package than the (Chinese) sentinels — this test fails the moment that
// matching drift returns.
func TestRegisterErrorCodeContract(t *testing.T) {
	r, _, _ := setupTestRouter(t)
	registerUser(t, r, "admin", "secret123")

	dup := doJSON(r, "POST", "/api/auth/register", "", map[string]string{"username": "admin", "password": "secret123"})
	if dup.Code != http.StatusConflict {
		t.Fatalf("duplicate register: HTTP %d, want 409; body=%s", dup.Code, dup.Body.String())
	}
	if got := int(decode(t, dup)["code"].(float64)); got != 1001 {
		t.Fatalf("duplicate register: code %d, want 1001", got)
	}

	adminToken := loginToken(t, r, "admin", "secret123")
	disable := doJSON(r, "PUT", "/api/configs", adminToken, map[string]string{"key": "allow_register", "value": "false"})
	if disable.Code != http.StatusOK {
		t.Fatalf("disable allow_register: HTTP %d, body=%s", disable.Code, disable.Body.String())
	}

	blocked := doJSON(r, "POST", "/api/auth/register", "", map[string]string{"username": "newbie", "password": "secret123"})
	if blocked.Code != http.StatusForbidden {
		t.Fatalf("register while disabled: HTTP %d, want 403; body=%s", blocked.Code, blocked.Body.String())
	}
	if got := int(decode(t, blocked)["code"].(float64)); got != 1003 {
		t.Fatalf("register while disabled: code %d, want 1003", got)
	}
}

// TestLoginGenericErrorDoesNotEnumerateUsers verifies the user-enumeration
// fix: disabled accounts and non-existent accounts return the same error
// message so an attacker can't distinguish them.
func TestLoginGenericErrorDoesNotEnumerateUsers(t *testing.T) {
	r, db, _ := setupTestRouter(t)
	registerUser(t, r, "admin", "secret123")

	disabledToken := loginToken(t, r, "admin", "secret123")
	// Flip admin to status=0 directly so we don't trip the last-admin guard.
	if err := db.Model(&database.User{}).Where("id = ?", 1).Update("status", 0).Error; err != nil {
		t.Fatal(err)
	}
	_ = disabledToken

	disabledResp := doJSON(r, "POST", "/api/auth/login", "", map[string]string{"username": "admin", "password": "secret123"})
	missingResp := doJSON(r, "POST", "/api/auth/login", "", map[string]string{"username": "ghost", "password": "secret123"})

	if disabledResp.Code != http.StatusUnauthorized || missingResp.Code != http.StatusUnauthorized {
		t.Fatalf("both should return 401: disabled=%d missing=%d", disabledResp.Code, missingResp.Code)
	}
	disabledMsg := decode(t, disabledResp)["message"]
	missingMsg := decode(t, missingResp)["message"]
	if disabledMsg != missingMsg {
		t.Fatalf("user enumeration leak: disabled=%q missing=%q (must match)", disabledMsg, missingMsg)
	}
}

// TestResetPasswordEnforcesMinLength locks the security fix that admin
// password resets can no longer downgrade a user to a 1-char brute-forceable
// password.
func TestResetPasswordEnforcesMinLength(t *testing.T) {
	r, _, _ := setupTestRouter(t)
	registerUser(t, r, "admin", "secret123")
	registerUser(t, r, "bob", "secret123")
	adminToken := loginToken(t, r, "admin", "secret123")

	short := doJSON(r, "PUT", "/api/users/2/password", adminToken, map[string]string{"new_password": "a"})
	if short.Code != http.StatusBadRequest {
		t.Fatalf("short reset: HTTP %d, want 400; body=%s", short.Code, short.Body.String())
	}

	long := doJSON(r, "PUT", "/api/users/2/password", adminToken, map[string]string{"new_password": "longpassword"})
	if long.Code != http.StatusOK {
		t.Fatalf("valid reset: HTTP %d, want 200; body=%s", long.Code, long.Body.String())
	}
}

func TestForgotPasswordEnforcesMinLength(t *testing.T) {
	r, _, _ := setupTestRouter(t)
	token := registerUser(t, r, "admin", "secret123")
	questions := map[string]string{
		"question1": "q1", "answer1": "answer1",
		"question2": "q2", "answer2": "answer2",
		"question3": "q3", "answer3": "answer3",
	}
	if got := doJSON(r, http.MethodPost, "/api/security/questions", token, questions).Code; got != http.StatusOK {
		t.Fatalf("set security questions returned %d", got)
	}
	reset := map[string]string{
		"username": "admin", "answer1": "answer1", "answer2": "answer2", "answer3": "answer3", "new_password": "a",
	}
	if got := doJSON(r, http.MethodPost, "/api/security/forgot/reset", "", reset).Code; got != http.StatusBadRequest {
		t.Fatalf("short forgot-password reset returned %d, want 400", got)
	}
}

// TestUserListDoesNotLeakAPIKeys locks the bearer-token suppression fix:
// GetAllUsers no longer returns api_key for every user — the owner reads
// their own key via /auth/me.
func TestUserListDoesNotLeakAPIKeys(t *testing.T) {
	r, _, _ := setupTestRouter(t)
	registerUser(t, r, "admin", "secret123")
	token := loginToken(t, r, "admin", "secret123")

	w := doJSON(r, "GET", "/api/users", token, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("user list: HTTP %d", w.Code)
	}
	if strings.Contains(w.Body.String(), "api_key") {
		t.Fatalf("user list response leaks api_key: %s", w.Body.String())
	}
}

func TestUploadAndPathTraversal(t *testing.T) {
	r, _, dir := setupTestRouter(t)
	token := registerUser(t, r, "admin", "secret123")

	if got := doUpload(r, "", "image.png", []byte("not authenticated")).Code; got != http.StatusUnauthorized {
		t.Fatalf("anonymous upload returned %d, want 401", got)
	}
	if got := doUpload(r, token, "payload.html", []byte("<script>alert(1)</script>")).Code; got != http.StatusBadRequest {
		t.Fatalf("active-content upload returned %d, want 400", got)
	}
	pngHeader := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0}
	if got := doUpload(r, token, "safe.png", pngHeader).Code; got != http.StatusOK {
		t.Fatalf("valid PNG upload returned %d, want 200", got)
	}

	// Plant a secret file outside the upload directory.
	secret := filepath.Join(dir, "secret.txt")
	if err := os.WriteFile(secret, []byte("TOPSECRET"), 0644); err != nil {
		t.Fatal(err)
	}

	// Traversal attempts must not return the secret.
	for _, p := range []string{
		"/uploads/../secret.txt",
		"/uploads/..%2f..%2fsecret.txt",
		"/uploads/....//secret.txt",
	} {
		w := doJSON(r, "GET", p, "", nil)
		if strings.Contains(w.Body.String(), "TOPSECRET") {
			t.Fatalf("path traversal via %q leaked secret", p)
		}
	}
}

// TestAppRoutesUsePublicRateLimiter locks the limiter onto an app's public
// routes: with RateLimit=1 the second call must be rejected.
func TestAppRoutesUsePublicRateLimiter(t *testing.T) {
	_, db, dir := setupTestRouter(t)
	secret, err := sysconfig.GetConfig(db, "jwt_secret", 0)
	if err != nil {
		t.Fatal(err)
	}
	r := NewRouter(config.Config{
		CORSOrigin: "*",
		RateLimit:  1,
		UploadDir:  filepath.Join(dir, "uploads"),
	}, db, secret)
	if got := doJSON(r, http.MethodGet, "/api/qrcode?content=hello", "", nil).Code; got != http.StatusOK {
		t.Fatalf("first QR request returned %d", got)
	}
	if got := doJSON(r, http.MethodGet, "/api/qrcode?content=hello", "", nil).Code; got != http.StatusTooManyRequests {
		t.Fatalf("second QR request returned %d, want 429", got)
	}
}

// 限流键取自 c.ClientIP()。gin 默认信任所有来源的 X-Forwarded-For，客户端每次
// 换一个伪造值就能把「每 IP 每分钟 N 次」的登录爆破防护变成无限次。NewRouter
// 只信任回环与内网网段，所以公网直连带来的 XFF 必须被忽略。
func TestSpoofedForwardedForCannotBypassRateLimit(t *testing.T) {
	_, db, dir := setupTestRouter(t)
	secret, err := sysconfig.GetConfig(db, "jwt_secret", 0)
	if err != nil {
		t.Fatal(err)
	}
	r := NewRouter(config.Config{
		CORSOrigin: "*",
		RateLimit:  1,
		UploadDir:  filepath.Join(dir, "uploads"),
	}, db, secret)

	for i, spoofed := range []string{"1.1.1.1", "2.2.2.2"} {
		req := httptest.NewRequest(http.MethodGet, "/api/qrcode?content=hello", nil)
		// TEST-NET-3 地址，模拟公网直连：不在受信代理网段内。
		req.RemoteAddr = "203.0.113.9:1234"
		req.Header.Set("X-Forwarded-For", spoofed)
		recorder := httptest.NewRecorder()
		r.ServeHTTP(recorder, req)

		if i == 0 && recorder.Code != http.StatusOK {
			t.Fatalf("首次请求返回 %d，期望 200", recorder.Code)
		}
		if i == 1 && recorder.Code != http.StatusTooManyRequests {
			t.Fatalf("伪造 X-Forwarded-For 绕过了限流：返回 %d，期望 429", recorder.Code)
		}
	}
}

// TestBootstrapReadsBypassRateLimiter protects the SPA startup reads. They are
// called on every navigation and must never 429: a rejected setup-required call
// leaves setupRequired=false, which sends a first-time install to the login
// page instead of admin creation, with no visible error. With RateLimit=1 any
// counted call would be rejected on the second attempt.
func TestBootstrapReadsBypassRateLimiter(t *testing.T) {
	_, db, _ := setupTestRouter(t)
	secret, err := sysconfig.GetConfig(db, "jwt_secret", 0)
	if err != nil {
		t.Fatal(err)
	}
	r := NewRouter(config.Config{CORSOrigin: "*", RateLimit: 1}, db, secret)
	for i := 0; i < 5; i++ {
		if got := doJSON(r, http.MethodGet, "/api/configs/public", "", nil).Code; got != http.StatusOK {
			t.Fatalf("configs/public call %d returned %d, want 200", i+1, got)
		}
		if got := doJSON(r, http.MethodGet, "/api/auth/setup-required", "", nil).Code; got != http.StatusOK {
			t.Fatalf("setup-required call %d returned %d, want 200", i+1, got)
		}
		// 首屏引导请求同样不能被限流：它是「应用是否可用」的唯一依据，被 429
		// 后前端只能按默认值渲染，首次安装会被错误地带到登录页。
		if got := doJSON(r, http.MethodGet, "/api/bootstrap", "", nil).Code; got != http.StatusOK {
			t.Fatalf("bootstrap call %d returned %d, want 200", i+1, got)
		}
	}
}

func TestSystemConfigsEndpointRequiresAdmin(t *testing.T) {
	r, _, _ := setupTestRouter(t)
	adminTok := registerUser(t, r, "admin", "secret123")
	userTok := registerUser(t, r, "bob", "secret123")

	w := doJSON(r, "GET", "/api/configs/system", "", nil)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("anon GET /configs/system = %d, want 401", w.Code)
	}
	w = doJSON(r, "GET", "/api/configs/system", userTok, nil)
	if w.Code != http.StatusForbidden {
		t.Fatalf("non-admin GET /configs/system = %d, want 403", w.Code)
	}
	w = doJSON(r, "GET", "/api/configs/system", adminTok, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("admin GET /configs/system = %d, want 200", w.Code)
	}
}

// TestSystemConfigMeta locks the admin metadata endpoint: access control,
// payload shape (type/label/description), DB-backed values, and exclusion of
// internal keys.
func TestSystemConfigMeta(t *testing.T) {
	r, _, _ := setupTestRouter(t)
	adminTok := registerUser(t, r, "admin", "secret123")
	userTok := registerUser(t, r, "bob", "secret123")

	w := doJSON(r, "GET", "/api/configs/meta", "", nil)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("anon GET /configs/meta = %d, want 401", w.Code)
	}
	w = doJSON(r, "GET", "/api/configs/meta", userTok, nil)
	if w.Code != http.StatusForbidden {
		t.Fatalf("non-admin GET /configs/meta = %d, want 403", w.Code)
	}

	w = doJSON(r, "GET", "/api/configs/meta", adminTok, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("admin GET /configs/meta = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	items := decode(t, w)["data"].([]interface{})
	var allowReg map[string]interface{}
	for _, it := range items {
		m := it.(map[string]interface{})
		if m["key"] == "jwt_secret" {
			t.Fatalf("meta leaks jwt_secret: %s", w.Body.String())
		}
		if m["key"] == "allow_register" {
			allowReg = m
		}
	}
	if allowReg == nil {
		t.Fatalf("meta missing allow_register: %s", w.Body.String())
	}
	if allowReg["scope"] != "system" || allowReg["type"] != "bool" {
		t.Fatalf("allow_register meta wrong: %v", allowReg)
	}
	if allowReg["value"] != "true" || allowReg["default"] != "true" {
		t.Fatalf("allow_register value/default wrong: %v", allowReg)
	}
	if allowReg["label"] == "" || allowReg["description"] == "" || allowReg["group"] != "access" {
		t.Fatalf("allow_register missing label/description/group: %v", allowReg)
	}
}

// TestUserConfigMeta covers the per-user metadata endpoint: any authenticated
// user sees user-scope configs with the registered default as the effective
// value until they override it.
func TestUserConfigMeta(t *testing.T) {
	r, _, _ := setupTestRouter(t)
	token := registerUser(t, r, "admin", "secret123")

	w := doJSON(r, "GET", "/api/configs/user/meta", "", nil)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("anon GET /configs/user/meta = %d, want 401", w.Code)
	}

	w = doJSON(r, "GET", "/api/configs/user/meta", token, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /configs/user/meta = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	items := decode(t, w)["data"].([]interface{})
	var theme map[string]interface{}
	var glass map[string]interface{}
	for _, it := range items {
		m := it.(map[string]interface{})
		if m["key"] == "jwt_secret" {
			t.Fatalf("user meta leaks jwt_secret: %s", w.Body.String())
		}
		if m["key"] == "theme_mode" {
			theme = m
		}
		if m["key"] == "glass_effect" {
			glass = m
		}
	}
	if theme == nil {
		t.Fatalf("user meta missing theme_mode: %s", w.Body.String())
	}
	if theme["scope"] != "user" || theme["type"] != "select" {
		t.Fatalf("theme_mode meta wrong: %v", theme)
	}
	if theme["value"] != "system" || theme["default"] != "system" {
		t.Fatalf("theme_mode default resolution wrong: %v", theme)
	}
	opts, ok := theme["options"].([]interface{})
	if !ok || len(opts) != 3 {
		t.Fatalf("theme_mode options wrong: %v", theme)
	}
	if glass == nil {
		t.Fatalf("user meta missing glass_effect: %s", w.Body.String())
	}
	if glass["scope"] != "user" || glass["type"] != "bool" || glass["value"] != "true" || glass["default"] != "true" {
		t.Fatalf("glass_effect meta wrong: %v", glass)
	}
}

// TestConfigListScopesForNonAdmin verifies the merged config list no longer
// leaks non-public system configs to regular users: they see public system
// keys plus their own per-user keys, while admins still see all system keys.
func TestConfigListScopesForNonAdmin(t *testing.T) {
	r, db, _ := setupTestRouter(t)
	adminTok := registerUser(t, r, "admin", "secret123")
	userTok := registerUser(t, r, "bob", "secret123") // id 2

	// Given: a non-public system config and a per-user config owned by bob.
	if err := db.Create(&database.SystemConfig{UserID: 0, Key: "feature_flag", Value: "on", Public: false}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&database.SystemConfig{UserID: 2, Key: "my_pref", Value: "compact"}).Error; err != nil {
		t.Fatal(err)
	}

	// When/Then: bob gets public system keys + his own keys, not feature_flag.
	w := doJSON(r, "GET", "/api/configs", userTok, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /configs = %d", w.Code)
	}
	data := decode(t, w)["data"].(map[string]interface{})
	if _, ok := data["site_title"]; !ok {
		t.Fatalf("non-admin list missing public key site_title: %v", data)
	}
	if _, ok := data["feature_flag"]; ok {
		t.Fatalf("non-admin list leaked non-public system key: %v", data)
	}
	if data["my_pref"] != "compact" {
		t.Fatalf("non-admin list missing own user key: %v", data)
	}

	// When/Then: the admin still sees the non-public system key.
	w = doJSON(r, "GET", "/api/configs", adminTok, nil)
	adminData := decode(t, w)["data"].(map[string]interface{})
	if adminData["feature_flag"] != "on" {
		t.Fatalf("admin list missing non-public system key: %v", adminData)
	}
}

// TestUpdateConfigScopeEnforcement covers the registry-driven write path:
// system keys are admin-only and type-validated, user keys are type-validated
// and stored per-user.
func TestUpdateConfigScopeEnforcement(t *testing.T) {
	r, db, _ := setupTestRouter(t)
	adminTok := registerUser(t, r, "admin", "secret123")
	userTok := registerUser(t, r, "bob", "secret123") // id 2

	// Non-admin writing a system key -> 403.
	w := doJSON(r, "PUT", "/api/configs", userTok, map[string]string{"key": "allow_register", "value": "false"})
	if w.Code != http.StatusForbidden {
		t.Fatalf("non-admin system write = %d, want 403", w.Code)
	}

	// Admin writing an invalid bool -> 400.
	w = doJSON(r, "PUT", "/api/configs", adminTok, map[string]string{"key": "allow_register", "value": "maybe"})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid bool write = %d, want 400; body=%s", w.Code, w.Body.String())
	}

	// Admin writing a valid bool -> 200, persisted at user_id=0.
	w = doJSON(r, "PUT", "/api/configs", adminTok, map[string]string{"key": "allow_register", "value": "false"})
	if w.Code != http.StatusOK {
		t.Fatalf("admin bool write = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var row database.SystemConfig
	if err := db.Where("user_id = 0 AND key = ?", "allow_register").First(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.Value != "false" {
		t.Fatalf("allow_register = %q, want false", row.Value)
	}

	// User-scope key with an option outside the select list -> 400.
	w = doJSON(r, "PUT", "/api/configs", userTok, map[string]string{"key": "theme_mode", "value": "neon"})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid select write = %d, want 400; body=%s", w.Code, w.Body.String())
	}

	// User-scope key with a valid option -> 200, stored under the caller.
	w = doJSON(r, "PUT", "/api/configs", userTok, map[string]string{"key": "theme_mode", "value": "dark"})
	if w.Code != http.StatusOK {
		t.Fatalf("user config write = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var urow database.SystemConfig
	if err := db.Where("user_id = 2 AND key = ?", "theme_mode").First(&urow).Error; err != nil {
		t.Fatalf("theme_mode not stored per-user: %v", err)
	}
	if urow.Value != "dark" {
		t.Fatalf("theme_mode = %q, want dark", urow.Value)
	}
}

// TestUserConfigIsolation proves two users' overrides of the same user-scope
// key are independent.
func TestUserConfigIsolation(t *testing.T) {
	r, _, _ := setupTestRouter(t)
	adminTok := registerUser(t, r, "admin", "secret123")
	userTok := registerUser(t, r, "bob", "secret123")

	if w := doJSON(r, "PUT", "/api/configs", adminTok, map[string]string{"key": "theme_mode", "value": "dark"}); w.Code != http.StatusOK {
		t.Fatalf("admin theme write = %d", w.Code)
	}
	if w := doJSON(r, "PUT", "/api/configs", userTok, map[string]string{"key": "theme_mode", "value": "light"}); w.Code != http.StatusOK {
		t.Fatalf("bob theme write = %d", w.Code)
	}

	readTheme := func(token string) interface{} {
		w := doJSON(r, "GET", "/api/configs/user/meta", token, nil)
		for _, it := range decode(t, w)["data"].([]interface{}) {
			m := it.(map[string]interface{})
			if m["key"] == "theme_mode" {
				return m["value"]
			}
		}
		return nil
	}
	if v := readTheme(adminTok); v != "dark" {
		t.Fatalf("admin theme_mode = %v, want dark", v)
	}
	if v := readTheme(userTok); v != "light" {
		t.Fatalf("bob theme_mode = %v, want light", v)
	}
}

// TestAdHocConfigWritesCallerScope locks the legacy behavior for unregistered
// keys: they are stored against the caller's user_id and show up in the
// caller's merged config list.
func TestAdHocConfigWritesCallerScope(t *testing.T) {
	r, db, _ := setupTestRouter(t)
	registerUser(t, r, "admin", "secret123")
	userTok := registerUser(t, r, "bob", "secret123") // id 2

	w := doJSON(r, "PUT", "/api/configs", userTok, map[string]string{"key": "custom_note", "value": "hello"})
	if w.Code != http.StatusOK {
		t.Fatalf("ad-hoc write = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var row database.SystemConfig
	if err := db.Where("user_id = 2 AND key = ?", "custom_note").First(&row).Error; err != nil {
		t.Fatalf("ad-hoc key not stored per-user: %v", err)
	}
	if row.Value != "hello" {
		t.Fatalf("custom_note = %q, want hello", row.Value)
	}

	w = doJSON(r, "GET", "/api/configs", userTok, nil)
	if v := decode(t, w)["data"].(map[string]interface{})["custom_note"]; v != "hello" {
		t.Fatalf("ad-hoc key missing from merged list: %v", v)
	}
}

// 删除账号必须连带清理该账号在应用内的数据：框架不认识这些表，靠
// apps.RegisterUserDataCleanup 注册的清理函数完成。
func TestDeleteUserPurgesOwnedData(t *testing.T) {
	r, db, _ := setupTestRouter(t)
	adminToken := registerUser(t, r, "admin", "secret123")
	registerUser(t, r, "bob", "secret123")

	var bob database.User
	if err := db.Where("username = ?", "bob").First(&bob).Error; err != nil {
		t.Fatal(err)
	}
	// 本测试包只注册了 qrcode 应用，没有注册提醒路由，因此直接按模型造数据；
	// 清理逻辑本身走的是 apps.RegisterUserDataCleanup 注册的钩子。
	due := time.Now().Add(time.Hour).UTC()
	item := reminder.Reminder{UserID: bob.ID, ListID: 1, Title: "bob 的提醒", DueAt: &due, RepeatRule: "none", Calendar: "solar", Version: 1}
	if err := db.Create(&item).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&reminder.ReminderChannel{ReminderID: item.ID, UserID: bob.ID, Channel: "inapp", Enabled: true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&reminder.DeliveryJob{
		UserID: bob.ID, ReminderID: item.ID, Channel: "inapp",
		ScheduledFor: due, RunAt: due, Status: "pending", IdempotencyKey: "cascade-test",
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&reminder.Countdown{UserID: bob.ID, Title: "bob 的纪念日", TargetDate: due, Color: "rose"}).Error; err != nil {
		t.Fatal(err)
	}
	if w := doJSON(r, "DELETE", "/api/users/"+strconv.FormatUint(uint64(bob.ID), 10), adminToken, nil); w.Code != http.StatusOK {
		t.Fatalf("delete user: %d %s", w.Code, w.Body.String())
	}

	for _, table := range []string{"reminders", "reminder_channels", "delivery_jobs", "countdowns", "notifications"} {
		var count int64
		if err := db.Table(table).Where("user_id = ?", bob.ID).Count(&count).Error; err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if count != 0 {
			t.Fatalf("%s 仍有 %d 行属于已删除账号", table, count)
		}
	}
}

func loginToken(t *testing.T, r http.Handler, username, password string) string {
	t.Helper()
	w := doJSON(r, "POST", "/api/auth/login", "", map[string]string{"username": username, "password": password})
	if w.Code != http.StatusOK {
		t.Fatalf("login %s: status %d", username, w.Code)
	}
	return decode(t, w)["data"].(map[string]interface{})["token"].(string)
}
