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

	matrixconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/matrix/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How long an encrypted message waits for the key it was sent with to arrive: a moment at first, then longer once the key was asked for
const (
	keyWait     = 3 * time.Second
	keyWaitLong = 22 * time.Second
)

// The keys of an account's encrypted rooms: what decrypts the messages that arrive and encrypts those that are sent, kept in a database
// of the profile's folder so the device stays the same from one run to the next
type keys struct {
	owner  *account
	client *mautrix.Client
	mach   *crypto.OlmMachine
	state  *rooms
	log    *zerolog.Logger

	mu sync.Mutex
	// What opens the account's backup of the keys of encrypted rooms, and the version of the backup it opens; none without a recovery
	// key that opens one
	opener  *backup.MegolmBackupKey
	version id.KeyBackupVersion
}

// The state of the rooms as the sync left it, kept with the keys. Whether a room is encrypted is asked of the homeserver where the sync
// told nothing of it, as a message sent unencrypted into an encrypted room is one its homeserver reads
type rooms struct {
	*sqlstatestore.SQLStateStore
	client *mautrix.Client

	mu sync.Mutex
	// Rooms the homeserver said are not encrypted
	plain map[id.RoomID]bool
}

// How a room is encrypted: as the sync told, else as the homeserver tells, which is kept; nil for a room that is not encrypted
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

// Whether a room is encrypted, as the sync told or the homeserver tells
func (r *rooms) IsEncrypted(ctx context.Context, room id.RoomID) (bool, error) {
	known, err := r.GetEncryptionEvent(ctx, room)
	return known != nil && known.Algorithm == id.AlgorithmMegolmV1, err
}

