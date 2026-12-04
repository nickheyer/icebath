package voice

import (
	"cmp"
	"errors"
	"fmt"
	"runtime"
	"strconv"
	"sync"
	"time"
	"unsafe"

	"github.com/nickheyer/icebath/v2/internal/speech/native"
)

// What libdave calls sound and its codec, the answer that says a call went well, the transition that needs no go ahead, and how long
// before the end of a window of unencrypted frames the window closes
const (
	daveAudio      = 0
	daveOpus       = 1
	daveOK         = 0
	daveFirst      = 0
	daveTransition = 10 * time.Second
)

// A library a call needs that this computer lacks, or that would not load
type Missing struct {
	// libdave or libopus
	Library string
	Detail  string
}

func (e *Missing) Error() string {
	return fmt.Sprintf("%s is needed to talk in a voice channel and could not be loaded: %s", e.Library, e.Detail)
}

// The functions of libdave a call uses
type dave struct {
	version           func() uint16
	free              func(p unsafe.Pointer)
	sessionCreate     func(context, auth, callback, data unsafe.Pointer) uintptr
	sessionDestroy    func(s uintptr)
	sessionInit       func(s uintptr, version uint16, group uint64, self unsafe.Pointer)
	sessionReset      func(s uintptr)
	sessionSender     func(s uintptr, data unsafe.Pointer, length uintptr)
	sessionProposals  func(s uintptr, data unsafe.Pointer, length uintptr, ids unsafe.Pointer, count uintptr, out, outLength unsafe.Pointer)
	sessionCommit     func(s uintptr, data unsafe.Pointer, length uintptr) uintptr
	sessionWelcome    func(s uintptr, data unsafe.Pointer, length uintptr, ids unsafe.Pointer, count uintptr) uintptr
	sessionKeyPackage func(s uintptr, out, outLength unsafe.Pointer)
	sessionRatchet    func(s uintptr, user unsafe.Pointer) uintptr
	ratchetDestroy    func(k uintptr)
	commitFailed      func(c uintptr) bool
	commitIgnored     func(c uintptr) bool
	commitDestroy     func(c uintptr)
	welcomeDestroy    func(w uintptr)
	encryptorCreate   func() uintptr
	encryptorDestroy  func(e uintptr)
	encryptorRatchet  func(e, k uintptr)
	encryptorPlain    func(e uintptr, on bool)
	encryptorSource   func(e uintptr, ssrc uint32, codec int32)
	encryptorSize     func(e uintptr, media int32, frame uintptr) uintptr
	encryptorEncrypt  func(e uintptr, media int32, ssrc uint32, frame unsafe.Pointer, length uintptr, out unsafe.Pointer, capacity uintptr, written unsafe.Pointer) int32
	decryptorCreate   func() uintptr
	decryptorDestroy  func(d uintptr)
	decryptorRatchet  func(d, k uintptr)
	decryptorPlain    func(d uintptr, on bool)
	decryptorSize     func(d uintptr, media int32, frame uintptr) uintptr
	decryptorDecrypt  func(d uintptr, media int32, frame unsafe.Pointer, length uintptr, out unsafe.Pointer, capacity uintptr, written unsafe.Pointer) int32
}

