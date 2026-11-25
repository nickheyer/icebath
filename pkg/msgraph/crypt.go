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

// Bits of the key a certificate is made with: Graph takes RSA keys of 2048 to 4096 bits
const KeyBits = 3072

// How long a certificate made for resource data lasts; Graph never checks it, the app makes a new one well before
const certificateLife = 2 * 365 * 24 * time.Hour

// A certificate whose public key Graph encrypts the resource data of rich notifications with, and the private key that decrypts it
type Certificate struct {
	// What subscriptions name it by, 128 characters at most
	ID string `json:"id"`
	// The certificate and its private key, DER as X.509 and PKCS #8 write them
	Cert []byte    `json:"certificate"`
	Key  []byte    `json:"key"`
	Made time.Time `json:"made"`
}

// Makes a self-signed certificate of a new RSA key, named by the id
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

// The certificate as a subscription hands it to Graph: base64 of its DER, the public key alone
func (c Certificate) Encoded() string {
	return base64.StdEncoding.EncodeToString(c.Cert)
}

// The SHA-1 digest of the certificate in upper case hexadecimal, as Graph names it beside its id
func (c Certificate) Thumbprint() string {
	sum := sha1.Sum(c.Cert)
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// The private key of the certificate
func (c Certificate) Private() (*rsa.PrivateKey, error) {
	parsed, err := x509.ParsePKCS8PrivateKey(c.Key)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("the key of the certificate is not an RSA key")
	}
	return key, nil
}

// Why resource data could not be read: it does not say what it is, its signature does not match, or it does not decrypt
var (
	ErrUnreadable = errors.New("the resource data is not base64")
	ErrSignature  = errors.New("the resource data does not match its signature, so it was changed on its way")
	ErrDecrypt    = errors.New("the resource data does not decrypt with the key of its certificate")
)

// The resource data Graph encrypted, as JSON: its key decrypted with the private key (RSA-OAEP, SHA-1), its signature checked against the
// data (HMAC-SHA256 under that key) before anything is decrypted, then the data decrypted (AES-CBC, PKCS #7, the first 16 bytes of the key
// as the vector)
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
