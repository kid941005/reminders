package reminder

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"smallgo/server/logger"
	"smallgo/server/sysconfig"

	"gorm.io/gorm"
)

const (
	// encryptionEnvelopePrefix 标记带密钥标识的密文信封；旧版本密文没有前缀。
	encryptionEnvelopePrefix = "v2"
	dataKeyConfigKey         = "data_key"
	dataKeyIDConfigKey       = "data_key_id"
	dataKeyEnvVar            = "REMINDER_DATA_KEY"
)

var errEncryptionKeyMismatch = errors.New("数据加密密钥与现有密文不匹配")

// encryptionKeyID 返回密钥的公开短标识，用于识别密文属于哪把密钥。
func encryptionKeyID(material []byte) string {
	sum := sha256.Sum256(material)
	return hex.EncodeToString(sum[:8])
}

// encryptionMaterial 解析当前生效的加密密钥：
//   - 设置了 REMINDER_DATA_KEY 时以环境变量为准，密钥不落库；
//   - 否则使用数据库中自动生成并持久化的独立 data_key。
//
// 两条路径都不会再依赖 jwt_secret，避免改 JWT 密钥导致历史密文不可解。
func encryptionMaterial(db *gorm.DB) ([]byte, string, error) {
	if raw := strings.TrimSpace(os.Getenv(dataKeyEnvVar)); raw != "" {
		sum := sha256.Sum256([]byte(raw))
		material := sum[:]
		return material, encryptionKeyID(material), nil
	}
	stored, err := sysconfig.GetConfig(db, dataKeyConfigKey, 0)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, "", fmt.Errorf("读取数据加密密钥失败: %w", err)
	}
	if stored == "" {
		buf := make([]byte, 32)
		if _, err := io.ReadFull(rand.Reader, buf); err != nil {
			return nil, "", fmt.Errorf("生成数据加密密钥失败: %w", err)
		}
		stored = hex.EncodeToString(buf)
		if err := sysconfig.UpdateConfig(db, dataKeyConfigKey, stored, 0); err != nil {
			return nil, "", fmt.Errorf("保存数据加密密钥失败: %w", err)
		}
	}
	sum := sha256.Sum256([]byte("smallgo-data-key:" + stored))
	material := sum[:]
	return material, encryptionKeyID(material), nil
}

// legacyEncryptionKey 还原旧版本的密钥派生方式，仅用于升级时迁移历史密文。
func legacyEncryptionKey(db *gorm.DB) ([]byte, error) {
	if raw := strings.TrimSpace(os.Getenv(dataKeyEnvVar)); raw != "" {
		sum := sha256.Sum256([]byte(raw))
		return sum[:], nil
	}
	secret, err := sysconfig.GetConfig(db, "jwt_secret", 0)
	if err != nil || secret == "" {
		return nil, errors.New("旧密文迁移失败：找不到 jwt_secret，且未设置 " + dataKeyEnvVar)
	}
	sum := sha256.Sum256([]byte("reminder-channel:" + secret))
	return sum[:], nil
}

func sealWithKey(material []byte, plain string) (string, error) {
	block, err := aes.NewCipher(material)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plain), nil)
	return base64.RawStdEncoding.EncodeToString(sealed), nil
}

