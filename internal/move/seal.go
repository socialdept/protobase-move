package move

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
)

// sealInfo binds the key to its use. The control plane's ImportSlots uses
// the same string.
const sealInfo = "protobase-move env v1"

// Seal encrypts plain to the import slot's X25519 public key (base64), so
// only the control plane can read it: an ephemeral key pair, HKDF-SHA256
// over the shared secret with both public keys as salt, and AES-256-GCM.
// The result is base64(ephemeral public key | nonce | ciphertext | tag).
func Seal(slotKey string, plain []byte) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(slotKey)
	if err != nil || len(raw) != 32 {
		return "", errors.New("the slot's seal key is not a 32 byte key")
	}
	curve := ecdh.X25519()
	public, err := curve.NewPublicKey(raw)
	if err != nil {
		return "", err
	}
	ephemeral, err := curve.GenerateKey(rand.Reader)
	if err != nil {
		return "", err
	}
	shared, err := ephemeral.ECDH(public)
	if err != nil {
		return "", err
	}
	salt := append(append([]byte{}, ephemeral.PublicKey().Bytes()...), raw...)
	key, err := hkdf.Key(sha256.New, shared, salt, sealInfo, 32)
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
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	out := append(append(ephemeral.PublicKey().Bytes(), nonce...), gcm.Seal(nil, nonce, plain, nil)...)
	return base64.StdEncoding.EncodeToString(out), nil
}

// open reverses Seal with the slot's private key, for tests.
func open(slotSecret []byte, sealed string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil || len(raw) < 32+12+16 {
		return nil, errors.New("not sealed")
	}
	curve := ecdh.X25519()
	private, err := curve.NewPrivateKey(slotSecret)
	if err != nil {
		return nil, err
	}
	ephemeral, err := curve.NewPublicKey(raw[:32])
	if err != nil {
		return nil, err
	}
	shared, err := private.ECDH(ephemeral)
	if err != nil {
		return nil, err
	}
	salt := append(append([]byte{}, raw[:32]...), private.PublicKey().Bytes()...)
	key, err := hkdf.Key(sha256.New, shared, salt, sealInfo, 32)
	if err != nil {
		return nil, err
	}
	block, _ := aes.NewCipher(key)
	gcm, _ := cipher.NewGCM(block)
	return gcm.Open(nil, raw[32:44], raw[44:], nil)
}