// Sets the keys up on the database: signs the account in when a sign-in is given, on the device the profile names or else the one the
// database knows, starts the device anew where its keys kept here are of another device, loads the device's keys and has the sync feed
// them. The account's keys must be the ones the homeserver holds for the device, since a device whose keys changed can read nothing sent
// to the old ones
func (a *account) setup(ctx context.Context, db *dbutil.Database, login *mautrix.ReqLogin) error {
	client := a.client
	k := &keys{owner: a, client: client, log: a.link.Log()}
	k.state = &rooms{SQLStateStore: sqlstatestore.NewSQLStateStore(db, dbutil.NoopLogger, false), client: client,
		plain: map[id.RoomID]bool{}}
	if err := k.state.Upgrade(ctx); err != nil {
		return fmt.Errorf("the store of the rooms could not be made: %w", err)
	}
	client.StateStore = k.state
	user := string(client.UserID)
	store := crypto.NewSQLCryptoStore(db, dbutil.NoopLogger, user, client.DeviceID, []byte(user+":icebath"))
	if err := store.DB.Upgrade(ctx); err != nil {
		return fmt.Errorf("the store of the keys could not be made: %w", err)
	}
	// Where the last sync left off is kept with the keys
	client.Store = store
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
		return errors.New("the homeserver named no device for the account. Name it in Device in /settings matrix")
	}
	// Keys kept for another device than the one signed in now, such as the device of an earlier access token, can't be this device's:
	// it starts with keys of its own, and what was read with the old ones stays readable
	if known != "" && known != client.DeviceID {
		if err := renew(ctx, store); err != nil {
			return fmt.Errorf("the keys of the device %s could not be let go of: %w", known, err)
		}
		k.log.Warn().Stringer("was", known).Stringer("now", client.DeviceID).
			Msg("The keys kept here were of another device of the account, so this device starts with keys of its own")
	}
	store.DeviceID = client.DeviceID
	quiet := zerolog.Nop()
	k.mach = crypto.NewOlmMachine(client, &quiet, store, k.state)
	if err := k.mach.Load(ctx); err != nil {
		return fmt.Errorf("the device's keys could not be loaded: %w", err)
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

// Lets go of the device's keys kept here, as they are another device's: its account and the sessions made with it. The keys of the
// messages received stay, so what was read before can still be read
func renew(ctx context.Context, store *crypto.SQLCryptoStore) error {
	for _, table := range []string{"crypto_olm_session", "crypto_megolm_outbound_session", "crypto_account"} {
		if _, err := store.DB.Exec(ctx, "DELETE FROM "+table+" WHERE account_id=$1", store.AccountID); err != nil {
			return err
		}
	}
	store.Account = nil
	return nil
}

// Makes sure the homeserver holds the device's keys: published when the device is new, and checked against what is kept here otherwise
func (k *keys) published(ctx context.Context) error {
	asked := &mautrix.ReqQueryKeys{DeviceKeys: mautrix.DeviceKeysRequest{k.client.UserID: {k.client.DeviceID}}}
	found, err := k.client.QueryKeys(ctx, asked)
	if err != nil {
		return fmt.Errorf("the homeserver would not tell the device's keys: %w", err)
	}
	own := k.mach.OwnIdentity()
	shared := k.mach.GetAccount().Shared
	device, ok := found.DeviceKeys[k.client.UserID][k.client.DeviceID]
	switch {
	case !ok || len(device.Keys) == 0:
		if shared {
			return errors.New("the homeserver lost the keys of this device. Sign in again with the password for a device of its own")
		}
		return k.mach.ShareKeys(ctx, -1)
	case !shared:
		return errors.New("the device of the access token has keys that were made elsewhere. Use a token made for icebath alone, or " +
			"sign in with the password")
	case own.SigningKey != device.Keys.GetEd25519(k.client.DeviceID):
		return errors.New("the keys kept here are not the ones the homeserver holds for the device. Sign in again with the password " +
			"for a device of its own")
	}
	return nil
}

// Has the account's other devices trust this one, with the recovery key of the profile, and opens the account's backup of the keys of
// encrypted rooms with it. With none, an account that has no keys to sign its devices with is given new ones
func (k *keys) trust(ctx context.Context) {
	recovery := strings.TrimSpace(k.owner.link.Config.GetString(matrixconfig.RecoveryKey))
	if recovery == "" {
		k.establish(ctx)
		return
	}
	if err := k.mach.VerifyWithRecoveryKey(ctx, recovery); err != nil {
		k.log.Warn().Err(err).Msg("The device could not be verified with the recovery key")
	}
	if err := k.unlock(ctx, recovery); err != nil {
		k.log.Warn().Err(err).Msg("The backup of the keys of encrypted rooms could not be opened with the recovery key")
	}
}

// Gives an account that has no keys to sign its devices with new ones, as an app of Matrix does as it is first set up: they are kept on
// the homeserver under a new recovery key, which is kept in the profile's settings, and this device is signed with them. The homeserver
// may ask for the password to take them, which is given where the profile has one. An account that keeps secrets under a recovery key
// already has the person asked for that key instead
func (k *keys) establish(ctx context.Context) {
	present, err := k.mach.GetOwnCrossSigningPublicKeys(ctx)
	if err != nil {
		k.log.Warn().Err(err).Msg("Whether the account has keys to sign its devices with could not be read")
		return
	}
	if present != nil {
		return
	}
	// Secrets the account keeps under a recovery key already would be put out of reach by a new one, so that key is asked for instead
	link := k.owner.link
	switch _, err := k.mach.SSSS.GetDefaultKeyID(ctx); {
	case err == nil:
		link.Tell("The Matrix account keeps its secrets under a recovery key. Put it into Recovery key in /settings matrix, so your " +
			"other Matrix apps trust this device.")
		return
	case !errors.Is(err, ssss.ErrNoDefaultKeyID):
		k.log.Warn().Err(err).Msg("Whether the account keeps secrets under a recovery key could not be read")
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
		k.log.Warn().Err(err).Msg("The account could not be given keys to sign its devices with")
		return
	}
	if err := k.mach.SignOwnDevice(ctx, k.mach.OwnIdentity()); err != nil {
		k.log.Warn().Err(err).Msg("The device could not be signed with the account's new keys")
	} else if err := k.mach.SignOwnMasterKey(ctx); err != nil {
		k.log.Warn().Err(err).Msg("The account's new keys could not be signed by this device")
	}
	if err := link.Config.Set(matrixconfig.RecoveryKey, recovery); err != nil {
		link.Tell("The Matrix account was given keys to sign its devices with, and their recovery key could not be kept: " + recovery +
			". Keep it somewhere safe and put it into Recovery key in /settings matrix.")
		return
	}
	link.Tell("The Matrix account was given keys to sign its devices with. Their recovery key is kept in Recovery key in /settings " +
		"matrix: enter it in your other Matrix apps to have them trust this device.")
}

// Opens the account's backup of the keys of encrypted rooms with the recovery key, so a message whose key never came is read with the
// key the backup holds. An account that keeps no backup has nothing to open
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

// Takes the key of a message from the account's backup, where the recovery key opened one; false when the backup holds none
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
			k.log.Warn().Stringer("room", room).Err(err).Msg("The backup of the keys of encrypted rooms could not be read")
		}
		return false
	}
	data, err := kept.SessionData.Decrypt(opener)
	if err != nil {
		k.log.Warn().Stringer("room", room).Err(err).Msg("A key of the backup could not be decrypted")
		return false
	}
	if _, err := k.mach.ImportRoomKeyFromBackup(ctx, version, room, session, data); err != nil {
		k.log.Warn().Stringer("room", room).Err(err).Msg("A key of the backup could not be taken")
		return false
	}
	return true
}

