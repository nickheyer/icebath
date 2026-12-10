package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"time"
)

// Fernet token parameters for vault encryption (AES-128-CBC with HMAC-SHA256).
const (
	fernetVersion = 0x80
	fernetHeader  = 1 + 8 + aes.BlockSize
	fernetMinimum = fernetHeader + aes.BlockSize + sha256.Size
	fernetKeySize = 32
)

var errFernet = errors.New("Failed to decrypt the vault file with this key.")

// fernet encrypts and decrypts vault payloads using a single key.
type fernet struct {
	signing []byte
	block   cipher.Block
}

// fernetKey generates a 32-byte random key encoded in URL-safe base64.
func fernetKey() []byte {
	raw := make([]byte, fernetKeySize)
	rand.Read(raw)
	return []byte(base64.URLEncoding.EncodeToString(raw))
}

// newFernet constructs a fernet cipher from a URL-safe base64 key.
func newFernet(key []byte) (*fernet, error) {
	raw, err := base64.URLEncoding.DecodeString(string(key))
	if err != nil || len(raw) != fernetKeySize {
		return nil, errors.New("Invalid vault key: expected 32 bytes encoded in URL-safe base64.")
	}
	block, err := aes.NewCipher(raw[16:])
	if err != nil {
		return nil, err
	}
	return &fernet{signing: raw[:16:16], block: block}, nil
}

// encrypt seals data into a Fernet token with the current timestamp and a random IV.
func (f *fernet) encrypt(data []byte) []byte {
	iv := make([]byte, aes.BlockSize)
	rand.Read(iv)
	pad := aes.BlockSize - len(data)%aes.BlockSize
	msg := make([]byte, fernetHeader+len(data)+pad, fernetHeader+len(data)+pad+sha256.Size)
	msg[0] = fernetVersion
	binary.BigEndian.PutUint64(msg[1:9], uint64(time.Now().Unix()))
	copy(msg[9:fernetHeader], iv)
	body := msg[fernetHeader:]
	copy(body, data)
	for i := len(data); i < len(body); i++ {
		body[i] = byte(pad)
	}
	cipher.NewCBCEncrypter(f.block, iv).CryptBlocks(body, body)
	mac := hmac.New(sha256.New, f.signing)
	mac.Write(msg)
	return []byte(base64.URLEncoding.EncodeToString(mac.Sum(msg)))
}

// decrypt verifies and decrypts a Fernet token regardless of timestamp age.
func (f *fernet) decrypt(token []byte) ([]byte, error) {
	msg, err := base64.URLEncoding.DecodeString(string(token))
	n := len(msg)
	if err != nil || n < fernetMinimum || msg[0] != fernetVersion || (n-fernetHeader-sha256.Size)%aes.BlockSize != 0 {
		return nil, errFernet
	}
	mac := hmac.New(sha256.New, f.signing)
	mac.Write(msg[:n-sha256.Size])
	if !hmac.Equal(mac.Sum(nil), msg[n-sha256.Size:]) {
		return nil, errFernet
	}
	body := msg[fernetHeader : n-sha256.Size]
	cipher.NewCBCDecrypter(f.block, msg[9:fernetHeader]).CryptBlocks(body, body)
	pad := int(body[len(body)-1])
	if pad == 0 || pad > aes.BlockSize {
		return nil, errFernet
	}
	for _, b := range body[len(body)-pad:] {
		if int(b) != pad {
			return nil, errFernet
		}
	}
	return body[:len(body)-pad], nil
}
