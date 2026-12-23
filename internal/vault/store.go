package vault

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Kinds lists supported vault item types.
var Kinds = []string{"login", "payment", "address"}

// IdentifierTypes lists supported login identifier types.
var IdentifierTypes = []string{"email", "phone", "username"}

// PaymentFields and AddressFields map ordered field keys to WHATWG autocomplete tokens.
var (
	PaymentFields = [][2]string{{"card_number", "cc-number"}, {"cardholder_name", "cc-name"}, {"exp_month", "cc-exp-month"}, {"exp_year", "cc-exp-year"},
		{"cvc", "cc-csc"}, {"billing_postal_code", "postal-code"}}
	AddressFields = [][2]string{{"address_line1", "address-line1"}, {"address_line2", "address-line2"}, {"city", "address-level2"},
		{"state", "address-level1"}, {"postal_code", "postal-code"}, {"country", "country-name"}}
)

// FieldName returns a human-readable label for a field key.
func FieldName(key string) string {
	switch key {
	case "identifier_type":
		return "kind of sign-in"
	case "identifier":
		return "email, phone number or username"
	case "otp_secret":
		return "authenticator key"
	case "card_number":
		return "card number"
	case "cardholder_name":
		return "name on the card"
	case "exp_month":
		return "expiry month"
	case "exp_year":
		return "expiry year"
	case "cvc":
		return "security code"
	case "billing_postal_code":
		return "billing postal code"
	case "address_line1":
		return "first address line"
	case "address_line2":
		return "second address line"
	case "postal_code":
		return "postal code"
	}
	return strings.ReplaceAll(key, "_", " ")
}

// Required fields by item kind.
var required = sync.OnceValue(func() map[string][]string {
	return map[string][]string{"payment": {"card_number", "exp_month", "exp_year", "cvc"}, "address": {"address_line1", "city", "postal_code", "country"}}
})

// Error is a user-safe vault error that never exposes secret values.
type Error struct{ Msg string }

func (e *Error) Error() string { return e.Msg }

// Item contains metadata for a vault entry without its secret fields.
type Item struct {
	ID, Kind, Label, Origin, Created string
	IdentifierType, Identifier       string
	// True when the login entry includes an authenticator key.
	OTP bool
	// Additional origins where this item may be filled.
	Origins []string
}

// On-disk representation of a vault item.
type record struct {
	ID             string            `json:"id"`
	Kind           string            `json:"kind"`
	Label          string            `json:"label"`
	Origin         *string           `json:"origin"`
	Created        string            `json:"created_at"`
	IdentifierType *string           `json:"identifier_type"`
	Identifier     *string           `json:"identifier"`
	Secret         map[string]string `json:"secret"`
}

func (r record) item() Item {
	item := Item{ID: r.ID, Kind: r.Kind, Label: r.Label, Created: r.Created, OTP: r.Secret["otp_secret"] != ""}
	if r.Origin != nil {
		item.Origin = *r.Origin
	}
	if r.Identifier != nil && *r.Identifier != "" {
		item.Identifier = *r.Identifier
		if r.IdentifierType != nil {
			item.IdentifierType = *r.IdentifierType
		}
	}
	return item
}

// Serializes in-process vault read-modify-write operations, while file locks guard across processes.
var stores sync.Mutex

// Cached vault items paired with file version stamps (vault, key file, and keyref).
type sight struct {
	files [3]string
	items []Item
}

// Maximum number of vault item listings cached in memory.
const sightsKept = 16

// In-memory metadata cache keyed by vault directory, invalidated when backing files change. The map is made on the first write.
var sightings struct {
	mu   sync.Mutex
	held map[string]sight
}

// unsighted invalidates the cached item listing for dir.
func unsighted(dir string) {
	sightings.mu.Lock()
	defer sightings.mu.Unlock()
	delete(sightings.held, dir)
}

// copied returns a deep copy of items so callers can mutate slices safely.
func copied(items []Item) []Item {
	out := slices.Clone(items)
	for i := range out {
		out[i].Origins = slices.Clone(out[i].Origins)
	}
	return out
}