// Decrypts a message as it arrives and hands it on as the message it holds. One whose key is not here yet waits for it in the
// background, still known as part of the sync it came in, which says whether it is history
func (k *keys) encrypted(ctx context.Context, evt *event.Event) {
	decrypted, err := k.mach.DecryptMegolmEvent(ctx, evt)
	if errors.Is(err, crypto.ErrNoSessionFound) {
		batch := ctx.Value(mautrix.SyncTokenContextKey)
		k.owner.background(func(ctx context.Context) { k.late(context.WithValue(ctx, mautrix.SyncTokenContextKey, batch), evt) })
		return
	}
	if err != nil {
		k.log.Warn().Stringer("room", evt.RoomID).Err(err).Msg("A message of an encrypted room could not be read")
		return
	}
	k.dispatch(ctx, decrypted)
}

// Hands a decrypted message to what listens for messages
func (k *keys) dispatch(ctx context.Context, decrypted *event.Event) {
	decrypted.Mautrix.EventSource |= event.SourceDecrypted
	k.owner.syncer.Dispatch(ctx, decrypted)
}

// Waits for the key of a message and reads the message once it came: a moment first, then the key is taken from the account's backup,
// and failing that it is asked of the sender and the account's other devices and waited for longer
func (k *keys) late(ctx context.Context, evt *event.Event) {
	content := evt.Content.AsEncrypted()
	came := k.mach.WaitForSession(ctx, evt.RoomID, content.SenderKey, content.SessionID, keyWait)
	if !came && !k.restore(ctx, evt.RoomID, content.SessionID) {
		k.RequestSession(ctx, evt.RoomID, content.SenderKey, content.SessionID, evt.Sender, content.DeviceID)
		if !k.mach.WaitForSession(ctx, evt.RoomID, content.SenderKey, content.SessionID, keyWaitLong) {
			if ctx.Err() == nil {
				k.log.Warn().Stringer("room", evt.RoomID).Stringer("sender", evt.Sender).
					Msg("A message of an encrypted room could not be read, as its key never came")
			}
			return
		}
	}
	decrypted, err := k.mach.DecryptMegolmEvent(ctx, evt)
	if err != nil {
		k.log.Warn().Stringer("room", evt.RoomID).Err(err).Msg("A message of an encrypted room could not be read")
		return
	}
	k.dispatch(ctx, decrypted)
}

// Encrypts what is sent into a room, the room's key shared with everyone in it first when there is none to send with
func (k *keys) Encrypt(ctx context.Context, room id.RoomID, kind event.Type, content any) (*event.EncryptedEventContent, error) {
	encrypted, err := k.mach.EncryptMegolmEvent(ctx, room, kind, content)
	unshared := errors.Is(err, crypto.ErrSessionExpired) || errors.Is(err, crypto.ErrNoGroupSession) ||
		errors.Is(err, crypto.ErrSessionNotShared)
	if !unshared {
		return encrypted, err
	}
	people, err := k.state.GetRoomJoinedOrInvitedMembers(ctx, room)
	if err != nil {
		return nil, fmt.Errorf("the people of the room could not be read to share its key: %w", err)
	}
	if err := k.mach.ShareGroupSession(ctx, room, people); err != nil {
		return nil, fmt.Errorf("the key of the room could not be shared: %w", err)
	}
	return k.mach.EncryptMegolmEvent(ctx, room, kind, content)
}

func (k *keys) Decrypt(ctx context.Context, evt *event.Event) (*event.Event, error) {
	return k.mach.DecryptMegolmEvent(ctx, evt)
}

func (k *keys) WaitForSession(ctx context.Context, room id.RoomID, sender id.SenderKey, session id.SessionID, timeout time.Duration) bool {
	return k.mach.WaitForSession(ctx, room, sender, session, timeout)
}

// Asks the sender's device and the account's other devices for the key a message was sent with
func (k *keys) RequestSession(ctx context.Context, room id.RoomID, sender id.SenderKey, session id.SessionID, user id.UserID,
	device id.DeviceID) {
	if device == "" {
		device = "*"
	}
	err := k.mach.SendRoomKeyRequest(ctx, room, sender, session, "", map[id.UserID][]id.DeviceID{user: {device}, k.client.UserID: {"*"}})
	if err != nil {
		k.log.Warn().Stringer("room", room).Err(err).Msg("The key of a message could not be asked for")
	}
}

// The keys are set up as they are made
func (k *keys) Init(context.Context) error { return nil }