// Loads libdave from the file, binding every function a call uses
func LoadDave(path string) (E2EE, error) {
	if !native.Supported {
		return nil, &Missing{Library: "libdave", Detail: native.ErrUnsupported.Error()}
	}
	lib, err := native.Open(path, false)
	if err != nil {
		return nil, &Missing{Library: "libdave", Detail: err.Error()}
	}
	d := &dave{}
	if err := lib.BindAll(map[string]any{
		"daveMaxSupportedProtocolVersion": &d.version, "daveFree": &d.free,
		"daveSessionCreate": &d.sessionCreate, "daveSessionDestroy": &d.sessionDestroy, "daveSessionInit": &d.sessionInit,
		"daveSessionReset": &d.sessionReset, "daveSessionSetExternalSender": &d.sessionSender,
		"daveSessionProcessProposals": &d.sessionProposals, "daveSessionProcessCommit": &d.sessionCommit,
		"daveSessionProcessWelcome": &d.sessionWelcome, "daveSessionGetMarshalledKeyPackage": &d.sessionKeyPackage,
		"daveSessionGetKeyRatchet": &d.sessionRatchet, "daveKeyRatchetDestroy": &d.ratchetDestroy,
		"daveCommitResultIsFailed": &d.commitFailed, "daveCommitResultIsIgnored": &d.commitIgnored,
		"daveCommitResultDestroy": &d.commitDestroy, "daveWelcomeResultDestroy": &d.welcomeDestroy,
		"daveEncryptorCreate": &d.encryptorCreate, "daveEncryptorDestroy": &d.encryptorDestroy,
		"daveEncryptorSetKeyRatchet": &d.encryptorRatchet, "daveEncryptorSetPassthroughMode": &d.encryptorPlain,
		"daveEncryptorAssignSsrcToCodec": &d.encryptorSource, "daveEncryptorGetMaxCiphertextByteSize": &d.encryptorSize,
		"daveEncryptorEncrypt": &d.encryptorEncrypt, "daveDecryptorCreate": &d.decryptorCreate,
		"daveDecryptorDestroy": &d.decryptorDestroy, "daveDecryptorTransitionToKeyRatchet": &d.decryptorRatchet,
		"daveDecryptorTransitionToPassthroughMode": &d.decryptorPlain, "daveDecryptorGetMaxPlaintextByteSize": &d.decryptorSize,
		"daveDecryptorDecrypt": &d.decryptorDecrypt,
	}); err != nil {
		return nil, &Missing{Library: "libdave", Detail: err.Error()}
	}
	return d, nil
}

func (d *dave) Version() int { return int(d.version()) }

// Copies what libdave wrote for the caller and hands the memory back to it
func (d *dave) take(p unsafe.Pointer, n uintptr) []byte {
	if p == nil {
		return nil
	}
	out := append([]byte(nil), unsafe.Slice((*byte)(p), n)...)
	d.free(p)
	return out
}

func (d *dave) Open(version int, self, channel string) (Session, error) {
	s := &daveSession{api: d, handle: d.sessionCreate(nil, nil, nil, nil), recognized: map[string]bool{}, encryptor: d.encryptorCreate(),
		sources: map[uint32]bool{}, decryptors: map[string]uintptr{}, staged: map[int]int{}}
	if s.handle == 0 || s.encryptor == 0 {
		s.Close()
		return nil, errors.New("libdave did not create a session for the call")
	}
	runtime.SetFinalizer(s, func(s *daveSession) { s.Close() })
	s.Restart(version, self, channel)
	return s, nil
}

// The keys of one call as libdave holds them
type daveSession struct {
	api        *dave
	mu         sync.Mutex
	handle     uintptr
	self       string
	ready      bool
	recognized map[string]bool
	encryptor  uintptr
	// Source numbers the encryptor was told carry Opus
	sources    map[uint32]bool
	decryptors map[string]uintptr
	// Versions of the protocol the bot's own keys switch to, by the transition that carries each out
	staged map[int]int
	// Version the last transition readied, which someone who joins is given the keys of
	prepared int
	// Counts the windows of unencrypted frames, so one that closes late closes nothing a later one opened
	window int
}

func (s *daveSession) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for user, decryptor := range s.decryptors {
		s.api.decryptorDestroy(decryptor)
		delete(s.decryptors, user)
	}
	if s.encryptor != 0 {
		s.api.encryptorDestroy(s.encryptor)
		s.encryptor = 0
	}
	if s.handle != 0 {
		s.api.sessionDestroy(s.handle)
		s.handle = 0
	}
}

func (s *daveSession) Restart(version int, self, channel string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.handle == 0 {
		return
	}
	group, _ := strconv.ParseUint(channel, 10, 64)
	s.self = self
	own := native.CString(self)
	s.api.sessionInit(s.handle, uint16(version), group, unsafe.Pointer(&own[0]))
	runtime.KeepAlive(own)
	s.ready = false
}

func (s *daveSession) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.handle != 0 {
		s.api.sessionReset(s.handle)
	}
	s.ready = false
}

func (s *daveSession) Ready() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ready
}

