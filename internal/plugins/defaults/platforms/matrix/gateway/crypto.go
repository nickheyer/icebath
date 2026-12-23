package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/dbutil"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/crypto"
	"maunium.net/go/mautrix/crypto/backup"
	"maunium.net/go/mautrix/crypto/ssss"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
	"maunium.net/go/mautrix/sqlstatestore"

	matrixconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/matrix/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Wait durations for Megolm room keys: short initial wait before requesting keys, then extended wait.
const (
	keyWait     = 3 * time.Second
	keyWaitLong = 22 * time.Second
)

// keys manages E2EE device keys, Olm/Megolm sessions, and key backups in SQLite.
type keys struct {
	owner  *account
	client *mautrix.Client
	mach   *crypto.OlmMachine
	state  *rooms
	log    *zerolog.Logger

	mu sync.Mutex
	// Unlocked Megolm key backup opener and version, nil when no valid recovery key is set.
	opener  *backup.MegolmBackupKey
	version id.KeyBackupVersion
}

// rooms wraps SQLStateStore and queries the homeserver when room encryption state is missing locally.
type rooms struct {
	*sqlstatestore.SQLStateStore
	client *mautrix.Client

	mu sync.Mutex
	// Rooms confirmed by the homeserver to have no encryption state event.
	plain map[id.RoomID]bool
}

// GetEncryptionEvent returns cached encryption state or fetches it from the homeserver.
func (r *rooms) GetEncryptionEvent(ctx context.Context, room id.RoomID) (*event.EncryptionEventContent, error) {
	known, err := r.SQLStateStore.GetEncryptionEvent(ctx, room)
	if err != nil || known != nil {
		return known, err
	}
	r.mu.Lock()
	plain := r.plain[room]
	r.mu.Unlock()
	if plain {
		return nil, nil
	}
	var told event.EncryptionEventContent
	switch err := r.client.StateEvent(ctx, room, event.StateEncryption, "", &told); {
	case errors.Is(err, mautrix.MNotFound):
	case err != nil:
		return nil, err
	case told.Algorithm != "":
		if err := r.SQLStateStore.SetEncryptionEvent(ctx, room, &told); err != nil {
			return nil, err
		}
		return &told, nil
	}
	r.mu.Lock()
	r.plain[room] = true
	r.mu.Unlock()
	return nil, nil
}

// IsEncrypted reports whether room uses Megolm encryption.
func (r *rooms) IsEncrypted(ctx context.Context, room id.RoomID) (bool, error) {
	known, err := r.GetEncryptionEvent(ctx, room)
	return known != nil && known.Algorithm == id.AlgorithmMegolmV1, err
}

// setup initializes the SQLite state and crypto stores, logs in if needed, and registers sync E2EE handlers.
func (a *account) setup(ctx context.Context, db *dbutil.Database, login *mautrix.ReqLogin) error {
	client := a.client
	k := &keys{owner: a, client: client, log: a.link.Log()}
	k.state = &rooms{SQLStateStore: sqlstatestore.NewSQLStateStore(db, dbutil.NoopLogger, false), client: client,
		plain: map[id.RoomID]bool{}}
	if err := k.state.Upgrade(ctx); err != nil {
		return fmt.Errorf("failed to initialize room state store: %w", err)
	}
	client.StateStore = k.state
	user := string(client.UserID)
	store := crypto.NewSQLCryptoStore(db, dbutil.NoopLogger, user, client.DeviceID, []byte(user+":icebath"))
	if err := store.DB.Upgrade(ctx); err != nil {
		return fmt.Errorf("failed to initialize crypto key store: %w", err)
	}
	// Persist the sync next_batch token alongside device keys, with the time each token was saved for bounded catch-up.
	stamps, err := newStamped(ctx, store, a.db)
	if err != nil {
		return fmt.Errorf("failed to initialize sync checkpoint store: %w", err)
	}
	a.stamps, client.Store = stamps, stamps
	known, err := store.FindDeviceID(ctx)
	if err != nil {
		return err
	}
	if login != nil {
		named := strings.TrimSpace(a.link.Config.GetString(matrixconfig.DeviceID))
		login.DeviceID, login.StoreCredentials = id.DeviceID(strs.Filled(named, string(known))), true
		if _, err := client.Login(ctx, login); err != nil {
			return err
		}
	}
	if client.DeviceID == "" || client.UserID == "" {
		return errors.New("homeserver did not return a device ID. Set Device in /settings matrix")
	}
	// Reset local device keys if the active login uses a different device ID while preserving historical Megolm inbound keys.
	if known != "" && known != client.DeviceID {
		if err := renew(ctx, store); err != nil {
			return fmt.Errorf("failed to clear stored keys for previous device %s: %w", known, err)
		}
		k.log.Warn().Stringer("was", known).Stringer("now", client.DeviceID).
			Msg("Stored encryption keys belonged to a different device: resetting local device keys")
	}
	store.DeviceID = client.DeviceID
	quiet := zerolog.Nop()
	k.mach = crypto.NewOlmMachine(client, &quiet, store, k.state)
	if err := k.mach.Load(ctx); err != nil {
		return fmt.Errorf("failed to load device encryption keys: %w", err)
	}
	if err := k.published(ctx); err != nil {
		return err
	}
	a.syncer.OnSync(k.mach.ProcessSyncResponse)
	a.syncer.OnEventType(event.StateMember, k.mach.HandleMemberEvent)
	a.syncer.OnEventType(event.StateHistoryVisibility, k.mach.HandleHistoryVisibility)
	a.syncer.OnEventType(event.EventEncrypted, k.encrypted)
	a.syncer.OnEvent(client.StateStoreSyncHandler)
	client.Crypto = k
	a.keys = k
	return nil
}

