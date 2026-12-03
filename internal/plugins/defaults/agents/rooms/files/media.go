package files

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Three line ends or more in a row, which taking a tag out of a reply leaves behind
var blank = regexp.MustCompile(`\n{3,}`)

// Files the text of a reply shares by MEDIA: tags: read through host.Unreadable, kept in the room and committed to the event id, for the
// members named; the text with the tags taken out and one note for each file left out. cfg is of the member's profile, whose guards say
// what the member may read, and session the session the reply was written in. A tag names a file by its whole path, in quotes or
// backticks where it holds spaces; a web address a tag names stays in the text as the address, for whoever reads the room to follow.
// Where the profile runs its commands in a sandbox a path is the sandbox's, and its file is had as a chat has it (terminal.Fetched): one
// of the profile's caches where it is kept here, one of the folder the sandbox shares by its place in it, any other read out of the
// session's sandbox, whose lease the files of the reply share, never from the folders kept back and never with strict sending on as the
// chats of the profile have it. Each file goes once however often the reply names it, and no more of them than one message carries; one
// that can't be had, that the guards keep from being read, that a chat of the profile would not be sent (host.Unsendable: folders of
// keys, another profile's folder, strict sending, a key or a token in its text), that is empty or past what one file or one message
// takes, or that the room refuses is named in a note that says why. The same reply shared again gives the same files
func Share(ctx context.Context, store *room.Store, host *runner.Runner, shells *terminal.Terminal, cfg *config.Config, binding room.Binding,
	event, session string, to []string, text string) (clean string, shared []room.File, err error) {
	if !strings.Contains(text, "MEDIA:") {
		return text, nil, nil
	}
	found, err := store.Room(ctx, binding.Room, false)
	if err != nil {
		return "", nil, err
	}
	if found.Binding() != binding {
		return "", nil, room.ErrAuthority
	}
	var kept []room.File
	listed := map[string]bool{}
	clean, notes, err := collect(ctx, host, shells, cfg, session, text, func(name string, data []byte) (string, error) {
		file, err := store.Put(ctx, room.Upload{Room: binding.Room, ID: uploadID(event, name, data), Name: name, Data: data})
		switch {
		case errors.Is(err, room.ErrFile):
			return err.Error(), nil
		case err != nil:
			return "", err
		case !listed[file.ID]:
			// Another path held the same file under the same name, which is shared once
			listed[file.ID] = true
			kept = append(kept, file)
		}
		return "", nil
	})
	if err != nil {
		return "", nil, err
	}
	if len(kept) > 0 {
		ids := make([]string, len(kept))
		for i, file := range kept {
			ids[i] = file.ID
		}
		shared, err = store.Commit(ctx, room.Commit{Room: binding.Room, Event: event, Files: ids, To: to, Shown: true})
		switch {
		case errors.Is(err, room.ErrFile):
			for _, file := range kept {
				notes = append(notes, "["+file.Name+" was not shared. "+err.Error()+"]")
			}
			shared = nil
		case err != nil:
			return "", nil, err
		}
	}
	return noted(clean, notes), shared, nil
}

// Files the text of a reply shares by MEDIA: tags, read as Share reads them, as bytes with the names they go by, for a room that keeps them
// elsewhere: the text with the tags taken out and one note for each file left out. The same file named twice goes once
func Gather(ctx context.Context, host *runner.Runner, shells *terminal.Terminal, cfg *config.Config, session, text string) (string,
	[]room.Shared, error) {
	if !strings.Contains(text, "MEDIA:") {
		return text, nil, nil
	}
	var gathered []room.Shared
	seen := map[string]bool{}
	clean, notes, err := collect(ctx, host, shells, cfg, session, text, func(name string, data []byte) (string, error) {
		sum := sha256.Sum256(append([]byte(name+"\x00"), data...))
		if key := hex.EncodeToString(sum[:]); !seen[key] {
			seen[key] = true
			gathered = append(gathered, room.Shared{Name: name, Data: data})
		}
		return "", nil
	})
	if err != nil {
		return "", nil, err
	}
	return noted(clean, notes), gathered, nil
}

// The text of a reply with the blank lines a tag left behind closed up, and the notes of the files left out after it
func noted(clean string, notes []string) string {
	clean = strings.TrimSpace(blank.ReplaceAllString(clean, "\n\n"))
	if len(notes) > 0 {
		clean = strings.TrimSpace(clean + "\n\n" + strings.Join(notes, "\n"))
	}
	return clean
}

