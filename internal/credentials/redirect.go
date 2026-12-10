package credentials

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Certificate and private key filenames for HTTPS localhost redirects.
const (
	certFile = "cert.pem"
	keyFile  = "key.pem"
)

// Self-signed redirect certificate lifetime (397-day browser limit) and renewal margin.
const (
	certLife  = 397 * 24 * time.Hour
	certSpare = 7 * 24 * time.Hour
)

// ListenOn starts a local callback listener at redirect (HTTP or HTTPS with a self-signed cert in certs).
// Returns an AuthError with code busy if the port is already in use.
func ListenOn(redirect, name, busy, certs string) (*Callback, error) {
	address, err := url.Parse(strings.TrimSpace(redirect))
	if err != nil {
		return nil, &AuthError{Code: "redirect_invalid", Message: fmt.Sprintf("Cannot parse redirect address %s. Use "+
			"http://127.0.0.1:PORT/PATH.", redirect), Err: err}
	}
	host := address.Hostname()
	port, err := strconv.Atoi(address.Port())
	switch {
	case address.Scheme != "http" && address.Scheme != "https":
		return nil, &AuthError{Code: "redirect_invalid", Message: fmt.Sprintf("Redirect address %s must start with http:// or https://.", redirect)}
	case !loopback(host):
		return nil, &AuthError{Code: "redirect_invalid", Message: fmt.Sprintf("Redirect address %s must point to this computer, such as "+
			"127.0.0.1, so the browser returns to icebath.", redirect)}
	case err != nil || port <= 0:
		return nil, &AuthError{Code: "redirect_invalid", Message: fmt.Sprintf("Redirect address %s must include a port, such as "+
			"http://127.0.0.1:43827/callback.", redirect)}
	}
	path := address.EscapedPath()
	if path == "" {
		path = "/"
	}
	var secure *tls.Config
	if address.Scheme == "https" {
		certificate, err := Certificate(certs)
		if err != nil {
			return nil, &AuthError{Code: "redirect_certificate", Message: "Failed to create TLS certificate for HTTPS redirect: " +
				strings.TrimSuffix(err.Error(), ".") + ".", Err: err}
		}
		secure = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12}
	}
	listening := host
	if listening == "localhost" {
		listening = "127.0.0.1"
	}
	c, err := listen(listening, port, path, name, busy, secure)
	if err != nil {
		return nil, err
	}
	c.Redirect = strings.TrimSpace(redirect)
	return c, nil
}

// loopback reports whether host resolves to localhost or a loopback IP.
func loopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Deliver parses a manually pasted callback URL or query string and completes the pending sign-in.
func (c *Callback) Deliver(pasted string) error {
	query := strings.TrimSpace(pasted)
	if _, after, found := strings.Cut(query, "?"); found {
		query = after
	}
	query, _, _ = strings.Cut(query, "#")
	values, err := url.ParseQuery(query)
	if err != nil || values.Get("code") == "" && values.Get("error") == "" {
		return errors.New("The pasted URL does not contain a code or error parameter. Copy the full URL from the browser's address bar, even if the page " +
			"did not load.")
	}
	delivered := false
	c.once.Do(func() {
		c.answer <- values
		delivered = true
	})
	if !delivered {
		return errors.New("This sign-in has already completed.")
	}
	return nil
}

// Certificate loads a valid loopback TLS certificate from dir or generates and stores a new one with 0600 key permissions.
func Certificate(dir string) (tls.Certificate, error) {
	certPath, keyPath := filepath.Join(dir, certFile), filepath.Join(dir, keyFile)
	if kept, err := tls.LoadX509KeyPair(certPath, keyPath); err == nil && kept.Leaf != nil && time.Until(kept.Leaf.NotAfter) > certSpare {
		return kept, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return tls.Certificate{}, err
	}
	now := time.Now().UTC()
	name := pkix.Name{CommonName: "127.0.0.1", Organization: []string{"icebath"}}
	template := &x509.Certificate{SerialNumber: serial, Subject: name, Issuer: name, NotBefore: now.Add(-5 * time.Minute), NotAfter: now.Add(certLife),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true,
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1"), net.IPv6loopback}, DNSNames: []string{"localhost"}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return tls.Certificate{}, err
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private})
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return tls.Certificate{}, err
	}
	if err := fsx.Write(keyPath, keyPEM, 0o600); err != nil {
		return tls.Certificate{}, err
	}
	if err := fsx.Write(certPath, certPEM, 0o644); err != nil {
		return tls.Certificate{}, err
	}
	return tls.X509KeyPair(certPEM, keyPEM)
}
