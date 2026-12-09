package sessions

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// ErrHalted matches a store failure that ends every later write, because the store file was replaced underneath the process or found
// corrupt
var ErrHalted = errors.New("The session database refuses further writes.")

type halted struct{ error }

func (h halted) Is(target error) bool { return target == ErrHalted }
func (h halted) Unwrap() error        { return h.error }

// Halted marks err as a failure after which the store refuses every write, so errors.Is matches it to ErrHalted
func Halted(err error) error {
	return halted{err}
}

// For returns the file name for the session id, written between Before and After, and true when the name is one file inside its folder.
// An id with a separator or a parent step in it gives false, so a caller never writes a file for the session outside the folder.
func (f Filename) For(id string) (string, bool) {
	name := f.Before + id + f.After
	return name, single(name)
}

// setAsideIn returns the layout for the Divert files in the set-aside folder under dir, one file for each session
func setAsideIn(dir string) Artifacts {
	return Artifacts{Dir: filepath.Join(dir, setAside), Files: []Filename{{After: ".jsonl"}}}
}

// Divert appends the messages that a store refused to set-aside/<id>.jsonl under the folder dir, one JSON line for each message, so no
// message is lost, and returns the file path. An empty id or an empty message list writes nothing. An id that would put the file
// outside the set-aside folder, such as an id with a separator or a parent step, is refused before anything is written.
func Divert(dir, id string, messages ...*sessionsv1.Message) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" || len(messages) == 0 {
		return "", nil
	}
	layout := setAsideIn(dir)
	name, ok := layout.Files[0].For(id)
	if !ok {
		return "", errors.New("This session id would put its file outside the set-aside folder, so its messages were not set aside.")
	}
	if err := os.MkdirAll(layout.Dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(layout.Dir, name)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	for _, m := range messages {
		line, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(m)
		if err != nil {
			return "", err
		}
		if _, err := f.Write(append(line, '\n')); err != nil {
			return "", err
		}
	}
	return path, nil
}
