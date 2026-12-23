package sessions

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// ErrHalted matches store errors indicating further writes are refused due to database replacement or corruption.
var ErrHalted = errors.New("The session database refuses further writes.")

type halted struct{ error }

func (h halted) Is(target error) bool { return target == ErrHalted }
func (h halted) Unwrap() error        { return h.error }

// Halted wraps err so errors.Is matches ErrHalted.
func Halted(err error) error {
	return halted{err}
}

// For formats the filename for id and reports whether it is a single safe path component inside a directory.
func (f Filename) For(id string) (string, bool) {
	name := f.Before + id + f.After
	return name, single(name)
}

// setAsideIn returns the Artifacts layout for Divert files under dir.
func setAsideIn(dir string) Artifacts {
	return Artifacts{Dir: filepath.Join(dir, setAside), Files: []Filename{{After: ".jsonl"}}}
}

// Divert appends rejected messages as JSON lines to set-aside/<id>.jsonl under dir, validating that id cannot escape the directory.
func Divert(dir, id string, messages ...*sessionsv1.Message) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" || len(messages) == 0 {
		return "", nil
	}
	layout := setAsideIn(dir)
	name, ok := layout.Files[0].For(id)
	if !ok {
		return "", errors.New("This session ID would place its file outside the set-aside directory, so its messages were not saved.")
	}
	if err := os.MkdirAll(layout.Dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(layout.Dir, name)
	// A message a process died partway through writing is closed off first, so the messages saved now are each read on their own.
	f, err := fsx.OpenRecords(path, 0o600, '\n')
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