// Store manages one profile's encrypted vault (vault.json.enc) and key reference.
type Store struct {
	dir string
	// Target key storage ("file" or "keychain") when generating a new key.
	storage string
	// Optional callback invoked when a new key is created.
	made func(storage string)
}

// placed notifies the callback where a new key was stored.
func (s *Store) placed(storage string) {
	if s.made != nil {
		s.made(storage)
	}
}

func (s *Store) vaultPath() string { return filepath.Join(s.dir, "vault.json.enc") }
func (s *Store) keyPath() string   { return filepath.Join(s.dir, "vault.key") }
func (s *Store) refPath() string   { return filepath.Join(s.dir, "vault.keyref") }

func (s *Store) ensureDir() error {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	return os.Chmod(s.dir, 0o700)
}

// locked acquires both the process mutex and file lock before running work.
func (s *Store) locked(work func() error) error {
	stores.Lock()
	defer stores.Unlock()
	if err := s.ensureDir(); err != nil {
		return err
	}
	release, err := fsx.Lock(context.Background(), filepath.Join(s.dir, ".vault.lock"), -1)
	if err != nil {
		return err
	}
	defer release()
	return work()
}

func (s *Store) sealed() bool {
	info, err := os.Stat(s.vaultPath())
	return err == nil && info.Size() > 0
}

func readKey(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	return bytes.TrimSpace(data), err
}

// key loads the vault encryption key from vault.key or vault.keyref, or creates a new key for an empty vault.
func (s *Store) key() ([]byte, error) {
	if err := s.ensureDir(); err != nil {
		return nil, err
	}
	if fsx.Exists(s.keyPath()) {
		_ = os.Chmod(s.keyPath(), 0o600)
		return readKey(s.keyPath())
	}
	ref, err := readRef(s.refPath())
	if err != nil {
		return nil, err
	}
	var why string
	if ref != nil {
		adopted, err := s.adopt(ref)
		var key []byte
		if err == nil {
			key, err = loadKey(adopted)
		}
		var unavailable *KeychainUnavailable
		switch {
		case errors.As(err, &unavailable):
			why = "Cannot reach the system keychain. " + strs.Full(unavailable.Msg)
		case err != nil:
			return nil, err
		case len(key) > 0:
			return key, nil
		default:
			why = fmt.Sprintf("Keychain entry %q for %q is missing.", ref.service(), ref.Account)
		}
	} else {
		why = "The file " + filepath.Base(s.keyPath()) + " is missing."
	}
	if s.sealed() {
		return nil, &Error{s.missingKey(why)}
	}
	return s.newKey()
}

func (s *Store) missingKey(why string) string {
	return fmt.Sprintf("Vault key not found. %s The vault file vault.json.enc in %s is untouched.\n", why, s.dir) +
		"If this profile came from another computer, send /vault key move file there, and copy vault.key next to " +
		"vault.json.enc here. If the keychain entry was deleted, restore it from a keychain backup (/vault key says the expected location). " +
		"To start over, delete vault.json.enc (this deletes all saved items)."
}

func (s *Store) conflictingKey() string {
	return s.keyPath() + " cannot decrypt vault.json.enc, so no changes were made. If the key is in the " +
		"keychain, move vault.key out of this folder and check where the key is with /vault key."
}

// newKey generates a vault key in the keychain (if configured and available) or in a 0600 file.
func (s *Store) newKey() ([]byte, error) {
	key := fernetKey()
	if s.storage == "keychain" {
		ref := newRef(s.dir)
		if err := storeKey(ref, key); err != nil {
			log.Warn().Msgf("vault.key_storage is keychain, but %s, so storing key in %s instead", err, s.keyPath())
		} else {
			if err := saveNewRef(s.refPath(), ref); err != nil {
				return nil, err
			}
			s.placed("keychain")
			return key, nil
		}
	}
	if err := removeFile(s.refPath()); err != nil {
		return nil, err
	}
	if err := fsx.Write(s.keyPath(), key, 0o600); err != nil {
		return nil, err
	}
	s.placed("file")
	return key, nil
}