func openWithKey(material []byte, encoded string) (string, error) {
	raw, err := base64.RawStdEncoding.DecodeString(encoded)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(material)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(raw) < gcm.NonceSize() {
		return "", errors.New("invalid encrypted target")
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func encryptTarget(db *gorm.DB, plain string) (string, error) {
	material, id, err := encryptionMaterial(db)
	if err != nil {
		return "", err
	}
	sealed, err := sealWithKey(material, plain)
	if err != nil {
		return "", err
	}
	return encryptionEnvelopePrefix + ":" + id + ":" + sealed, nil
}

func decryptTarget(db *gorm.DB, encoded string) (string, error) {
	material, id, err := encryptionMaterial(db)
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(encoded, encryptionEnvelopePrefix+":") {
		parts := strings.SplitN(encoded, ":", 3)
		if len(parts) != 3 {
			return "", errors.New("invalid encrypted target")
		}
		if parts[1] != id {
			return "", fmt.Errorf("%w（密文密钥 %s，当前密钥 %s）", errEncryptionKeyMismatch, parts[1], id)
		}
		return openWithKey(material, parts[2])
	}
	legacy, err := legacyEncryptionKey(db)
	if err != nil {
		return "", err
	}
	return openWithKey(legacy, encoded)
}

// encryptedColumns 列出所有用 encryptTarget 落库的列。升级时只迁移没有
// v2 信封的历史值，迁移失败的行保持原样并记录日志，不阻断启动。
var encryptedColumns = []struct {
	table  string
	column string
}{
	{"channel_bindings", "target"},
	{"provider_configs", "secret"},
	{"calendar_syncs", "password"},
	{"apple_reminder_syncs", "password"},
	{"apple_reminder_syncs", "session_data"},
}

// InitializeEncryption 在服务启动时校验密钥标识并把历史密文升级为 v2 信封。
// 密钥标识不一致说明部署参数与数据库中的密文来源不同，必须显式修复，
// 不能静默用新密钥覆盖，否则历史数据会永久不可解。
func InitializeEncryption(db *gorm.DB) error {
	material, id, err := encryptionMaterial(db)
	if err != nil {
		return err
	}
	storedID, err := sysconfig.GetConfig(db, dataKeyIDConfigKey, 0)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return fmt.Errorf("读取数据加密密钥标识失败: %w", err)
	}
	switch {
	case storedID == "":
		if err := sysconfig.UpdateConfig(db, dataKeyIDConfigKey, id, 0); err != nil {
			return fmt.Errorf("保存数据加密密钥标识失败: %w", err)
		}
	case storedID != id:
		return fmt.Errorf("%w：数据库记录为 %s，当前生效为 %s；请恢复原来的 %s 或使用原数据库",
			errEncryptionKeyMismatch, storedID, id, dataKeyEnvVar)
	}

	if err := migrateLegacySecrets(db); err != nil {
		return err
	}

	probe, err := encryptTarget(db, "smallgo-data-key-check")
	if err != nil {
		return fmt.Errorf("数据加密自检失败: %w", err)
	}
	if _, err := decryptTarget(db, probe); err != nil {
		return fmt.Errorf("数据加密自检失败: %w", err)
	}
	if len(material) != 32 {
		return errors.New("数据加密密钥长度异常")
	}
	logger.Info("数据加密已就绪（密钥标识 %s）", id)
	return nil
}

func migrateLegacySecrets(db *gorm.DB) error {
	legacy, legacyErr := legacyEncryptionKey(db)
	for _, col := range encryptedColumns {
		var ids []uint
		query := fmt.Sprintf("COALESCE(%s, '') <> '' AND substr(%s, 1, 3) <> 'v2:'", col.column, col.column)
		if err := db.Table(col.table).Where(query).Pluck("id", &ids).Error; err != nil {
			return fmt.Errorf("扫描 %s.%s 失败: %w", col.table, col.column, err)
		}
		for _, id := range ids {
			var row struct {
				Value string
			}
			if err := db.Table(col.table).Select(col.column+" AS value").Where("id = ?", id).Scan(&row).Error; err != nil {
				return fmt.Errorf("读取 %s.%s 失败: %w", col.table, col.column, err)
			}
			if row.Value == "" || strings.HasPrefix(row.Value, encryptionEnvelopePrefix+":") {
				continue
			}
			if legacyErr != nil {
				logger.Warn("无法迁移 %s.%s#%d 的历史密文: %v", col.table, col.column, id, legacyErr)
				continue
			}
			plain, err := openWithKey(legacy, row.Value)
			if err != nil {
				logger.Warn("无法解密 %s.%s#%d 的历史密文，已保持原样: %v", col.table, col.column, id, err)
				continue
			}
			sealed, err := encryptTarget(db, plain)
			if err != nil {
				return fmt.Errorf("重新加密 %s.%s#%d 失败: %w", col.table, col.column, id, err)
			}
			if err := db.Table(col.table).Where("id = ?", id).Update(col.column, sealed).Error; err != nil {
				return fmt.Errorf("写回 %s.%s#%d 失败: %w", col.table, col.column, id, err)
			}
		}
	}
	return nil
}