// Reads the files the MEDIA: tags of the text name as Share says, and hands each that may be shared to take, with the name it goes by;
// take answers why it refuses a file, empty when it took it, and fails for what no note can say, which ends the reading. The text with the
// tags taken out, and the notes of the files left out
func collect(ctx context.Context, host *runner.Runner, shells *terminal.Terminal, cfg *config.Config, session, text string,
	take func(name string, data []byte) (string, error)) (string, []string, error) {
	sandboxed := shells != nil && shells.Sandboxed(cfg)
	sandbox, release := func() *terminal.Lease { return nil }, func() {}
	if sandboxed {
		sandbox, release = shells.Leased(cfg, session, func() (string, error) {
			sessions, err := host.Store(cfg)
			if err != nil {
				return "", err
			}
			written, err := sessions.Get(ctx, session)
			if err != nil {
				return "", err
			}
			return written.GetDirectory(), nil
		})
	}
	defer release()
	strict := cfg.GetBool(gatewayconfig.StrictFiles)
	var notes []string
	note := func(name, why string) {
		notes = append(notes, "["+name+" was not shared. "+why+"]")
	}
	var taken int
	var total int64
	// Files by where their paths lead, each shared once
	read := map[string]bool{}
	// What failed that no note can say, which leaves the rest of the text as it is
	var failed error
	clean := gateway.MediaTags(text, func(tag, named, cut string) string {
		if failed != nil {
			return tag
		}
		if parsed, err := url.Parse(named); err == nil && (parsed.Scheme == "http" || parsed.Scheme == "https") && parsed.Host != "" {
			return named
		}
		var path, rest, name string
		if sandboxed {
			// The path is the sandbox's: the file of this computer it stands for, by the path as named and then without the punctuation of
			// its sentence, the first that is had, which the room keeps under the name it has in the sandbox
			candidates := []string{named}
			if cut != named {
				candidates = append(candidates, cut)
			}
			var why *terminal.Unsent
			for _, candidate := range candidates {
				had, unsent := shells.Fetched(ctx, cfg, sandbox, candidate, strict, room.MaxFileBytes)
				if unsent == nil {
					path, rest, name = had, named[len(candidate):], filepath.Base(candidate)
					break
				}
				if why == nil {
					why = unsent
				}
			}
			if path == "" {
				note(filepath.Base(named), unshared(why))
				return ""
			}
		} else {
			path = fsx.ExpandHome(named)
			// A bare path may run into the punctuation of its sentence, which stays in the text unless the file is named so
			if short := fsx.ExpandHome(cut); cut != named && !fsx.IsFile(path) && fsx.IsFile(short) {
				path, rest = short, named[len(cut):]
			}
			name = filepath.Base(path)
		}
		switch {
		case !filepath.IsAbs(path):
			note(named, "A file is shared by its whole path.")
			return rest
		case fsx.IsDir(path):
			note(name, "It is a folder. Name each file of it that is to be shared.")
			return rest
		case !fsx.IsFile(path):
			note(name, "There is no such file.")
			return rest
		}
		if refusal := host.Unreadable(cfg, path); refusal != "" {
			note(name, strs.Full(refusal))
			return rest
		}
		resolved := fsx.Resolved(path)
		if read[resolved] {
			return rest
		}
		read[resolved] = true
		if taken >= room.MaxMessageFiles {
			note(name, fmt.Sprintf("One message shares %d files at most.", room.MaxMessageFiles))
			return rest
		}
		// A file larger than a room takes is told so before any copy of it is made
		if info, err := os.Stat(resolved); err == nil && info.Size() > room.MaxFileBytes {
			note(name, fmt.Sprintf("It takes %s, over the %s one file of a room may take.", strs.Size(float64(info.Size())),
				strs.Size(room.MaxFileBytes)))
			return rest
		}
		// What a chat of the profile would not be sent, such as a file of a folder of keys or one holding a token, no room is either; and
		// what the room keeps is the copy of the bytes that check read, never the file again
		copied, refusal := host.Unsendable(cfg, path)
		if refusal != "" {
			note(name, strs.Full(refusal))
			return rest
		}
		data, why := contents(copied.Path)
		copied.Release()
		switch {
		case why != "":
			note(name, why)
			return rest
		case total+int64(len(data)) > room.MaxMessageBytes:
			note(name, fmt.Sprintf("The files of one message take %s at most together.", strs.Size(room.MaxMessageBytes)))
			return rest
		}
		refused, err := take(name, data)
		switch {
		case err != nil:
			failed = err
			return tag
		case refused != "":
			note(name, refused)
			return rest
		}
		taken, total = taken+1, total+int64(len(data))
		return rest
	})
	if failed != nil {
		return "", nil, failed
	}
	return clean, notes, nil
}

// Why a file of a sandbox a reply names is not shared, as whoever reads the room is told
func unshared(unsent *terminal.Unsent) string {
	switch unsent.Kind {
	case terminal.UnsentPartial:
		return "A file is shared by its whole path."
	case terminal.UnsentMissing:
		return "There is no such file."
	case terminal.UnsentStopped:
		return "The sandbox it is in is no longer running."
	case terminal.UnsentStrict:
		return "Strict sending is on, and files are not read out of a sandbox."
	case terminal.UnsentKept:
		return "Files kept there are not sent anywhere."
	}
	if unsent.Reason != "" {
		return strs.Full(unsent.Reason)
	}
	return "It could not be read out of the sandbox."
}

// The bytes of the file at the path, read no further than the most one file of a room takes; else why it is not shared: it can't be read,
// it is empty, or it is larger than that
func contents(path string) ([]byte, string) {
	file, err := os.Open(path)
	if err != nil {
		return nil, "It could not be read: " + strs.Sentence(err.Error())
	}
	defer file.Close()
	if info, err := file.Stat(); err == nil && info.Size() > room.MaxFileBytes {
		return nil, fmt.Sprintf("It takes %s, over the %s one file of a room may take.", strs.Size(float64(info.Size())),
			strs.Size(room.MaxFileBytes))
	}
	data, err := io.ReadAll(io.LimitReader(file, room.MaxFileBytes+1))
	switch {
	case err != nil:
		return nil, "It could not be read: " + strs.Sentence(err.Error())
	case len(data) == 0:
		return nil, "The file is empty."
	case len(data) > room.MaxFileBytes:
		return nil, fmt.Sprintf("It is over the %s one file of a room may take.", strs.Size(room.MaxFileBytes))
	}
	return data, ""
}

// Id a file a reply shares is uploaded under, made of the event of the reply and the name and the bytes of the file, so a reply shared
// again uploads its files again under the ids they were kept under the first time
func uploadID(event, name string, data []byte) string {
	reply := sha256.Sum256([]byte(event))
	sum := sha256.New()
	sum.Write([]byte(name))
	sum.Write([]byte{0})
	sum.Write(data)
	return "share-" + hex.EncodeToString(reply[:])[:24] + "-" + hex.EncodeToString(sum.Sum(nil))[:24]
}