// adopt creates a dedicated keychain entry for a copied or moved vault without deleting the original entry.
func (s *Store) adopt(ref *keyRef) (*keyRef, error) {
	if ref.owned(s.dir) {
		return ref, nil
	}
	key, err := loadKey(ref)
	if err != nil {
		return nil, err
	}
	if !s.opens(key) {
		return ref, nil
	}
	mine := newRef(s.dir)
	err = storeKey(mine, key)
	if err == nil {
		err = writeRef(s.refPath(), mine)
	}
	if err == nil {
		return mine, nil
	}
	if saved, rerr := readRef(s.refPath()); rerr == nil && saved != nil && saved.Account == mine.Account {
		return mine, nil
	}
	deleteKey(mine)
	log.Warn().Err(err).Msgf("failed to create dedicated keychain entry for copied vault in %s", s.dir)
	return ref, nil
}

// opens reports whether key can decrypt the vault (always returns true when the vault is empty).
func (s *Store) opens(key []byte) bool {
	if len(key) == 0 {
		return false
	}
	if !s.sealed() {
		return true
	}
	f, err := newFernet(key)
	if err != nil {
		return false
	}
	blob, err := os.ReadFile(s.vaultPath())
	if err != nil {
		return false
	}
	_, err = f.decrypt(blob)
	return err == nil
}

// Location describes where a vault key is stored without exposing the key material.
type Location struct {
	// "file", "keychain", or "none" before the first item is saved.
	Storage                string
	Path, Service, Account string
	// Keychain account left behind if a move to file could not delete it.
	Left string
}

func (s *Store) Location() (Location, error) {
	ref, err := readRef(s.refPath())
	if err != nil {
		return Location{}, err
	}
	if fsx.Exists(s.keyPath()) {
		where := Location{Storage: "file", Path: s.keyPath()}
		if ref != nil {
			where.Left = ref.Account
		}
		return where, nil
	}
	if ref != nil {
		return Location{Storage: "keychain", Service: ref.service(), Account: ref.Account}, nil
	}
	return Location{Storage: "none", Path: s.keyPath()}, nil
}

// Migrate moves the vault key between file and keychain storage, verifying decryption before removing the old copy.
func (s *Store) Migrate(target string) error {
	if target != "file" && target != "keychain" {
		return &Error{"Vault key storage must be keychain or file, not “" + target + "”."}
	}
	return s.locked(func() error {
		defer unsighted(s.dir)
		if target == "keychain" {
			return s.toKeychain()
		}
		return s.toFile()
	})
}

func (s *Store) toKeychain() error {
	existing, err := readRef(s.refPath())
	if err != nil {
		return err
	}
	if !fsx.Exists(s.keyPath()) {
		if existing != nil {
			adopted, err := s.adopt(existing)
			var key []byte
			if err == nil {
				key, err = loadKey(adopted)
			}
			var unavailable *KeychainUnavailable
			if errors.As(err, &unavailable) {
				return &Error{"Cannot read the vault key from the system keychain. " + strs.Full(unavailable.Msg)}
			}
			if err != nil {
				return err
			}
			if !s.opens(key) {
				return &Error{s.missingKey(fmt.Sprintf("Keychain entry %q cannot decrypt the vault.", existing.Account))}
			}
			return nil
		}
		if s.sealed() {
			return &Error{s.missingKey("The file " + filepath.Base(s.keyPath()) + " is missing.")}
		}
		if _, err := osKeyring(); err != nil {
			return &Error{"Cannot access the system keychain. " + strs.Full(err.Error())}
		}
		return nil
	}
	key, err := readKey(s.keyPath())
	if err != nil {
		return err
	}
	if !s.opens(key) {
		return &Error{s.conflictingKey()}
	}
	ref, fresh := existing, existing == nil || !existing.owned(s.dir)
	if fresh {
		ref = newRef(s.dir)
	}
	err = storeKey(ref, key)
	if err == nil {
		var back []byte
		if back, err = loadKey(ref); err == nil && !s.opens(back) {
			err = &KeychainUnavailable{Msg: "Key read back from the keychain cannot decrypt the vault."}
		}
	}
	if err != nil {
		if fresh {
			deleteKey(ref)
		}
		return &Error{fmt.Sprintf("Failed to move the vault key to the keychain, keeping it in %s. %s", s.keyPath(), strs.Full(err.Error()))}
	}
	if fresh {
		if err := saveNewRef(s.refPath(), ref); err != nil {
			return &Error{fmt.Sprintf("Failed to save %s, keeping the key in %s. %s", filepath.Base(s.refPath()), s.keyPath(), strs.Full(err.Error()))}
		}
	}
	return removeFile(s.keyPath())
}

