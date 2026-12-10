package gateway

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"sort"
	"strings"
)

// padBlock is WeCom's 32-byte PKCS#7 padding block size.
const padBlock = 32

// seal verifies WeCom callback signatures and encrypts/decrypts AES-256-CBC callback payloads.
type seal struct {
	token    string
	key      []byte
	receiver string
}

// newSeal constructs a seal from the callback token, 43-char base64 EncodingAESKey, and corp ID.
func newSeal(token, encodingKey, receiver string) (*seal, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encodingKey) + "=")
	if err != nil || len(key) != 32 {
		return nil, errors.New("EncodingAESKey must be 43 base64 characters.")
	}
	return &seal{token: token, key: key, receiver: receiver}, nil
}

// signature computes the SHA-1 signature over sorted token, timestamp, nonce, and ciphertext.
func (s *seal) signature(timestamp, nonce, encrypted string) string {
	parts := []string{s.token, timestamp, nonce, encrypted}
	sort.Strings(parts)
	sum := sha1.Sum([]byte(strings.Join(parts, "")))
	return hex.EncodeToString(sum[:])
}

// open verifies the request signature and decrypts and validates the WeCom payload.
func (s *seal) open(signature, timestamp, nonce, encrypted string) ([]byte, error) {
	if subtle.ConstantTimeCompare([]byte(s.signature(timestamp, nonce, encrypted)), []byte(signature)) != 1 {
		return nil, errors.New("invalid signature")
	}
	raw, err := base64.StdEncoding.DecodeString(encrypted)
	if err != nil {
		return nil, errors.New("invalid base64 ciphertext")
	}
	plain, err := unpad(decrypt(s.key, raw))
	// Plaintext format: 16-byte random prefix | 4-byte big-endian length | message | receiver corp ID.
	if err != nil || len(plain) < 20 {
		return nil, errors.New("decryption failed or invalid payload")
	}
	length := int(binary.BigEndian.Uint32(plain[16:20]))
	if length < 0 || 20+length > len(plain) {
		return nil, errors.New("decryption failed or invalid payload")
	}
	if receiver := string(plain[20+length:]); s.receiver != "" && receiver != s.receiver {
		return nil, errors.New("corpid mismatch")
	}
	return plain[20 : 20+length], nil
}

// close encrypts message in WeCom's AES-CBC callback format.
func (s *seal) close(message []byte) string {
	noise := make([]byte, 16)
	rand.Read(noise)
	length := make([]byte, 4)
	binary.BigEndian.PutUint32(length, uint32(len(message)))
	plain := bytes.Join([][]byte{noise, length, message, []byte(s.receiver)}, nil)
	padding := padBlock - len(plain)%padBlock
	plain = append(plain, bytes.Repeat([]byte{byte(padding)}, padding)...)
	block, _ := aes.NewCipher(s.key)
	sealed := make([]byte, len(plain))
	cipher.NewCBCEncrypter(block, s.key[:aes.BlockSize]).CryptBlocks(sealed, plain)
	return base64.StdEncoding.EncodeToString(sealed)
}

// decrypt performs AES-256-CBC decryption using key[:16] as the IV.
func decrypt(key, sealed []byte) []byte {
	block, err := aes.NewCipher(key)
	if err != nil || len(sealed) == 0 || len(sealed)%aes.BlockSize != 0 {
		return nil
	}
	plain := make([]byte, len(sealed))
	cipher.NewCBCDecrypter(block, key[:aes.BlockSize]).CryptBlocks(plain, sealed)
	return plain
}

// unpad validates and strips PKCS#7 padding up to padBlock bytes.
func unpad(plain []byte) ([]byte, error) {
	if len(plain) == 0 {
		return nil, errors.New("empty plaintext")
	}
	padding := int(plain[len(plain)-1])
	if padding < 1 || padding > padBlock || padding > len(plain) {
		return nil, errors.New("invalid PKCS#7 padding")
	}
	for _, b := range plain[len(plain)-padding:] {
		if int(b) != padding {
			return nil, errors.New("invalid PKCS#7 padding")
		}
	}
	return plain[:len(plain)-padding], nil
}

// decryptFile decrypts an incoming WeCom media file using its base64-encoded AES-256 key.
func decryptFile(sealed []byte, encodedKey string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(encodedKey + strings.Repeat("=", (4-len(encodedKey)%4)%4))
	if err != nil || len(key) != 32 {
		return nil, errors.New("Invalid AES media decryption key.")
	}
	plain, err := unpad(decrypt(key, sealed))
	if err != nil {
		return nil, errors.New("Failed to decrypt media file.")
	}
	return plain, nil
}
