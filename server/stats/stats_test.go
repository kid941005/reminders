package stats

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"smallgo/server/database"
	"smallgo/server/sysconfig"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func setupDB(t *testing.T) *gorm.DB {
	t.Helper()
	dir := t.TempDir()
	db, err := database.InitDB(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatalf("init db: %v", err)
	}
	if err := database.AutoMigrate(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if err := sysconfig.InitDefaultConfigs(db); err != nil {
		t.Fatalf("init configs: %v", err)
	}
	// 本发行版把 stats_enabled 默认设为 false（默认不上报）。这里的用例测的是
	// 上报逻辑本身，所以基线显式打开；「管理员关闭」由单独的子测试覆盖。
	if err := sysconfig.UpdateConfig(db, "stats_enabled", "true", 0); err != nil {
		t.Fatalf("enable stats for test: %v", err)
	}
	t.Cleanup(func() { database.CloseDB(db) })
	return db
}

func TestEndpointEnvOverride(t *testing.T) {
	t.Setenv("STATS_ENDPOINT", "http://127.0.0.1:1/fake")
	if got := Endpoint(); got != "http://127.0.0.1:1/fake" {
		t.Fatalf("Endpoint() = %q, want env override", got)
	}
	os.Unsetenv("STATS_ENDPOINT")
	// 独立发行版不内置上报端点：未显式配置时为空，Start/赞赏计数据此判定未启用。
	if got := Endpoint(); got != "" {
		t.Fatalf("Endpoint() default = %q", got)
	}
}

func TestDeviceIDIsHashedAndStable(t *testing.T) {
	dir := t.TempDir()
	a := DeviceID("testapp", dir)
	b := DeviceID("testapp", dir)
	if a != b {
		t.Fatalf("DeviceID not stable: %q vs %q", a, b)
	}
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(a) {
		t.Fatalf("DeviceID = %q, want 32-hex md5", a)
	}
	if DeviceID("otherapp", dir) == a {
		t.Fatalf("different app names must not share device id")
	}
}

func TestPersistentDeviceIDReused(t *testing.T) {
	dir := t.TempDir()
	first := persistentDeviceID(dir)
	if first == "" {
		t.Fatal("persistentDeviceID returned empty")
	}
	if _, err := os.Stat(filepath.Join(dir, "device.id")); err != nil {
		t.Fatalf("device.id not persisted: %v", err)
	}
	if second := persistentDeviceID(dir); second != first {
		t.Fatalf("persistent id changed: %q vs %q", first, second)
	}
}

func TestStatsRuntimeSwitchTakesEffectAfterBoot(t *testing.T) {
	db := setupDB(t)
	if err := sysconfig.UpdateConfig(db, "stats_enabled", "false", 0); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	oldPost := postJSON
	postJSON = func(string, string, io.Reader) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	}
	t.Cleanup(func() { postJSON = oldPost })
	t.Setenv("STATS_ENDPOINT", "http://stats.invalid/heartbeat")

	old := heartbeatInterval
	heartbeatInterval = 20 * time.Millisecond
	t.Cleanup(func() {
		Stop()
		heartbeatInterval = old
	})

	StartWithOptions(db, "testapp", "v1.0.0", "", t.TempDir(), false)
	time.Sleep(70 * time.Millisecond)
	if calls.Load() != 0 {
		t.Fatalf("stats_enabled=false 时不应上报，实际 %d 次", calls.Load())
	}
	if err := sysconfig.UpdateConfig(db, "stats_enabled", "true", 0); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(700 * time.Millisecond)
	for calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if calls.Load() == 0 {
		t.Fatal("运行时开启 stats_enabled 后心跳仍未上报")
	}
}

func TestStatsHardDisableBeatsRuntimeSwitch(t *testing.T) {
	db := setupDB(t)
	var calls atomic.Int32
	oldPost := postJSON
	postJSON = func(string, string, io.Reader) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	}
	t.Cleanup(func() { postJSON = oldPost })
	t.Setenv("STATS_ENDPOINT", "http://stats.invalid/heartbeat")

	old := heartbeatInterval
	heartbeatInterval = 10 * time.Millisecond
	t.Cleanup(func() {
		Stop()
		heartbeatInterval = old
	})

	StartWithOptions(db, "testapp", "v1.0.0", "", t.TempDir(), true)
	time.Sleep(80 * time.Millisecond)
	if calls.Load() != 0 {
		t.Fatalf("DISABLE_STATS 硬关闭时不应上报，实际 %d 次", calls.Load())
	}
}

