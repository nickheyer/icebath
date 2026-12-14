package profile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// pastesFolder holds long pastes a client spilled to files instead of sending them inline.
const pastesFolder = "pastes"

// pasteTries bounds how many numbers a collapse tries when earlier files already use them.
const pasteTries = 1000

// Collapsed is a paste saved to a file and the inline text that replaces it.
type Collapsed struct {
	// Placeholder names the saved file so the model can read the paste with its file tools.
	Placeholder string
	Path        string
	Lines       int
}

// CollapsePaste saves text to the profile's pastes folder and returns the placeholder that stands in for it in a message.
func (p *Profiles) CollapsePaste(name, text string) (Collapsed, error) {
	if text == "" {
		return Collapsed{}, &ValueError{"The paste is empty, so nothing was saved."}
	}
	canon, err := Canon(name)
	if err != nil {
		return Collapsed{}, err
	}
	p.acting.Lock()
	defer p.acting.Unlock()
	if !p.Exists(canon) {
		return Collapsed{}, missing(canon)
	}
	dir := filepath.Join(p.Dir(canon), pastesFolder)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return Collapsed{}, Worded("Could not create the pastes folder: " + failure(err) + ".")
	}
	lines := strings.Count(text, "\n") + 1
	for range pasteTries {
		n := p.pastes.Add(1)
		path := filepath.Join(dir, fmt.Sprintf("paste_%d_%s.txt", n, time.Now().Format("150405")))
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return Collapsed{}, Worded("Could not save the paste: " + failure(err) + ".")
		}
		_, err = file.WriteString(text)
		if closeErr := file.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			os.Remove(path)
			return Collapsed{}, Worded("Could not save the paste: " + failure(err) + ".")
		}
		return Collapsed{Placeholder: fmt.Sprintf("[Pasted text #%d: %d lines → %s]", n, lines, path), Path: path, Lines: lines}, nil
	}
	return Collapsed{}, Worded("Could not save the paste because " + dir + " already holds pastes with every number tried. Remove " +
		"old pastes from it and try again.")
}
