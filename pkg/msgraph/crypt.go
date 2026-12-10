package msgraph

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"math/big"
	"strings"
	"time"
)

// KeyBits is the RSA key size for Graph rich-notification certificates (2048-4096 bits).
const KeyBits = 3072

// certificateLife is the self-signed certificate lifetime.
const certificateLife = 2 * 365 * 24 * time.Hour

// Certificate stores an RSA key pair used by Microsoft Graph to encrypt rich notification resource data.
type Certificate struct {
	// ID is the subscription certificate identifier (at most 128 characters).
	ID string `json:"id"`
	// DER-encoded X.509 certificate and PKCS #8 private key.
	Cert []byte    `json:"certificate"`
	Key  []byte    `json:"key"`
	Made time.Time `json:"made"`
}

// NewCertificate generates a self-signed RSA certificate with the given id.
func NewCertificate(id string, now time.Time) (Certificate, error) {
	key, err := rsa.GenerateKey(rand.Reader, KeyBits)
	if err != nil {
		return Certificate{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return Certificate{}, err
	}
	template := &x509.Certificate{SerialNumber: serial, Subject: pkix.Name{CommonName: "icebath " + id},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(certificateLife), KeyUsage: x509.KeyUsageKeyEncipherment}
	cert, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return Certificate{}, err
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return Certificate{}, err
	}
	return Certificate{ID: id, Cert: cert, Key: private, Made: now.UTC()}, nil
}

// Encoded returns the base64-encoded DER certificate.
func (c Certificate) Encoded() string {
	return base64.StdEncoding.EncodeToString(c.Cert)
}

// Thumbprint returns the uppercase hexadecimal SHA-1 digest of the certificate.
func (c Certificate) Thumbprint() string {
	sum := sha1.Sum(c.Cert)
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// Private parses and returns the RSA private key.
func (c Certificate) Private() (*rsa.PrivateKey, error) {
	parsed, err := x509.ParsePKCS8PrivateKey(c.Key)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("certificate key is not an RSA key")
	}
	return key, nil
}

// Errors returned when encrypted resource data cannot be decoded, verified, or decrypted.
var (
	ErrUnreadable = errors.New("resource data is not valid base64")
	ErrSignature  = errors.New("resource data signature mismatch")
	ErrDecrypt    = errors.New("failed to decrypt resource data with certificate key")
)

// Decrypt verifies and decrypts rich notification Content using key (RSA-OAEP SHA-1 key unwrap, HMAC-SHA256 verification, then AES-CBC
// with PKCS #7 padding).
func Decrypt(content Content, key *rsa.PrivateKey) ([]byte, error) {
	data, err := base64.StdEncoding.DecodeString(content.Data)
	if err != nil {
		return nil, ErrUnreadable
	}
	signature, err := base64.StdEncoding.DecodeString(content.Signature)
	if err != nil {
		return nil, ErrUnreadable
	}
	wrapped, err := base64.StdEncoding.DecodeString(content.Key)
	if err != nil {
		return nil, ErrUnreadable
	}
	symmetric, err := rsa.DecryptOAEP(sha1.New(), nil, key, wrapped, nil)
	if err != nil {
		return nil, ErrDecrypt
	}
	mac := hmac.New(sha256.New, symmetric)
	mac.Write(data)
	if !hmac.Equal(mac.Sum(nil), signature) {
		return nil, ErrSignature
	}
	block, err := aes.NewCipher(symmetric)
	if err != nil || len(data) == 0 || len(data)%aes.BlockSize != 0 {
		return nil, ErrDecrypt
	}
	plain := make([]byte, len(data))
	cipher.NewCBCDecrypter(block, symmetric[:aes.BlockSize]).CryptBlocks(plain, data)
	padding := int(plain[len(plain)-1])
	if padding == 0 || padding > aes.BlockSize || padding > len(plain) {
		return nil, ErrDecrypt
	}
	for _, b := range plain[len(plain)-padding:] {
		if int(b) != padding {
			return nil, ErrDecrypt
		}
	}
	return plain[:len(plain)-padding], nil
}