func (s *daveSession) Passthrough(on bool, seconds float64) {
	s.mu.Lock()
	s.window++
	window := s.window
	for _, decryptor := range s.decryptors {
		s.api.decryptorPlain(decryptor, on)
	}
	s.mu.Unlock()
	if !on {
		return
	}
	shut := func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.window != window {
			return
		}
		for _, decryptor := range s.decryptors {
			s.api.decryptorPlain(decryptor, false)
		}
	}
	if wait := time.Duration(seconds*float64(time.Second)) - daveTransition; wait > 0 {
		time.AfterFunc(wait, shut)
	} else {
		shut()
	}
}

func (s *daveSession) Recognize(users []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, user := range users {
		s.recognized[user] = true
		s.keys(user, s.prepared)
	}
}

func (s *daveSession) Forget(user string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.recognized, user)
	if decryptor, ok := s.decryptors[user]; ok {
		s.api.decryptorDestroy(decryptor)
		delete(s.decryptors, user)
	}
}

// The ids of the people in the call, the bot first, as the text libdave reads and the addresses of each
func (s *daveSession) people() ([][]byte, []uintptr) {
	ids := [][]byte{native.CString(s.self)}
	for user := range s.recognized {
		if user != s.self {
			ids = append(ids, native.CString(user))
		}
	}
	addresses := make([]uintptr, len(ids))
	for i := range ids {
		addresses[i] = uintptr(unsafe.Pointer(&ids[i][0]))
	}
	return ids, addresses
}

func (s *daveSession) ExternalSender(data []byte) {
	if len(data) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.handle == 0 {
		return
	}
	s.api.sessionSender(s.handle, unsafe.Pointer(&data[0]), uintptr(len(data)))
	runtime.KeepAlive(data)
}

func (s *daveSession) Proposals(data []byte) []byte {
	if len(data) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.handle == 0 {
		return nil
	}
	ids, addresses := s.people()
	var out unsafe.Pointer
	var length uintptr
	s.api.sessionProposals(s.handle, unsafe.Pointer(&data[0]), uintptr(len(data)), unsafe.Pointer(&addresses[0]), uintptr(len(addresses)),
		unsafe.Pointer(&out), unsafe.Pointer(&length))
	runtime.KeepAlive(ids)
	runtime.KeepAlive(data)
	return s.api.take(out, length)
}