// renew clears device identity and outbound sessions while keeping inbound Megolm keys for old messages.
func renew(ctx context.Context, store *crypto.SQLCryptoStore) error {
	for _, table := range []string{"crypto_olm_session", "crypto_megolm_outbound_session", "crypto_account"} {
		if _, err := store.DB.Exec(ctx, "DELETE FROM "+table+" WHERE account_id=$1", store.AccountID); err != nil {
			return err
		}
	}
	store.Account = nil
	return nil
}

// published verifies local device keys against the homeserver or uploads new keys for a fresh device.
func (k *keys) published(ctx context.Context) error {
	asked := &mautrix.ReqQueryKeys{DeviceKeys: mautrix.DeviceKeysRequest{k.client.UserID: {k.client.DeviceID}}}
	found, err := k.client.QueryKeys(ctx, asked)
	if err != nil {
		return fmt.Errorf("failed to query device keys from homeserver: %w", err)
	}
	own := k.mach.OwnIdentity()
	shared := k.mach.GetAccount().Shared
	device, ok := found.DeviceKeys[k.client.UserID][k.client.DeviceID]
	switch {
	case !ok || len(device.Keys) == 0:
		if shared {
			return errors.New("homeserver no longer has keys for this device. Sign in again with a password to create a new device")
		}
		return k.mach.ShareKeys(ctx, -1)
	case !shared:
		return errors.New("access token device already has keys generated elsewhere. Use a token created solely for icebath or " +
			"sign in with a password")
	case own.SigningKey != device.Keys.GetEd25519(k.client.DeviceID):
		return errors.New("local device keys do not match the homeserver. Sign in again with a password " +
			"to create a new device")
	}
	return nil
}

// trust verifies this device and unlocks the key backup using RecoveryKey, or bootstraps cross-signing if absent.
func (k *keys) trust(ctx context.Context) {
	recovery := strings.TrimSpace(k.owner.link.Config.GetString(matrixconfig.RecoveryKey))
	if recovery == "" {
		k.establish(ctx)
		return
	}
	if err := k.mach.VerifyWithRecoveryKey(ctx, recovery); err != nil {
		k.log.Warn().Err(err).Msg("Failed to verify device with recovery key")
	}
	if err := k.unlock(ctx, recovery); err != nil {
		k.log.Warn().Err(err).Msg("Failed to unlock room key backup with recovery key")
	}
}

