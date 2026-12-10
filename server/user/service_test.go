package user

import (
	"errors"
	"path/filepath"
	"testing"

	"smallgo/server/auth"
	"smallgo/server/database"

	"gorm.io/gorm"
)

func newUserTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := database.InitDB(filepath.Join(t.TempDir(), "user.db"))
	if err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = database.CloseDB(db) })
	if err := database.AutoMigrate(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

func TestAPIKeysAreStoredHashedAndLegacyKeysMigrate(t *testing.T) {
	db := newUserTestDB(t)
	legacy := database.User{Username: "legacy", Password: "x", Status: 1, APIKey: "sg_plaintext-key", AuthVersion: 1}
	if err := db.Create(&legacy).Error; err != nil {
		t.Fatal(err)
	}
	if err := UpgradeLegacyAPIKeys(db); err != nil {
		t.Fatalf("upgrade legacy keys: %v", err)
	}
	var stored database.User
	if err := db.First(&stored, legacy.ID).Error; err != nil {
		t.Fatal(err)
	}
	if stored.APIKey != auth.APIKeyHash("sg_plaintext-key") || stored.APIKeyHint != auth.APIKeyHint("sg_plaintext-key") {
		t.Fatalf("legacy key not hashed: %+v", stored)
	}

	raw, err := RegenerateAPIKey(db, legacy.ID)
	if err != nil {
		t.Fatal(err)
	}
	if raw == "" {
		t.Fatal("empty regenerated key")
	}
	if err := db.First(&stored, legacy.ID).Error; err != nil {
		t.Fatal(err)
	}
	if stored.APIKey == raw || stored.APIKey != auth.APIKeyHash(raw) {
		t.Fatalf("regenerated key stored insecurely: %+v", stored)
	}
}

func TestRegisterTrimsUsernameAndRejectsInvalid(t *testing.T) {
	db := newUserTestDB(t)

	result, err := Register(db, "  alice  ", "secret1", "jwt-secret")
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	user := result["user"].(map[string]interface{})
	if user["username"] != "alice" {
		t.Fatalf("username = %v, want alice", user["username"])
	}

	for _, name := range []string{"", "   "} {
		if _, err := Register(db, name, "secret1", "jwt-secret"); !errors.Is(err, ErrUsernameInvalid) {
			t.Fatalf("Register(%q) error = %v, want ErrUsernameInvalid", name, err)
		}
	}
	long := make([]rune, 51)
	for i := range long {
		long[i] = 'a'
	}
	if _, err := Register(db, string(long), "secret1", "jwt-secret"); !errors.Is(err, ErrUsernameInvalid) {
		t.Fatalf("long username error = %v, want ErrUsernameInvalid", err)
	}
}
