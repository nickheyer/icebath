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

// Collapses three or more consecutive newlines left after removing MEDIA: tags
var blank = regexp.MustCompile(`\n{3,}`)

// Share extracts MEDIA: tags from a member reply, validates and stores each file in the room, and commits them to the event.
// Returns the cleaned text (with tags removed and omission notes appended) and the committed files.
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
			// Deduplicate identical file contents uploaded under different paths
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

// Gather resolves MEDIA: tags in a reply into deduplicated byte payloads for remote guest replies.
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

// Collapses excess blank lines left by removed tags and appends any file omission notes.
func noted(clean string, notes []string) string {
	clean = strings.TrimSpace(blank.ReplaceAllString(clean, "\n\n"))
	if len(notes) > 0 {
		clean = strings.TrimSpace(clean + "\n\n" + strings.Join(notes, "\n"))
	}
	return clean
}

// Resolves MEDIA: tags in text (including sandboxed paths), enforces security and size limits, and passes valid files to take.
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
	// Track resolved canonical paths so each file is shared at most once
	read := map[string]bool{}
	// Stores the first non-recoverable error so remaining tags stay untouched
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
			// Resolve sandbox path candidates (full match first, then stripped of trailing sentence punctuation)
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
			// Preserve trailing sentence punctuation if trimming it resolves to an existing file
			if short := fsx.ExpandHome(cut); cut != named && !fsx.IsFile(path) && fsx.IsFile(short) {
				path, rest = short, named[len(cut):]
			}
			name = filepath.Base(path)
		}
		switch {
		case !filepath.IsAbs(path):
			note(named, "Sharing a file requires an absolute path.")
			return rest
		case fsx.IsDir(path):
			note(name, "It is a directory. List each file to share separately.")
			return rest
		case !fsx.IsFile(path):
			note(name, "File not found.")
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
			note(name, fmt.Sprintf("A message can share at most %d files.", room.MaxMessageFiles))
			return rest
		}
		// Reject oversized files before copying or reading content
		if info, err := os.Stat(resolved); err == nil && info.Size() > room.MaxFileBytes {
			note(name, fmt.Sprintf("Size %s exceeds the room's %s per-file limit.", strs.Size(float64(info.Size())),
				strs.Size(room.MaxFileBytes)))
			return rest
		}
		// Apply egress redaction/blocking rules and read from the validated temporary copy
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
			note(name, fmt.Sprintf("Message attachments cannot exceed %s in total.", strs.Size(room.MaxMessageBytes)))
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

// Formats a user-facing reason when a sandboxed file cannot be fetched.
func unshared(unsent *terminal.Unsent) string {
	switch unsent.Kind {
	case terminal.UnsentPartial:
		return "Sharing a file requires an absolute path."
	case terminal.UnsentMissing:
		return "File not found."
	case terminal.UnsentStopped:
		return "The sandbox is no longer running."
	case terminal.UnsentStrict:
		return "Strict file mode is enabled, so files cannot be read from a sandbox."
	case terminal.UnsentKept:
		return "Restricted files cannot be shared."
	}
	if unsent.Reason != "" {
		return strs.Full(unsent.Reason)
	}
	return "Could not read file from the sandbox."
}

// Reads up to room.MaxFileBytes from path, returning an error reason if unreadable, empty, or oversized.
func contents(path string) ([]byte, string) {
	file, err := os.Open(path)
	if err != nil {
		return nil, "Could not read file: " + strs.Sentence(err.Error())
	}
	defer file.Close()
	if info, err := file.Stat(); err == nil && info.Size() > room.MaxFileBytes {
		return nil, fmt.Sprintf("Size %s exceeds the room's %s per-file limit.", strs.Size(float64(info.Size())),
			strs.Size(room.MaxFileBytes))
	}
	data, err := io.ReadAll(io.LimitReader(file, room.MaxFileBytes+1))
	switch {
	case err != nil:
		return nil, "Could not read file: " + strs.Sentence(err.Error())
	case len(data) == 0:
		return nil, "The file is empty."
	case len(data) > room.MaxFileBytes:
		return nil, fmt.Sprintf("File exceeds the room's %s per-file limit.", strs.Size(room.MaxFileBytes))
	}
	return data, ""
}

// Derives a deterministic upload ID from event ID, filename, and file bytes for idempotent retries.
func uploadID(event, name string, data []byte) string {
	reply := sha256.Sum256([]byte(event))
	sum := sha256.New()
	sum.Write([]byte(name))
	sum.Write([]byte{0})
	sum.Write(data)
	return "share-" + hex.EncodeToString(reply[:])[:24] + "-" + hex.EncodeToString(sum.Sum(nil))[:24]
}