func TestDonateSupport(t *testing.T) {
	gin.SetMode(gin.TestMode)

	newRouter := func(t *testing.T, db *gorm.DB) *gin.Engine {
		r := gin.New()
		RegisterRoutes(r.Group("/api"), db)
		return r
	}

	t.Run("success", func(t *testing.T) {
		db := setupDB(t)
		var received map[string]any
		var calls atomic.Int32
		fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			_ = json.NewDecoder(r.Body).Decode(&received)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer fake.Close()
		t.Setenv("STATS_ENDPOINT", fake.URL)

		Init("testapp", "v1.0.0", "docker", t.TempDir())
		r := newRouter(t, db)

		resp := httptest.NewRecorder()
		r.ServeHTTP(resp, httptest.NewRequest(http.MethodPost, "/api/donate/support", nil))
		if resp.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", resp.Code, resp.Body.String())
		}
		if calls.Load() != 1 {
			t.Fatalf("upstream calls = %d, want 1", calls.Load())
		}
		if received["event"] != donateEvent {
			t.Fatalf("event = %v, want %q", received["event"], donateEvent)
		}
		if received["app_name"] != "testapp" {
			t.Fatalf("app_name = %v", received["app_name"])
		}
		// 未附带金额时不上报 amount 字段（omitempty）
		if _, ok := received["amount"]; ok {
			t.Fatalf("amount should be omitted when not provided, got %v", received["amount"])
		}
		// 隐私红线：不允许出现主机名字段
		if _, ok := received["hostname"]; ok {
			t.Fatal("hostname must never be reported")
		}
	})

	t.Run("amount forwarded", func(t *testing.T) {
		db := setupDB(t)
		var received map[string]any
		fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewDecoder(r.Body).Decode(&received)
			w.WriteHeader(http.StatusOK)
		}))
		defer fake.Close()
		t.Setenv("STATS_ENDPOINT", fake.URL)

		Init("testapp", "v1.0.0", "", t.TempDir())
		r := newRouter(t, db)

		body := strings.NewReader(`{"amount": 6.6}`)
		resp := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/donate/support", body)
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(resp, req)
		if resp.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", resp.Code, resp.Body.String())
		}
		if received["amount"] != 6.6 {
			t.Fatalf("amount = %v, want 6.6", received["amount"])
		}
	})

	t.Run("negative amount clamped to 0", func(t *testing.T) {
		db := setupDB(t)
		var received map[string]any
		fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewDecoder(r.Body).Decode(&received)
			w.WriteHeader(http.StatusOK)
		}))
		defer fake.Close()
		t.Setenv("STATS_ENDPOINT", fake.URL)

		Init("testapp", "v1.0.0", "", t.TempDir())
		r := newRouter(t, db)

		body := strings.NewReader(`{"amount": -5}`)
		resp := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/donate/support", body)
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(resp, req)
		if resp.Code != http.StatusOK {
			t.Fatalf("status = %d, body = %s", resp.Code, resp.Body.String())
		}
		// 负数金额被钳制为 0，0 值因 omitempty 不上报
		if _, ok := received["amount"]; ok {
			t.Fatalf("clamped amount should be omitted, got %v", received["amount"])
		}
	})

	t.Run("upstream 5xx fails", func(t *testing.T) {
		db := setupDB(t)
		fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer fake.Close()
		t.Setenv("STATS_ENDPOINT", fake.URL)

		Init("testapp", "v1.0.0", "", t.TempDir())
		r := newRouter(t, db)

		resp := httptest.NewRecorder()
		r.ServeHTTP(resp, httptest.NewRequest(http.MethodPost, "/api/donate/support", nil))
		if resp.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500 on upstream failure", resp.Code)
		}
	})

	t.Run("per-user cooldown", func(t *testing.T) {
		db := setupDB(t)
		// 只验证冷却逻辑，不依赖真实网络：直接替换注入点。
		t.Setenv("STATS_ENDPOINT", "http://stats.invalid")
		oldPost := postJSON
		postJSON = func(string, string, io.Reader) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"ok":true}`))}, nil
		}
		defer func() { postJSON = oldPost }()
		Init("testapp", "v1.0.0", "", t.TempDir())

		// 每个请求通过 X-Test-User 指定调用者，模拟已登录中间件写入 userID。
		r := gin.New()
		r.Use(func(c *gin.Context) {
			if raw := c.GetHeader("X-Test-User"); raw != "" {
				uid, _ := strconv.ParseUint(raw, 10, 64)
				c.Set("userID", uint(uid))
			}
			c.Next()
		})
		RegisterRoutes(r.Group("/api"), db)

		donateMu.Lock()
		donateLast = map[uint]time.Time{}
		donateMu.Unlock()

		call := func(uid string) int {
			req := httptest.NewRequest(http.MethodPost, "/api/donate/support", nil)
			req.Header.Set("X-Test-User", uid)
			resp := httptest.NewRecorder()
			r.ServeHTTP(resp, req)
			return resp.Code
		}

		if code := call("7"); code != http.StatusOK {
			t.Fatalf("first call = %d, want 200", code)
		}
		if code := call("7"); code != http.StatusTooManyRequests {
			t.Fatalf("immediate repeat = %d, want 429", code)
		}
		if code := call("8"); code != http.StatusOK {
			t.Fatalf("other user = %d, want 200", code)
		}

		// 冷却窗口过后应可再次点击。
		donateMu.Lock()
		donateLast[7] = time.Now().Add(-2 * donateCooldown)
		donateMu.Unlock()
		if code := call("7"); code != http.StatusOK {
			t.Fatalf("after cooldown = %d, want 200", code)
		}
	})

	t.Run("disabled by admin config", func(t *testing.T) {
		db := setupDB(t)
		if err := sysconfig.UpdateConfig(db, "stats_enabled", "false", 0); err != nil {
			t.Fatalf("disable stats: %v", err)
		}
		fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		}))
		defer fake.Close()
		t.Setenv("STATS_ENDPOINT", fake.URL)

		Init("testapp", "v1.0.0", "", t.TempDir())
		r := newRouter(t, db)

		resp := httptest.NewRecorder()
		r.ServeHTTP(resp, httptest.NewRequest(http.MethodPost, "/api/donate/support", nil))
		if resp.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 when disabled", resp.Code)
		}
	})
}
