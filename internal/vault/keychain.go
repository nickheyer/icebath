package vault

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// keyRef locates a vault encryption key in the OS keychain (stored in vault.keyref).
type keyRef struct {
	Storage string `json:"storage"`
	Service string `json:"service"`
	Account string `json:"account"`
	// Vault directory this entry belongs to, preventing copied vaults from deleting the original key.
	Dir string `json:"vault_dir"`
}

// newRef creates a keyRef with a random account identifier for dir.
func newRef(dir string) *keyRef {
	return &keyRef{Storage: "keychain", Service: keychainService, Account: "vault-" + strings.ReplaceAll(uuid.NewString(), "-", ""),
		Dir: fsx.Resolved(dir)}
}

// owned reports whether this keyRef was created for dir.
func (r *keyRef) owned(dir string) bool {
	return r.Dir == fsx.Resolved(dir)
}

func (r *keyRef) service() string {
	if r.Service == "" {
		return keychainService
	}
	return r.Service
}

// readRef loads the keyRef at path, returning nil if missing or *Error if malformed.
func readRef(path string) (*keyRef, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var ref keyRef
	if err == nil {
		err = json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &ref)
	}
	if err != nil {
		return nil, &Error{fmt.Sprintf("Cannot read %s: %v. Check Key in /vault for the expected key location.", filepath.Base(path), err)}
	}
	if ref.Storage != "keychain" || ref.Account == "" {
		return nil, &Error{filepath.Base(path) + " does not point to a keychain entry. Key in /vault shows the expected key location."}
	}
	return &ref, nil
}

// writeRef atomically writes ref to path.
func writeRef(path string, ref *keyRef) error {
	data, err := json.MarshalIndent(ref, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(path, data, 0o600)
}

// saveNewRef writes ref to path and deletes the keychain entry if saving fails.
func saveNewRef(path string, ref *keyRef) error {
	err := writeRef(path, ref)
	if err == nil {
		return nil
	}
	if saved, rerr := readRef(path); rerr == nil && saved != nil && saved.Account == ref.Account {
		return err
	}
	deleteKey(ref)
	return err
}

// loadKey retrieves the key for ref, returning nil if missing or *KeychainUnavailable on keychain error.
func loadKey(ref *keyRef) ([]byte, error) {
	k, err := osKeyring()
	if err != nil {
		return nil, err
	}
	value, ok, err := k.get(ref.service(), ref.Account)
	if err != nil {
		return nil, &KeychainUnavailable{Msg: refused("The system keychain did not respond.", err)}
	}
	if !ok || value == "" {
		return nil, nil
	}
	return []byte(value), nil
}

// storeKey writes key to the OS keychain and verifies it by reading it back.
func storeKey(ref *keyRef, key []byte) error {
	k, err := osKeyring()
	if err != nil {
		return err
	}
	if err := k.set(ref.service(), ref.Account, string(key)); err != nil {
		return &KeychainUnavailable{Msg: refused("The system keychain rejected the key.", err)}
	}
	back, _, err := k.get(ref.service(), ref.Account)
	if err != nil {
		return &KeychainUnavailable{Msg: refused("The system keychain rejected the key.", err)}
	}
	if back != string(key) {
		return &KeychainUnavailable{Msg: "The system keychain returned a different key than the stored key."}
	}
	return nil
}

// deleteKey removes the keychain entry for ref and returns true once absent.
func deleteKey(ref *keyRef) bool {
	k, err := osKeyring()
	if err != nil {
		return false
	}
	_ = k.remove(ref.service(), ref.Account)
	_, ok, err := k.get(ref.service(), ref.Account)
	return err == nil && !ok
}

// removeFile deletes path, ignoring missing files.
func removeFile(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
