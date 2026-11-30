package main

// ================= 配置密钥加密存储 =================
//
// 此前 TG Token、Webhook、全局 Token 在 AppConfig 表里明文存放，
// 数据库文件或备份一旦泄露，这些凭据等于直接公开。
// 现在 saveConfig 对这三个键自动 AES-256-GCM 加密（前缀 enc:v1:），
// loadGlobalConfig 读取时自动解密，老库的明文值在首次加载时自动回写为密文。
//
// 密钥由会话密钥派生（SHA-256）。会话密钥可经 SESSION_KEY /
// SESSION_KEY_FILE 从数据库之外注入 —— 那种部署下，单独拿到数据库
// 文件解不开这些凭据；密钥只存在库里时，加密仍能挡住备份文件被
// 单独传播、日志/截图顺带泄露明文这类场景，但挡不住整库泄露，
// 这点不要对使用者夸大。
//
// 解密失败（密钥变更等）只记日志并按空值处理，绝不让面板起不来。

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"log"
	"sync"
)

const secretPrefix = "enc:v1:"

var secretConfigKeys = map[string]bool{
	"token":       true,
	"tg_token":    true,
	"webhook_url": true,
}

var (
	secretKeyOnce  sync.Once
	secretKeyCache []byte
	// secretKeyForTest 仅供单元测试注入固定密钥
	secretKeyForTest []byte
)

func secretEncKey() []byte {
	if secretKeyForTest != nil {
		return secretKeyForTest
	}
	secretKeyOnce.Do(func() {
		kb := loadOrCreateSessionKey()
		sum := sha256.Sum256(kb)
		secretKeyCache = sum[:]
	})
	return secretKeyCache
}

// encryptSecretValue 把明文加密为 enc:v1: 形式；空值与已加密值原样返回
func encryptSecretValue(v string) string {
	if v == "" || len(v) >= len(secretPrefix) && v[:len(secretPrefix)] == secretPrefix {
		return v
	}
	key := secretEncKey()
	if len(key) != 32 {
		return v
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return v
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return v
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return v
	}
	out := gcm.Seal(nonce, nonce, []byte(v), nil)
	return secretPrefix + base64.StdEncoding.EncodeToString(out)
}

// decryptSecretValue 解密 enc:v1: 值；明文老值原样返回（供自动迁移判断）
func decryptSecretValue(v string) (string, error) {
	if len(v) < len(secretPrefix) || v[:len(secretPrefix)] != secretPrefix {
		return v, nil
	}
	key := secretEncKey()
	if len(key) != 32 {
		return "", errors.New("加密密钥不可用")
	}
	raw, err := base64.StdEncoding.DecodeString(v[len(secretPrefix):])
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(raw) < gcm.NonceSize() {
		return "", errors.New("密文过短")
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

// decryptConfigSecret 供 loadGlobalConfig 使用：解密失败记日志并按空值处理
func decryptConfigSecret(key, v string) string {
	out, err := decryptSecretValue(v)
	if err != nil {
		log.Printf("[config] 配置 %s 解密失败，已按空值处理: %v", key, err)
		return ""
	}
	return out
}

func isEncryptedValue(v string) bool {
	return len(v) >= len(secretPrefix) && v[:len(secretPrefix)] == secretPrefix
}
