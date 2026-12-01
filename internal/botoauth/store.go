package botoauth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/oauth2"
)

type storedGrant struct {
	ClientID string        `json:"client_id"`
	Token    *oauth2.Token `json:"token"`
	Version  string        `json:"version"`
}

type tokenStore struct {
	dir  string
	aead cipher.AEAD
}

func openTokenStore(dir, encoded string) (*tokenStore, error) {
	if !filepath.IsAbs(dir) {
		return nil, errors.New("Pardis OAuth storage must use an absolute path")
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(raw) != 32 {
		return nil, errors.New("PARDIS_OAUTH_STORAGE_KEY must encode 32 bytes in base64")
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	return &tokenStore{dir: dir, aead: aead}, nil
}

func hashUser(user string) [32]byte { return sha256.Sum256([]byte(user)) }
func userFile(user string) string {
	hash := hashUser(user)
	return hex.EncodeToString(hash[:])
}

func (s *tokenStore) path(key string) string { return filepath.Join(s.dir, key) }
func (s *tokenStore) read(key, aad string, target any) error {
	bytes, err := os.ReadFile(s.path(key))
	if errors.Is(err, os.ErrNotExist) {
		return ErrUnlinked
	}
	if err != nil {
		return err
	}
	if len(bytes) < s.aead.NonceSize() {
		return errors.New("corrupt Pardis session record")
	}
	plain, err := s.aead.Open(nil, bytes[:s.aead.NonceSize()], bytes[s.aead.NonceSize():], []byte(aad))
	if err != nil {
		return fmt.Errorf("decrypt Pardis session: %w", err)
	}
	return json.Unmarshal(plain, target)
}
func (s *tokenStore) write(key, aad string, value any) error {
	plain, err := json.Marshal(value)
	if err != nil {
		return err
	}
	nonce := make([]byte, s.aead.NonceSize())
	if _, err = io.ReadFull(rand.Reader, nonce); err != nil {
		return err
	}
	data := s.aead.Seal(nonce, nonce, plain, []byte(aad))
	file, err := os.OpenFile(s.path(key)+".tmp-"+randomToken(), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	name := file.Name()
	defer func() { _ = os.Remove(name) }()
	if _, err = file.Write(data); err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(name, s.path(key))
}
func (s *tokenStore) delete(key string) error {
	err := os.Remove(s.path(key))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
func randomToken() string {
	bytes := make([]byte, 32)
	if _, err := rand.Read(bytes); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(bytes)
}
