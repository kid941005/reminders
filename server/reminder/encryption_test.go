package reminder

import (
	"crypto/sha256"
	"errors"
	"os"
	"strings"
	"testing"

	"smallgo/server/sysconfig"
)

// unsetEnv 清空环境变量并在测试结束后恢复，用于覆盖「未设置 REMINDER_DATA_KEY」的分支。
func unsetEnv(t *testing.T, key string) {
	t.Helper()
	old, ok := os.LookupEnv(key)
	if err := os.Unsetenv(key); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if ok {
			_ = os.Setenv(key, old)
		} else {
			_ = os.Unsetenv(key)
		}
	})
}

func TestEncryptTargetUsesVersionedEnvelope(t *testing.T) {
	cleanup := testDB(t)
	defer cleanup()
	t.Setenv("REMINDER_DATA_KEY", "unit-test-key")

	sealed, err := encryptTarget(appDB, "secret-value")
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.SplitN(sealed, ":", 3)
	if len(parts) != 3 || parts[0] != "v2" || parts[1] == "" {
		t.Fatalf("unexpected envelope: %q", sealed)
	}
	plain, err := decryptTarget(appDB, sealed)
	if err != nil {
		t.Fatal(err)
	}
	if plain != "secret-value" {
		t.Fatalf("plain = %q", plain)
	}
}

func TestInitializeEncryptionPersistsIndependentKey(t *testing.T) {
	cleanup := testDB(t)
	defer cleanup()
	unsetEnv(t, "REMINDER_DATA_KEY")

	if err := InitializeEncryption(appDB); err != nil {
		t.Fatal(err)
	}
	key, err := sysconfig.GetConfig(appDB, "data_key", 0)
	if err != nil || len(key) != 64 {
		t.Fatalf("data_key = %q, err = %v", key, err)
	}
	id, err := sysconfig.GetConfig(appDB, "data_key_id", 0)
	if err != nil || id == "" {
		t.Fatalf("data_key_id = %q, err = %v", id, err)
	}
	// 再跑一次必须幂等，且改 jwt_secret 不应影响已生成的密文。
	if err := InitializeEncryption(appDB); err != nil {
		t.Fatal(err)
	}
	if err := sysconfig.UpdateConfig(appDB, "jwt_secret", "rotated-jwt", 0); err != nil {
		t.Fatal(err)
	}
	sealed, err := encryptTarget(appDB, "after-jwt-rotation")
	if err != nil {
		t.Fatal(err)
	}
	if plain, err := decryptTarget(appDB, sealed); err != nil || plain != "after-jwt-rotation" {
		t.Fatalf("decrypt after jwt rotation = %q, %v", plain, err)
	}
}

func TestInitializeEncryptionMigratesLegacyEnvCiphertext(t *testing.T) {
	cleanup := testDB(t)
	defer cleanup()
	t.Setenv("REMINDER_DATA_KEY", "legacy-env-key")

	legacyKey := sha256.Sum256([]byte("legacy-env-key"))
	sealed, err := sealWithKey(legacyKey[:], "https://example.com/hook")
	if err != nil {
		t.Fatal(err)
	}
	binding := ChannelBinding{UserID: 1, Channel: ChannelSMS, Target: sealed, TargetMasked: "***", Status: "active"}
	if err := appDB.Create(&binding).Error; err != nil {
		t.Fatal(err)
	}

	if err := InitializeEncryption(appDB); err != nil {
		t.Fatal(err)
	}
	var reloaded ChannelBinding
	if err := appDB.First(&reloaded, binding.ID).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(reloaded.Target, "v2:") {
		t.Fatalf("legacy value was not migrated: %q", reloaded.Target)
	}
	if plain, err := decryptTarget(appDB, reloaded.Target); err != nil || plain != "https://example.com/hook" {
		t.Fatalf("migrated value = %q, %v", plain, err)
	}
}

