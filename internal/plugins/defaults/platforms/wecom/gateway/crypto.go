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

// How WeCom pads what it encrypts: to a multiple of this many bytes, each byte of the padding its length
const padBlock = 32

// What WeCom's posts are signed and encrypted with
type seal struct {
	token string
	key   []byte
	// Who the posts are meant for, which each carries inside its encryption
	receiver string
}

// The seal of an app, from the token and the key the app is set to in WeCom
func newSeal(token, encodingKey, receiver string) (*seal, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encodingKey) + "=")
	if err != nil || len(key) != 32 {
		return nil, errors.New("The encoding key is not the 43 characters WeCom hands out.")
	}
	return &seal{token: token, key: key, receiver: receiver}, nil
}

// The signature of a post: the token, the time, a word used once and what is encrypted, sorted and hashed together
func (s *seal) signature(timestamp, nonce, encrypted string) string {
	parts := []string{s.token, timestamp, nonce, encrypted}
	sort.Strings(parts)
	sum := sha1.Sum([]byte(strings.Join(parts, "")))
	return hex.EncodeToString(sum[:])
}

// Checks the signature of a post and decrypts it
func (s *seal) open(signature, timestamp, nonce, encrypted string) ([]byte, error) {
	if subtle.ConstantTimeCompare([]byte(s.signature(timestamp, nonce, encrypted)), []byte(signature)) != 1 {
		return nil, errors.New("the signature is wrong")
	}
	raw, err := base64.StdEncoding.DecodeString(encrypted)
	if err != nil {
		return nil, errors.New("the post is not encrypted the way WeCom does")
	}
	plain, err := unpad(decrypt(s.key, raw))
	// What is encrypted starts with sixteen bytes of noise and the length of the message, and ends with who it is for
	if err != nil || len(plain) < 20 {
		return nil, errors.New("the post was encrypted with another key")
	}
	length := int(binary.BigEndian.Uint32(plain[16:20]))
	if length < 0 || 20+length > len(plain) {
		return nil, errors.New("the post was encrypted with another key")
	}
	if receiver := string(plain[20+length:]); s.receiver != "" && receiver != s.receiver {
		return nil, errors.New("the post is meant for another organisation")
	}
	return plain[20 : 20+length], nil
}

// Encrypts a message the way WeCom does, what open takes back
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

// Decrypts bytes with a key of WeCom's, whose first half is also where the chain starts; nil for bytes that are no whole blocks
func decrypt(key, sealed []byte) []byte {
	block, err := aes.NewCipher(key)
	if err != nil || len(sealed) == 0 || len(sealed)%aes.BlockSize != 0 {
		return nil
	}
	plain := make([]byte, len(sealed))
	cipher.NewCBCDecrypter(block, key[:aes.BlockSize]).CryptBlocks(plain, sealed)
	return plain
}

// Takes the padding off what was decrypted
func unpad(plain []byte) ([]byte, error) {
	if len(plain) == 0 {
		return nil, errors.New("nothing was decrypted")
	}
	padding := int(plain[len(plain)-1])
	if padding < 1 || padding > padBlock || padding > len(plain) {
		return nil, errors.New("the padding is wrong")
	}
	for _, b := range plain[len(plain)-padding:] {
		if int(b) != padding {
			return nil, errors.New("the padding is wrong")
		}
	}
	return plain[:len(plain)-padding], nil
}

// Decrypts a file a person sent the bot, with the key its message carried
func decryptFile(sealed []byte, encodedKey string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(encodedKey + strings.Repeat("=", (4-len(encodedKey)%4)%4))
	if err != nil || len(key) != 32 {
		return nil, errors.New("The key of the file is not one of WeCom's.")
	}
	plain, err := unpad(decrypt(key, sealed))
	if err != nil {
		return nil, errors.New("The file could not be decrypted.")
	}
	return plain, nil
}
