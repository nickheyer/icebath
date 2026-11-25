package voice

// What keeps a call encrypted from end to end, as Discord has every call be: the library Discord gives out for it, or none where the
// computer has no such library
type E2EE interface {
	// Highest version of the protocol it speaks, 0 when it speaks none
	Version() int
	// Opens the keys of one call: the version Discord picked, the bot's own id and the channel of the call
	Open(version int, self, channel string) (Session, error)
}

// The keys of one call: the group everyone in the channel shares its keys through, what encrypts the bot's frames and what decrypts
// those of each other person
type Session interface {
	// Starts the group over for a version of the protocol, in the channel the call is in now
	Restart(version int, self, channel string)
	// Lets go of the group, the call going on without end to end encryption
	Reset()
	// Whether the group stands, so the bot's frames can be encrypted
	Ready() bool
	// Has frames that are not encrypted taken from everyone for so many seconds, as while a call moves between protocols; or no more
	Passthrough(on bool, seconds float64)
	// Takes the people Discord says are in the call, whose keys the group may hold, and lets go of one who left
	Recognize(users []string)
	Forget(user string)
	// What the voice server signs its part of the key exchange with
	ExternalSender(data []byte)
	// Takes proposals to change the group and gives what the bot commits in answer, nothing when there is nothing to commit
	Proposals(data []byte) []byte
	// Takes a change of the group that was committed, and the welcome into a group the bot was added to
	Commit(data []byte) error
	Welcome(data []byte) error
	// What tells the group of the bot's own keys
	KeyPackage() []byte
	// Readies the keys of a transition to a version of the protocol, and switches to those of one that is carried out
	Prepare(transition, version int)
	Execute(transition int)
	// One frame of Opus as the people in the call read it, and one of theirs as the bot does
	Encrypt(ssrc uint32, frame []byte) ([]byte, error)
	Decrypt(user string, frame []byte) ([]byte, error)
	// Lets go of what the library holds for the call
	Close()
}

// No end to end encryption, for a build or a computer that has none of the library: Discord then lets the bot into no call that asks
// for it
type plain struct{}

func (plain) Version() int { return 0 }

func (plain) Open(int, string, string) (Session, error) {
	return nil, &Missing{Library: "libdave", Detail: "this build of icebath loads no libraries"}
}
