// Package secret provides AES-256-GCM encryption for values stored at rest
// (BMC passwords). The key comes from an explicit source or an
// auto-generated key file; a copied data dir is useless without the key.
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const keyLen = 32 // AES-256

type Box struct {
	gcm cipher.AEAD

	mu sync.Mutex
	// pendingKey and pendingFile hold a key that is not on disk yet.
	pendingKey  []byte
	pendingFile string
}

// ErrKeyFileExists is returned by Persist when a key file appeared after start.
var ErrKeyFileExists = errors.New("secret: a key file appeared after the driver started — restart the driver to use it")

// parseKey accepts a 32-byte key as hex (64 chars) or base64.
func parseKey(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if len(s) == hex.EncodedLen(keyLen) {
		if b, err := hex.DecodeString(s); err == nil {
			return b, nil
		}
	}
	if b, err := base64.StdEncoding.DecodeString(s); err == nil && len(b) == keyLen {
		return b, nil
	}
	if b, err := base64.RawStdEncoding.DecodeString(s); err == nil && len(b) == keyLen {
		return b, nil
	}
	return nil, fmt.Errorf("secret: key must be %d bytes (hex or base64)", keyLen)
}

func newBox(key []byte) (*Box, error) {
	if len(key) != keyLen {
		return nil, fmt.Errorf("secret: key must be %d bytes", keyLen)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Box{gcm: gcm}, nil
}

// FromString builds a Box from a hex/base64 key string.
func FromString(key string) (*Box, error) {
	b, err := parseKey(key)
	if err != nil {
		return nil, err
	}
	return newBox(b)
}

// Load resolves a key in priority order:
//  1. keyString (from --secret-key-file contents or SNAPSHOT_SECRET_KEY), if non-empty
//  2. an existing keyFile
//  3. a freshly generated key persisted to keyFile (0600)
func Load(keyString, keyFile string) (*Box, error) {
	box, _, err := Open(keyString, keyFile, false)
	return box, err
}

// Open is Load for a data dir that may already hold encrypted values. With
// hold set, a missing key file is not written: the new key stays in memory
// until Persist, so the original file can still be put back. missing reports
// that case.
func Open(keyString, keyFile string, hold bool) (box *Box, missing bool, err error) {
	if strings.TrimSpace(keyString) != "" {
		box, err = FromString(keyString)
		return box, false, err
	}
	if data, rerr := os.ReadFile(keyFile); rerr == nil {
		box, err = FromString(string(data))
		return box, false, err
	} else if !errors.Is(rerr, os.ErrNotExist) {
		return nil, false, rerr
	}
	key := make([]byte, keyLen)
	if _, err := rand.Read(key); err != nil {
		return nil, false, err
	}
	box, err = newBox(key)
	if err != nil {
		return nil, false, err
	}
	box.pendingKey, box.pendingFile = key, keyFile
	if hold {
		return box, true, nil
	}
	return box, false, box.Persist()
}

// Persist writes a held key to its key file (0600); a no-op once the key is on
// disk. It never replaces a file that is already there.
func (b *Box) Persist() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.pendingFile == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(b.pendingFile), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(b.pendingFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return ErrKeyFileExists
	}
	if err != nil {
		return err
	}
	if _, err := f.WriteString(hex.EncodeToString(b.pendingKey)); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	b.pendingKey, b.pendingFile = nil, ""
	return nil
}

// Held reports whether the key is still only in memory.
func (b *Box) Held() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pendingFile != ""
}

// Encrypt returns base64(nonce||ciphertext).
func (b *Box) Encrypt(plaintext string) (string, error) {
	nonce := make([]byte, b.gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := b.gcm.Seal(nonce, nonce, []byte(plaintext), nil)
	return base64.StdEncoding.EncodeToString(sealed), nil
}

// Decrypt reverses Encrypt.
func (b *Box) Decrypt(encoded string) (string, error) {
	sealed, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", err
	}
	ns := b.gcm.NonceSize()
	if len(sealed) < ns {
		return "", errors.New("secret: ciphertext too short")
	}
	nonce, ct := sealed[:ns], sealed[ns:]
	plaintext, err := b.gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return "", err
	}
	return string(plaintext), nil
}
