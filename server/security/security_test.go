package security

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"smallgo/server/auth"
	"smallgo/server/database"

	"gorm.io/gorm"
)

func newSecurityTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := database.InitDB(filepath.Join(t.TempDir(), "security.db"))
	if err != nil {
		t.Fatalf("init db: %v", err)
	}
	t.Cleanup(func() { _ = database.CloseDB(db) })
	if err := database.AutoMigrate(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

// TestVerifyAnswersDoesNotRevealAccountState ensures an unknown username and an
// account without security questions produce the same error as a wrong answer,
// so the public forgot-password flow cannot be used to enumerate users.
func TestVerifyAnswersDoesNotRevealAccountState(t *testing.T) {
	db := newSecurityTestDB(t)
	if err := db.Create(&database.User{Username: "noquestions", Password: "x", Status: 1}).Error; err != nil {
		t.Fatal(err)
	}

	for _, username := range []string{"ghost", "noquestions"} {
		err := VerifyAnswers(db, username, "a", "b", "c", "", "", "")
		if !errors.Is(err, ErrSecurityAnswerMismatch) {
			t.Fatalf("VerifyAnswers(%q) = %v, want ErrSecurityAnswerMismatch", username, err)
		}
		if err.Error() != ErrSecurityAnswerMismatch.Error() {
			t.Fatalf("VerifyAnswers(%q) leaked a distinct message: %v", username, err)
		}
	}
}

func createSecurityUser(t *testing.T, db *gorm.DB, username string) database.User {
	t.Helper()
	user := database.User{Username: username, Password: "x", Status: 1, APIKey: "sg_original", AuthVersion: 1}
	if err := db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	if err := SetSecurityQuestions(db, user.ID, "q1", "a1", "q2", "a2", "q3", "a3"); err != nil {
		t.Fatal(err)
	}
	return user
}

// 公共找回流程不应返回 user_id，否则可被用来枚举账号。
func TestGetSecurityQuestionsByUsernameHidesUserID(t *testing.T) {
	db := newSecurityTestDB(t)
	createSecurityUser(t, db, "alice")

	questions, err := GetSecurityQuestionsByUsername(db, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := questions["user_id"]; ok {
		t.Fatalf("response must not expose user_id: %#v", questions)
	}
}

// 连续答错达到阈值后锁定账号；即使随后答对也不能绕过，解锁后恢复。
func TestVerifyAnswersLocksAfterRepeatedFailures(t *testing.T) {
	db := newSecurityTestDB(t)
	user := createSecurityUser(t, db, "bob")

	for i := 0; i < maxAnswerAttempts; i++ {
		if err := VerifyAnswers(db, "bob", "x", "y", "z", "", "", ""); !errors.Is(err, ErrSecurityAnswerMismatch) {
			t.Fatalf("attempt %d = %v", i, err)
		}
	}
	var sq database.SecurityQuestion
	if err := db.Where("user_id = ?", user.ID).First(&sq).Error; err != nil {
		t.Fatal(err)
	}
	if sq.LockedUntil == nil || !sq.LockedUntil.After(time.Now()) {
		t.Fatalf("account should be locked: %#v", sq)
	}
	if err := VerifyAnswers(db, "bob", "a1", "a2", "a3", "", "", ""); !errors.Is(err, ErrSecurityAnswerMismatch) {
		t.Fatalf("locked account accepted correct answers: %v", err)
	}

	past := time.Now().Add(-time.Minute)
	if err := db.Model(&sq).Update("locked_until", past).Error; err != nil {
		t.Fatal(err)
	}
	if err := VerifyAnswers(db, "bob", "a1", "a2", "a3", "", "", ""); err != nil {
		t.Fatalf("unlocked account rejected correct answers: %v", err)
	}
	var fresh database.SecurityQuestion
	if err := db.Where("user_id = ?", user.ID).First(&fresh).Error; err != nil {
		t.Fatal(err)
	}
	if fresh.FailedAttempts != 0 || fresh.LockedUntil != nil {
		t.Fatalf("successful verification should reset lock state: %#v", fresh)
	}
}

// bcrypt 存储只接受原文答案，客户端提交的 SHA-256/MD5 摘要不能作为等价凭证。
func TestVerifyAnswersRejectsPrehashedAnswer(t *testing.T) {
	db := newSecurityTestDB(t)
	createSecurityUser(t, db, "carol")

	sum := sha256.Sum256([]byte("a1"))
	digest := hex.EncodeToString(sum[:])
	if err := VerifyAnswers(db, "carol", digest, "a2", "a3", "", "", ""); !errors.Is(err, ErrSecurityAnswerMismatch) {
		t.Fatalf("pre-hashed answer accepted: %v", err)
	}
	if err := VerifyAnswers(db, "carol", "a1", "a2", "a3", "", "", ""); err != nil {
		t.Fatalf("raw answer rejected: %v", err)
	}
}

// 重置密码必须同时吊销 API Key 并递增 auth_version。
func TestVerifyAndResetRevokesAPIKey(t *testing.T) {
	db := newSecurityTestDB(t)
	user := createSecurityUser(t, db, "dave")

	if err := VerifyAndResetPassword(db, "dave", "a1", "a2", "a3", "", "", "", "new-password"); err != nil {
		t.Fatal(err)
	}
	var reloaded database.User
	if err := db.First(&reloaded, user.ID).Error; err != nil {
		t.Fatal(err)
	}
	if reloaded.APIKey != "" {
		t.Fatalf("api key should be revoked, got %q", reloaded.APIKey)
	}
	if reloaded.AuthVersion != user.AuthVersion+1 {
		t.Fatalf("auth version = %d, want %d", reloaded.AuthVersion, user.AuthVersion+1)
	}
	if !auth.VerifyPassword(reloaded.Password, "new-password") {
		t.Fatal("new password was not persisted")
	}
}