func (s *Store) toFile() error {
	ref, err := readRef(s.refPath())
	if err != nil {
		return err
	}
	if fsx.Exists(s.keyPath()) {
		if ref == nil {
			return nil
		}
		key, err := readKey(s.keyPath())
		if err != nil {
			return err
		}
		if !s.opens(key) {
			return &Error{s.conflictingKey()}
		}
		return s.release(ref)
	}
	if ref == nil {
		if s.sealed() {
			return &Error{s.missingKey("The file " + filepath.Base(s.keyPath()) + " is missing.")}
		}
		return nil
	}
	key, err := loadKey(ref)
	if err != nil {
		return &Error{"Cannot read the vault key from the system keychain. " + strs.Full(err.Error())}
	}
	if len(key) == 0 || !s.opens(key) {
		return &Error{s.missingKey(fmt.Sprintf("Keychain entry %q does not match this vault.", ref.Account))}
	}
	if err := fsx.Write(s.keyPath(), key, 0o600); err != nil {
		return err
	}
	if back, err := readKey(s.keyPath()); err != nil || !bytes.Equal(back, key) {
		removeFile(s.keyPath())
		return &Error{fmt.Sprintf("Failed to write %s, keeping the key in the keychain.", s.keyPath())}
	}
	return s.release(ref)
}

// release deletes the keychain entry and keyref file after moving the key to a file.
func (s *Store) release(ref *keyRef) error {
	if ref.owned(s.dir) && !deleteKey(ref) {
		return nil
	}
	return removeFile(s.refPath())
}

func (s *Store) fernet() (*fernet, error) {
	key, err := s.key()
	if err != nil {
		return nil, err
	}
	return newFernet(key)
}