// establish generates and uploads cross-signing keys when no cross-signing keys exist on the account, saving the new recovery key to config.
func (k *keys) establish(ctx context.Context) {
	present, err := k.mach.GetOwnCrossSigningPublicKeys(ctx)
	if err != nil {
		k.log.Warn().Err(err).Msg("Failed to check existing cross-signing keys")
		return
	}
	if present != nil {
		return
	}
	// Do not overwrite existing SSSS secrets. Ask the user for their recovery key instead.
	link := k.owner.link
	switch _, err := k.mach.SSSS.GetDefaultKeyID(ctx); {
	case err == nil:
		link.Tell("This Matrix account already has a recovery key. Enter it under Recovery key in /settings matrix so other " +
			"Matrix clients trust this device.")
		return
	case !errors.Is(err, ssss.ErrNoDefaultKeyID):
		k.log.Warn().Err(err).Msg("Failed to check SSSS default key")
		return
	}
	var asked mautrix.UIACallback
	if password := link.Config.GetString(matrixconfig.Password); password != "" {
		asked = func(flows *mautrix.RespUserInteractive) any {
			return &mautrix.ReqUIAuthLogin{BaseAuthData: mautrix.BaseAuthData{Type: mautrix.AuthTypePassword, Session: flows.Session},
				User: string(k.client.UserID), Password: password}
		}
	}
	recovery, _, err := k.mach.GenerateAndUploadCrossSigningKeys(ctx, asked, "")
	if err != nil {
		k.log.Warn().Err(err).Msg("Failed to generate and upload cross-signing keys")
		return
	}
	if err := k.mach.SignOwnDevice(ctx, k.mach.OwnIdentity()); err != nil {
		k.log.Warn().Err(err).Msg("Failed to sign current device with cross-signing keys")
	} else if err := k.mach.SignOwnMasterKey(ctx); err != nil {
		k.log.Warn().Err(err).Msg("Failed to sign master cross-signing key")
	}
	if err := link.Config.Set(matrixconfig.RecoveryKey, recovery); err != nil {
		link.Tell("Generated cross-signing keys for the Matrix account, but failed to save the recovery key: " + recovery +
			". Store it safely and set Recovery key in /settings matrix.")
		return
	}
	link.Tell("Generated cross-signing keys and saved the recovery key in /settings matrix. Enter it in your other Matrix clients " +
		"to trust this device.")
}