func TestInitializeEncryptionMigratesLegacyJWTDerivedCiphertext(t *testing.T) {
	cleanup := testDB(t)
	defer cleanup()
	unsetEnv(t, "REMINDER_DATA_KEY")
	if err := sysconfig.UpdateConfig(appDB, "jwt_secret", "legacy-jwt", 0); err != nil {
		t.Fatal(err)
	}

	legacyKey := sha256.Sum256([]byte("reminder-channel:legacy-jwt"))
	sealed, err := sealWithKey(legacyKey[:], "legacy-target")
	if err != nil {
		t.Fatal(err)
	}
	provider := ProviderConfig{Provider: ChannelFeishu, Secret: sealed}
	if err := appDB.Create(&provider).Error; err != nil {
		t.Fatal(err)
	}

	if err := InitializeEncryption(appDB); err != nil {
		t.Fatal(err)
	}
	var reloaded ProviderConfig
	if err := appDB.First(&reloaded, provider.ID).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(reloaded.Secret, "v2:") {
		t.Fatalf("legacy provider secret was not migrated: %q", reloaded.Secret)
	}
	if plain, err := decryptTarget(appDB, reloaded.Secret); err != nil || plain != "legacy-target" {
		t.Fatalf("migrated provider secret = %q, %v", plain, err)
	}
}

func TestInitializeEncryptionRejectsChangedKey(t *testing.T) {
	cleanup := testDB(t)
	defer cleanup()
	t.Setenv("REMINDER_DATA_KEY", "first-key")
	if err := InitializeEncryption(appDB); err != nil {
		t.Fatal(err)
	}

	t.Setenv("REMINDER_DATA_KEY", "second-key")
	if err := InitializeEncryption(appDB); !errors.Is(err, errEncryptionKeyMismatch) {
		t.Fatalf("changed key error = %v, want key mismatch", err)
	}
}

func TestDecryptTargetRejectsEnvelopeFromOtherKey(t *testing.T) {
	cleanup := testDB(t)
	defer cleanup()
	t.Setenv("REMINDER_DATA_KEY", "key-a")
	sealed, err := encryptTarget(appDB, "value")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("REMINDER_DATA_KEY", "key-b")
	if _, err := decryptTarget(appDB, sealed); !errors.Is(err, errEncryptionKeyMismatch) {
		t.Fatalf("cross-key decrypt error = %v, want key mismatch", err)
	}
}

func TestInitializeEncryptionMigratesCalendarAndAppleSecrets(t *testing.T) {
	cleanup := testDB(t)
	defer cleanup()
	t.Setenv("REMINDER_DATA_KEY", "legacy-key")

	legacyKey := sha256.Sum256([]byte("legacy-key"))
	seal := func(value string) string {
		sealed, err := sealWithKey(legacyKey[:], value)
		if err != nil {
			t.Fatal(err)
		}
		return sealed
	}

	calendar := CalendarSync{
		UserID: 2, CalendarURL: "https://example.com/cal/", Username: "u",
		Password: seal("caldav-password"), ListID: 3,
	}
	if err := appDB.Create(&calendar).Error; err != nil {
		t.Fatal(err)
	}
	apple := AppleReminderSync{
		UserID: 4, AppleID: "apple@example.com", Password: seal("apple-password"),
		SessionData: seal("cloudkit-session"), CollectionURL: "https://example.com/lists/",
	}
	if err := appDB.Create(&apple).Error; err != nil {
		t.Fatal(err)
	}

	if err := InitializeEncryption(appDB); err != nil {
		t.Fatal(err)
	}

	var calReloaded CalendarSync
	if err := appDB.First(&calReloaded, calendar.ID).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(calReloaded.Password, "v2:") {
		t.Fatalf("calendar password not migrated: %q", calReloaded.Password)
	}
	if plain, err := decryptTarget(appDB, calReloaded.Password); err != nil || plain != "caldav-password" {
		t.Fatalf("calendar password = %q, %v", plain, err)
	}

	var appleReloaded AppleReminderSync
	if err := appDB.First(&appleReloaded, apple.ID).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(appleReloaded.Password, "v2:") || !strings.HasPrefix(appleReloaded.SessionData, "v2:") {
		t.Fatalf("apple secrets not migrated: %q / %q", appleReloaded.Password, appleReloaded.SessionData)
	}
	if plain, err := decryptTarget(appDB, appleReloaded.SessionData); err != nil || plain != "cloudkit-session" {
		t.Fatalf("cloudkit session = %q, %v", plain, err)
	}
}