// read decrypts and parses all vault records.
func (s *Store) read() ([]record, error) {
	blob, err := os.ReadFile(s.vaultPath())
	if errors.Is(err, fs.ErrNotExist) || (err == nil && len(blob) == 0) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	f, err := s.fernet()
	if err != nil {
		return nil, err
	}
	data, err := f.decrypt(blob)
	if err != nil {
		return nil, &Error{"Cannot open the vault file: wrong key or corrupted file."}
	}
	var doc struct {
		Items []record `json:"items"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, &Error{"Vault file is corrupted and cannot be parsed."}
	}
	return doc.Items, nil
}

func (s *Store) write(records []record) error {
	if records == nil {
		records = []record{}
	}
	data, err := json.Marshal(map[string]any{"version": 1, "items": records})
	if err != nil {
		return err
	}
	f, err := s.fernet()
	if err != nil {
		return err
	}
	defer unsighted(s.dir)
	return fsx.Write(s.vaultPath(), f.encrypt(data), 0o600)
}

// stamps returns version stamps for the vault files and whether all files have settled.
func (s *Store) stamps() ([3]string, bool) {
	var files [3]string
	all := true
	for i, path := range []string{s.vaultPath(), s.keyPath(), s.refPath()} {
		version, settled := fsx.Settled(path)
		files[i], all = version, all && settled
	}
	return files, all
}

// seen returns cached items without locking if all backing files are settled and unchanged.
func (s *Store) seen() ([]Item, bool) {
	files, settled := s.stamps()
	if !settled {
		return nil, false
	}
	return s.kept(files)
}

// kept returns cached items matching the given file version stamps.
func (s *Store) kept(files [3]string) ([]Item, bool) {
	sightings.mu.Lock()
	defer sightings.mu.Unlock()
	held, ok := sightings.held[s.dir]
	if !ok || held.files != files {
		return nil, false
	}
	return copied(held.items), true
}

// listed returns cached or freshly read items under the vault lock and updates the cache.
func (s *Store) listed() ([]Item, error) {
	before, settled := s.stamps()
	if settled {
		if items, ok := s.kept(before); ok {
			return items, nil
		}
	}
	records, err := s.read()
	if err != nil {
		return nil, err
	}
	items := itemsOf(records)
	// Cache under post-read stamps (key permissions or adoption may have updated them) if the vault file stayed unchanged.
	if files, after := s.stamps(); after && settled && files[0] == before[0] {
		sightings.mu.Lock()
		if len(sightings.held) >= sightsKept {
			clear(sightings.held)
		}
		if sightings.held == nil {
			sightings.held = map[string]sight{}
		}
		sightings.held[s.dir] = sight{files: files, items: copied(items)}
		sightings.mu.Unlock()
	}
	return items, nil
}

// build validates and constructs a vault record from item fields.
func build(kind, label, origin string, secret map[string]string) (record, error) {
	if !slices.Contains(Kinds, kind) {
		return record{}, &Error{fmt.Sprintf("Unsupported vault item kind %q (expected login, payment, or address).", kind)}
	}
	if label = strings.TrimSpace(label); label == "" {
		return record{}, &Error{"Item name is required."}
	}
	if origin = strings.TrimSpace(origin); origin == "" {
		return record{}, &Error{"Site address is required, such as https://github.com."}
	}
	normal, err := NormalizeOrigin(origin)
	if err != nil {
		return record{}, err
	}
	if !strings.HasPrefix(normal, "https://") && !strings.HasPrefix(normal, "http://") {
		return record{}, &Error{fmt.Sprintf("%q is not a website. A site address starts with https:// or http://, such as https://github.com.", origin)}
	}
	rec := record{Kind: kind, Label: label, Origin: &normal}
	if kind == "login" {
		idType := secret["identifier_type"]
		if !slices.Contains(IdentifierTypes, idType) {
			return record{}, &Error{"Unsupported identifier type “" + idType + "” (expected email, phone, or username)."}
		}
		identifier, password := strings.TrimSpace(secret["identifier"]), secret["password"]
		if identifier == "" || password == "" {
			return record{}, &Error{"Login items require an identifier and password."}
		}
		seed, err := NormalizeOTP(secret["otp_secret"])
		if err != nil {
			return record{}, err
		}
		rec.IdentifierType, rec.Identifier = &idType, &identifier
		rec.Secret = map[string]string{"password": password}
		if seed != "" {
			rec.Secret["otp_secret"] = seed
		}
		return rec, nil
	}
	fields := AddressFields
	if kind == "payment" {
		fields = PaymentFields
	}
	rec.Secret = map[string]string{}
	for _, f := range fields {
		if value := secret[f[0]]; strings.TrimSpace(value) != "" {
			rec.Secret[f[0]] = value
		}
	}
	var missing []string
	for _, f := range required()[kind] {
		if _, ok := rec.Secret[f]; !ok {
			missing = append(missing, FieldName(f))
		}
	}
	if len(missing) > 0 {
		return record{}, &Error{fmt.Sprintf("Missing required field: %s.", strs.And(missing))}
	}
	return rec, nil
}

// values flattens a record's metadata and secret fields into one map.
func (r record) values() map[string]string {
	out := map[string]string{}
	for key, value := range r.Secret {
		out[key] = value
	}
	if r.IdentifierType != nil {
		out["identifier_type"] = *r.IdentifierType
	}
	if r.Identifier != nil {
		out["identifier"] = *r.Identifier
	}
	return out
}

// Add validates and stores a new vault item.
func (s *Store) Add(kind, label, origin string, secret map[string]string) (Item, error) {
	rec, err := build(kind, label, origin, secret)
	if err != nil {
		return Item{}, err
	}
	rec.ID = "vault_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	rec.Created = time.Now().UTC().Format("2006-01-02T15:04:05.000000+00:00")
	err = s.locked(func() error {
		records, err := s.read()
		if err != nil {
			return err
		}
		return s.write(append(records, rec))
	})
	if err != nil {
		return Item{}, err
	}
	return rec.item(), nil
}

// Change updates a single field on an existing item and re-validates the record.
func (s *Store) Change(id, field, value string) (Item, error) {
	var changed record
	err := s.locked(func() error {
		records, err := s.read()
		if err != nil {
			return err
		}
		at := slices.IndexFunc(records, func(rec record) bool { return rec.ID == id })
		if at < 0 {
			return &Error{fmt.Sprintf("No vault item found with handle %q.", id)}
		}
		was := records[at]
		label, origin, values := was.Label, "", was.values()
		if was.Origin != nil {
			origin = *was.Origin
		}
		switch {
		case field == "label":
			label = value
		case field == "origin":
			origin = value
		case slices.ContainsFunc(KindFields(was.Kind), func(f Field) bool { return f.Key == field }):
			values[field] = value
		default:
			return &Error{fmt.Sprintf("Field %q does not exist on %s items.", field, KindOf(was.Kind).Noun)}
		}
		changed, err = build(was.Kind, label, origin, values)
		if err != nil {
			return err
		}
		changed.ID, changed.Created = was.ID, was.Created
		records[at] = changed
		return s.write(records)
	})
	if err != nil {
		return Item{}, err
	}
	return changed.item(), nil
}

// Shown describes a field's display state, hiding secret values behind Set.
type Shown struct {
	Field
	Value string
	Set   bool
}

// Fields returns the metadata and non-secret values for item id.
func (s *Store) Fields(id string) ([]Shown, error) {
	var out []Shown
	err := s.locked(func() error {
		records, err := s.read()
		if err != nil {
			return err
		}
		at := slices.IndexFunc(records, func(rec record) bool { return rec.ID == id })
		if at < 0 {
			return &Error{fmt.Sprintf("No vault item found with handle %q.", id)}
		}
		values := records[at].values()
		for _, field := range KindFields(records[at].Kind) {
			shown := Shown{Field: field, Set: values[field.Key] != ""}
			if !field.Secret {
				shown.Value = values[field.Key]
			}
			out = append(out, shown)
		}
		return nil
	})
	return out, err
}

// Items returns metadata for all vault items, using the file-version cache when unchanged.
func (s *Store) Items() ([]Item, error) {
	if items, ok := s.seen(); ok {
		return items, nil
	}
	var out []Item
	err := s.locked(func() error {
		var err error
		out, err = s.listed()
		return err
	})
	return out, err
}

// Remove deletes item id, returning false if it did not exist.
func (s *Store) Remove(id string) (bool, error) {
	removed := false
	err := s.locked(func() error {
		records, err := s.read()
		if err != nil {
			return err
		}
		kept := slices.DeleteFunc(slices.Clone(records), func(rec record) bool { return rec.ID == id })
		if len(kept) == len(records) {
			return nil
		}
		removed = true
		return s.write(kept)
	})
	return removed, err
}

// Item returns metadata for item id, or nil if not found.
func (s *Store) Item(id string) (*Item, error) {
	items, err := s.Items()
	if err != nil {
		return nil, err
	}
	for i := range items {
		if items[i].ID == id {
			return &items[i], nil
		}
	}
	return nil, nil
}

// Secret returns the decrypted secret map for item id (for server-side autofill only).
func (s *Store) Secret(id string) (map[string]string, error) {
	records, err := s.snapshot()
	if err != nil {
		return nil, err
	}
	return secretOf(records, id)
}

// snapshot reads and decrypts every record under the vault lock.
func (s *Store) snapshot() ([]record, error) {
	var records []record
	err := s.locked(func() error {
		var err error
		records, err = s.read()
		return err
	})
	return records, err
}

// itemsOf returns the metadata of records in vault order.
func itemsOf(records []record) []Item {
	var items []Item
	for _, rec := range records {
		items = append(items, rec.item())
	}
	return items
}

// secretOf returns a copy of the secret fields of record id, so the caller may clear it.
func secretOf(records []record, id string) (map[string]string, error) {
	for _, rec := range records {
		if rec.ID == id {
			found := make(map[string]string, len(rec.Secret))
			maps.Copy(found, rec.Secret)
			return found, nil
		}
	}
	return nil, &Error{fmt.Sprintf("No vault item found with handle %q. Use browser_vault action=list to see available handles.", id)}
}
