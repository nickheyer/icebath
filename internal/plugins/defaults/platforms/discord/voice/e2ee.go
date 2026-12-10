package voice

// E2EE provides Discord voice call end-to-end encryption (DAVE), or reports version 0 when unsupported.
type E2EE interface {
	// Version returns the highest supported DAVE protocol version, or 0 if unsupported.
	Version() int
	// Open creates an E2EE session for a voice channel.
	Open(version int, self, channel string) (Session, error)
}

// Session manages MLS group keys and frame encryption/decryption for one voice call.
type Session interface {
	// Restart reinitializes the MLS group for protocol version in channel.
	Restart(version int, self, channel string)
	// Reset clears group state when falling back to unencrypted transport.
	Reset()
	// Ready reports whether the MLS group is initialized and ready to encrypt frames.
	Ready() bool
	// Passthrough temporarily permits unencrypted frames during protocol transitions.
	Passthrough(on bool, seconds float64)
	// Recognize adds participant IDs to the E2EE group, and Forget removes a participant.
	Recognize(users []string)
	Forget(user string)
	// ExternalSender sets the voice server's external sender key for MLS proposals.
	ExternalSender(data []byte)
	// Proposals processes MLS proposals and returns a commit/welcome payload if needed.
	Proposals(data []byte) []byte
	// Commit and Welcome apply incoming MLS group state updates.
	Commit(data []byte) error
	Welcome(data []byte) error
	// KeyPackage returns the bot's serialized MLS key package.
	KeyPackage() []byte
	// Prepare stages keys for a pending protocol transition, and Execute activates them.
	Prepare(transition, version int)
	Execute(transition int)
	// Encrypt and Decrypt transform Opus frames for E2EE transport.
	Encrypt(ssrc uint32, frame []byte) ([]byte, error)
	Decrypt(user string, frame []byte) ([]byte, error)
	// Close frees native E2EE session resources.
	Close()
}

// plain is a no-op E2EE implementation when libdave cannot be loaded.
type plain struct{}

func (plain) Version() int { return 0 }

func (plain) Open(int, string, string) (Session, error) {
	return nil, &Missing{Library: "libdave", Detail: "native library loading is unsupported in this build"}
}