func (s *daveSession) Commit(data []byte) error {
	if len(data) == 0 {
		return errors.New("the call's key transition is empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.handle == 0 {
		return errors.New("the call's key session is closed")
	}
	result := s.api.sessionCommit(s.handle, unsafe.Pointer(&data[0]), uintptr(len(data)))
	runtime.KeepAlive(data)
	if result == 0 {
		return errors.New("libdave could not read the call's key transition")
	}
	defer s.api.commitDestroy(result)
	if s.api.commitFailed(result) {
		return errors.New("libdave refused the call's key transition")
	}
	if !s.api.commitIgnored(result) {
		s.ready = true
	}
	return nil
}

func (s *daveSession) Welcome(data []byte) error {
	if len(data) == 0 {
		return errors.New("the welcome into the call's keys is blank")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.handle == 0 {
		return errors.New("the call's key session is closed")
	}
	ids, addresses := s.people()
	result := s.api.sessionWelcome(s.handle, unsafe.Pointer(&data[0]), uintptr(len(data)), unsafe.Pointer(&addresses[0]), uintptr(len(addresses)))
	runtime.KeepAlive(ids)
	runtime.KeepAlive(data)
	if result == 0 {
		return errors.New("libdave refused the welcome into the call's keys")
	}
	s.api.welcomeDestroy(result)
	s.ready = true
	return nil
}

func (s *daveSession) KeyPackage() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.handle == 0 {
		return nil
	}
	var out unsafe.Pointer
	var length uintptr
	s.api.sessionKeyPackage(s.handle, unsafe.Pointer(&out), unsafe.Pointer(&length))
	return s.api.take(out, length)
}

// Moves what decrypts one user's frames to the keys of a version of the protocol, or to taking frames as they are for version 0.
// Called with the session held
func (s *daveSession) keys(user string, version int) {
	decryptor, ok := s.decryptors[user]
	if !ok {
		decryptor = s.api.decryptorCreate()
		s.decryptors[user] = decryptor
	}
	if version == 0 {
		s.api.decryptorPlain(decryptor, true)
		return
	}
	id := native.CString(user)
	ratchet := s.api.sessionRatchet(s.handle, unsafe.Pointer(&id[0]))
	runtime.KeepAlive(id)
	if ratchet == 0 {
		return
	}
	s.api.decryptorRatchet(decryptor, ratchet)
	s.api.ratchetDestroy(ratchet)
	s.api.decryptorPlain(decryptor, false)
}

// Moves what encrypts the bot's frames to the keys of a version of the protocol, or to sending frames as they are for version 0.
// Called with the session held
func (s *daveSession) own(version int) {
	if version == 0 {
		s.api.encryptorPlain(s.encryptor, true)
		return
	}
	id := native.CString(s.self)
	ratchet := s.api.sessionRatchet(s.handle, unsafe.Pointer(&id[0]))
	runtime.KeepAlive(id)
	if ratchet == 0 {
		return
	}
	s.api.encryptorRatchet(s.encryptor, ratchet)
	s.api.ratchetDestroy(ratchet)
	s.api.encryptorPlain(s.encryptor, false)
}

func (s *daveSession) Prepare(transition, version int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.handle == 0 {
		return
	}
	for user := range s.recognized {
		if user != s.self {
			s.keys(user, version)
		}
	}
	if transition == daveFirst {
		s.own(version)
	} else {
		s.staged[transition] = version
	}
	s.prepared = version
}

func (s *daveSession) Execute(transition int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	version, ok := s.staged[transition]
	if !ok || s.handle == 0 {
		return
	}
	delete(s.staged, transition)
	if version == 0 {
		s.api.sessionReset(s.handle)
		s.ready = false
	}
	s.own(version)
}

func (s *daveSession) Encrypt(ssrc uint32, frame []byte) ([]byte, error) {
	if len(frame) == 0 {
		return frame, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.encryptor == 0 {
		return nil, errors.New("the call's key session is closed")
	}
	if !s.sources[ssrc] {
		s.api.encryptorSource(s.encryptor, ssrc, daveOpus)
		s.sources[ssrc] = true
	}
	out := make([]byte, s.api.encryptorSize(s.encryptor, daveAudio, uintptr(len(frame))))
	if len(out) == 0 {
		return nil, errors.New("libdave gave no room to encrypt a frame in")
	}
	var written uintptr
	code := s.api.encryptorEncrypt(s.encryptor, daveAudio, ssrc, unsafe.Pointer(&frame[0]), uintptr(len(frame)), unsafe.Pointer(&out[0]),
		uintptr(len(out)), unsafe.Pointer(&written))
	runtime.KeepAlive(frame)
	if code != daveOK {
		reason := map[int32]string{1: "the encryption failed", 2: "the keys are not there yet", 3: "nothing encrypts for the bot yet",
			4: "too many tries"}[code]
		return nil, fmt.Errorf("libdave could not encrypt a frame: %s", cmp.Or(reason, strconv.Itoa(int(code))))
	}
	return out[:written], nil
}

// Whether a frame carries the mark of an end to end encrypted one at its end
func marked(frame []byte) bool {
	n := len(frame)
	return n >= 2 && frame[n-1] == 0xfa && frame[n-2] == 0xfa
}

// A frame that was not encrypted arrived while such frames are not taken
var errUnencrypted = errors.New("an unencrypted frame arrived while the call requires encryption")

func (s *daveSession) Decrypt(user string, frame []byte) ([]byte, error) {
	if len(frame) == 0 {
		return frame, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	decryptor, ok := s.decryptors[user]
	if !ok {
		return nil, fmt.Errorf("nothing decrypts the frames of %s yet", user)
	}
	out := make([]byte, max(s.api.decryptorSize(decryptor, daveAudio, uintptr(len(frame))), uintptr(len(frame))))
	var written uintptr
	code := s.api.decryptorDecrypt(decryptor, daveAudio, unsafe.Pointer(&frame[0]), uintptr(len(frame)), unsafe.Pointer(&out[0]),
		uintptr(len(out)), unsafe.Pointer(&written))
	runtime.KeepAlive(frame)
	switch {
	case code == daveOK:
		return out[:written], nil
	case !marked(frame):
		return nil, errUnencrypted
	}
	reason := map[int32]string{1: "the decryption failed", 2: "the keys are not there yet", 3: "the frame is out of order",
		4: "nothing decrypts for them yet"}[code]
	return nil, fmt.Errorf("libdave could not decrypt a frame: %s", cmp.Or(reason, strconv.Itoa(int(code))))
}