// unlock decrypts and stores the Megolm key backup opener using recovery.
func (k *keys) unlock(ctx context.Context, recovery string) error {
	name, meta, err := k.mach.SSSS.GetDefaultKeyData(ctx)
	if err != nil {
		return err
	}
	key, err := meta.VerifyRecoveryKey(name, recovery)
	if err != nil && !errors.Is(err, ssss.ErrUnverifiableKey) {
		return err
	}
	secret, err := k.mach.SSSS.GetDecryptedAccountData(ctx, event.AccountDataMegolmBackupKey, key)
	if errors.Is(err, mautrix.MNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	opener, err := backup.MegolmBackupKeyFromBytes(secret)
	if err != nil {
		return err
	}
	latest, err := k.mach.GetAndVerifyLatestKeyBackupVersion(ctx, opener)
	if errors.Is(err, mautrix.MNotFound) || err == nil && latest == nil {
		return nil
	}
	if err != nil {
		return err
	}
	k.mu.Lock()
	k.opener, k.version = opener, latest.Version
	k.mu.Unlock()
	return nil
}

// restore fetches and imports a missing Megolm session key from the unlocked key backup.
func (k *keys) restore(ctx context.Context, room id.RoomID, session id.SessionID) bool {
	k.mu.Lock()
	opener, version := k.opener, k.version
	k.mu.Unlock()
	if opener == nil {
		return false
	}
	kept, err := k.client.GetKeyBackupForRoomAndSession(ctx, version, room, session)
	if err != nil {
		if !errors.Is(err, mautrix.MNotFound) {
			k.log.Warn().Stringer("room", room).Err(err).Msg("Failed to fetch room key backup")
		}
		return false
	}
	data, err := kept.SessionData.Decrypt(opener)
	if err != nil {
		k.log.Warn().Stringer("room", room).Err(err).Msg("Failed to decrypt room key from backup")
		return false
	}
	if _, err := k.mach.ImportRoomKeyFromBackup(ctx, version, room, session, data); err != nil {
		k.log.Warn().Stringer("room", room).Err(err).Msg("Failed to import room key from backup")
		return false
	}
	return true
}

// encrypted decrypts an incoming Megolm event or defers decryption until its session key arrives.
func (k *keys) encrypted(ctx context.Context, evt *event.Event) {
	decrypted, err := k.mach.DecryptMegolmEvent(ctx, evt)
	if errors.Is(err, crypto.ErrNoSessionFound) {
		batch := ctx.Value(mautrix.SyncTokenContextKey)
		k.owner.background(func(ctx context.Context) { k.late(context.WithValue(ctx, mautrix.SyncTokenContextKey, batch), evt) })
		return
	}
	if err != nil {
		k.log.Warn().Stringer("room", evt.RoomID).Err(err).Msg("Failed to decrypt room message")
		return
	}
	k.dispatch(ctx, decrypted)
}

// dispatch marks a decrypted event and forwards it to the syncer.
func (k *keys) dispatch(ctx context.Context, decrypted *event.Event) {
	decrypted.Mautrix.EventSource |= event.SourceDecrypted
	k.owner.syncer.Dispatch(ctx, decrypted)
}

// late waits for a missing Megolm key via sync, key backup, or key request before retrying decryption.
func (k *keys) late(ctx context.Context, evt *event.Event) {
	content := evt.Content.AsEncrypted()
	came := k.mach.WaitForSession(ctx, evt.RoomID, content.SenderKey, content.SessionID, keyWait)
	if !came && !k.restore(ctx, evt.RoomID, content.SessionID) {
		k.RequestSession(ctx, evt.RoomID, content.SenderKey, content.SessionID, evt.Sender, content.DeviceID)
		if !k.mach.WaitForSession(ctx, evt.RoomID, content.SenderKey, content.SessionID, keyWaitLong) {
			if ctx.Err() == nil {
				k.log.Warn().Stringer("room", evt.RoomID).Stringer("sender", evt.Sender).
					Msg("Unable to decrypt room message because the session key did not arrive")
			}
			return
		}
	}
	decrypted, err := k.mach.DecryptMegolmEvent(ctx, evt)
	if err != nil {
		k.log.Warn().Stringer("room", evt.RoomID).Err(err).Msg("Failed to decrypt room message")
		return
	}
	k.dispatch(ctx, decrypted)
}

// Encrypt encrypts an outgoing event with Megolm, sharing the outbound session first if needed.
func (k *keys) Encrypt(ctx context.Context, room id.RoomID, kind event.Type, content any) (*event.EncryptedEventContent, error) {
	encrypted, err := k.mach.EncryptMegolmEvent(ctx, room, kind, content)
	unshared := errors.Is(err, crypto.ErrSessionExpired) || errors.Is(err, crypto.ErrNoGroupSession) ||
		errors.Is(err, crypto.ErrSessionNotShared)
	if !unshared {
		return encrypted, err
	}
	people, err := k.state.GetRoomJoinedOrInvitedMembers(ctx, room)
	if err != nil {
		return nil, fmt.Errorf("failed to list room members for key sharing: %w", err)
	}
	if err := k.mach.ShareGroupSession(ctx, room, people); err != nil {
		return nil, fmt.Errorf("failed to share room encryption key: %w", err)
	}
	return k.mach.EncryptMegolmEvent(ctx, room, kind, content)
}

func (k *keys) Decrypt(ctx context.Context, evt *event.Event) (*event.Event, error) {
	return k.mach.DecryptMegolmEvent(ctx, evt)
}

func (k *keys) WaitForSession(ctx context.Context, room id.RoomID, sender id.SenderKey, session id.SessionID, timeout time.Duration) bool {
	return k.mach.WaitForSession(ctx, room, sender, session, timeout)
}

// RequestSession asks the sender's device and our own other devices for a missing Megolm key.
func (k *keys) RequestSession(ctx context.Context, room id.RoomID, sender id.SenderKey, session id.SessionID, user id.UserID,
	device id.DeviceID) {
	if device == "" {
		device = "*"
	}
	err := k.mach.SendRoomKeyRequest(ctx, room, sender, session, "", map[id.UserID][]id.DeviceID{user: {device}, k.client.UserID: {"*"}})
	if err != nil {
		k.log.Warn().Stringer("room", room).Err(err).Msg("Failed to send room key request")
	}
}

// Init satisfies mautrix.CryptoHelper. Initialization occurs in setup.
func (k *keys) Init(context.Context) error { return nil }
