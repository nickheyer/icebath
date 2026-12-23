package gateway

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"sync"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// saltFile names the file under the icebath folder that keeps the key log digests are made with.
const saltFile = "log_hash_salt"

// errSalt reports a salt file that does not hold a full key.
var errSalt = errors.New("The log digest key file is damaged.")

// logSalt is the key identifiers are digested with before they are logged, read or made once per gateway.
type logSalt struct {
	once sync.Once
	key  []byte
}

// salt returns the install's log digest key, making it on first use. When the folder cannot keep one, a key random to this process
// still lets lines of one run correlate, and logging never fails.
func (g *Gateway) salt() []byte {
	g.logSalt.once.Do(func() {
		if g.config != nil {
			if key, err := readSalt(filepath.Join(g.config.Dir(), saltFile)); err == nil {
				g.logSalt.key = key
				return
			}
		}
		g.logSalt.key = make([]byte, sha256.Size)
		rand.Read(g.logSalt.key)
	})
	return g.logSalt.key
}

// readSalt reads the key at path, or makes it there. A new key is written to a private temporary file and linked into place, so of two
// processes making it at once the second reads the first one's key, and a crash never leaves a short key behind.
func readSalt(path string) ([]byte, error) {
	if key, err := os.ReadFile(path); err == nil || !errors.Is(err, fs.ErrNotExist) {
		if err == nil && len(key) != sha256.Size {
			return nil, errSalt
		}
		return key, err
	}
	key := make([]byte, sha256.Size)
	rand.Read(key)
	nonce := make([]byte, 8)
	rand.Read(nonce)
	temp := filepath.Join(filepath.Dir(path), "."+saltFile+"."+strconv.Itoa(os.Getpid())+"."+hex.EncodeToString(nonce))
	if err := fsx.Write(temp, key, 0o600); err != nil {
		return nil, err
	}
	defer os.Remove(temp)
	if err := os.Link(temp, path); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return readSalt(path)
		}
		// A file system without hard links gets the key by exclusive creation instead.
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			return readSalt(path)
		}
		if err != nil {
			return nil, err
		}
		_, err = file.Write(key)
		if closed := file.Close(); err == nil {
			err = closed
		}
		if err != nil {
			return nil, err
		}
	}
	return key, nil
}

// Hashed returns a short stable digest of an identifier such as a chat ID, phone number or address, for log lines: lines about one chat
// still correlate, but the log never carries the identifier itself. The digest is keyed per install, so a low-entropy identifier cannot be
// recovered from a shared log by hashing guesses.
func (l *Link) Hashed(value string) string {
	if value == "" {
		return "<none>"
	}
	var key []byte
	switch {
	case l.host != nil:
		key = l.host.salt()
	case l.Config != nil:
		// A detached link has no gateway to keep the key; it reads the install's key each time, which only setup flows do.
		key, _ = readSalt(filepath.Join(l.Config.Dir(), saltFile))
	}
	if key == nil {
		return "<hidden>"
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(value))
	return "h:" + hex.EncodeToString(mac.Sum(nil))[:10]
}
