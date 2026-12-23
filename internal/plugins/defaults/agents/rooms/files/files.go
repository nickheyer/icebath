package files

import (
	"context"
	"encoding/base32"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Profile-relative subdirectory for attachments staged for local room member replies
const folder = "cache/documents/rooms"

// Prompt attachment line prefixes distinguishing files from model-visible images
const (
	documentLine = "\n[Shared attachment] file: "
	imageLine    = "\n[Shared attachment] image: "
)

// Image MIME types passed as model media attachments
var pictures = []string{"image/png", "image/jpeg", "image/gif", "image/webp"}

// Base32 encoding used to map room/task IDs into case-insensitive filesystem-safe directory names
var folderNames = sync.OnceValue(func() *base32.Encoding { return base32.StdEncoding.WithPadding(base32.NoPadding) })

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Valid room and task ID pattern for directory name decoding
var idShape = lazyRegexp(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

// Windows reserved device names disallowed as filenames
var reserved = []string{"CON", "PRN", "AUX", "NUL", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9", "LPT1", "LPT2",
	"LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9"}

// Maximum byte length for sanitized attachment filenames
const nameBytes = 200

// Encodes an ID into a filesystem-safe base32 directory name.
func key(id string) string {
	return folderNames().EncodeToString([]byte(id))
}

// Decodes a base32 directory name back to a valid room or task ID.
func unkey(name string) (string, bool) {
	raw, err := folderNames().DecodeString(name)
	if err != nil || !idShape().Match(raw) {
		return "", false
	}
	return string(raw), true
}

// Returns the staging directory for a local room task under the member's profile.
func place(cfg *config.Config, name string, task room.Task) string {
	return filepath.Join(cfg.ProfileDir(name), filepath.FromSlash(folder), key(task.Room), key(task.Task))
}

// Hand stages task.Work.Files under the member profile's document cache, returning model media items and prompt lines.
// Images are returned both as media and as file paths; files exceeding limits or missing from the room produce explanatory notes.
func Hand(ctx context.Context, store *room.Store, shells *terminal.Terminal, cfg *config.Config, task room.Task) (media []*sessionsv1.Media,
	lines string, err error) {
	if len(task.Work.Files) == 0 {
		return nil, "", nil
	}
	found, err := store.Room(ctx, task.Room, false)
	if err != nil {
		return nil, "", passing(err)
	}
	member, ok := found.Member(task.Work.Member)
	if !ok {
		return nil, "", fmt.Errorf("Room %s no longer includes member %s, so reply attachments could not be staged.", found.Name,
			task.Work.Member)
	}
	settings := cfg
	if cfg.Profile() != member.Profile {
		settings = cfg.In(member.Profile)
	}
	tidy(ctx, store, filepath.Join(settings.ProfileDir(member.Profile), filepath.FromSlash(folder)), task)
	dir := place(settings, member.Profile, task)
	if err := os.RemoveAll(dir); err != nil {
		return nil, "", unwritten(dir, err)
	}
	limit := int64(settings.GetInt(gatewayconfig.MaxInbound))
	taken := map[string]bool{}
	var told strings.Builder
	var total int64
	for _, bound := range task.Work.Files {
		left := func(why string) {
			told.WriteString("\n[Shared attachment] " + bound.Name + " was omitted: " + why + "\n")
		}
		kept, event, err := store.File(ctx, task.Room, bound.ID, task.Work.Member)
		switch {
		case errors.Is(err, room.ErrFile):
			left(err.Error())
			continue
		case err != nil:
			return nil, "", passing(err)
		case kept != bound.File || event != bound.Event:
			left("The room file for this ID does not match the attachment listed in the message.")
			continue
		case limit > 0 && kept.Size > limit:
			left(fmt.Sprintf("Size %s exceeds the member profile's %s per-file limit.", strs.Size(float64(kept.Size)),
				strs.Size(float64(limit))))
			continue
		case limit > 0 && total+kept.Size > limit:
			left(fmt.Sprintf("Reply attachments exceed the member profile's %s total limit.",
				strs.Size(float64(limit))))
			continue
		}
		_, data, err := store.Fetch(ctx, task.Room, bound.ID, task.Work.Member)
		switch {
		case errors.Is(err, room.ErrFile):
			left(err.Error())
			continue
		case err != nil:
			return nil, "", passing(err)
		}
		total += kept.Size
		path, err := write(dir, kept.Name, data, taken)
		if err != nil {
			return nil, "", unwritten(dir, err)
		}
		if shells != nil {
			path = shells.Visible(settings, path)
		}
		if kept.Kind == room.FileImage && slices.Contains(pictures, kept.Mime) {
			media = append(media, &sessionsv1.Media{MimeType: kept.Mime, Data: data})
			told.WriteString(imageLine + path + "\n")
			continue
		}
		told.WriteString(documentLine + path + "\n")
	}
	return media, told.String(), nil
}

// Profile-relative subdirectory for attachments staged for remote guest room replies
const guests = "cache/documents/guests"

// Given represents an inbound attachment downloaded for a remote guest room reply.
type Given struct {
	Name, Kind, Mime string
	Data             []byte
}

// Returns the staging directory for a remote guest reply under cfg's profile.
func given(cfg *config.Config, seat, reply string) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), filepath.FromSlash(guests), key(seat), key(reply))
}

// Give stages inbound attachments for a remote guest room reply, returning model media items and prompt lines.
func Give(shells *terminal.Terminal, cfg *config.Config, seat, reply string, files []Given) ([]*sessionsv1.Media, string, error) {
	if len(files) == 0 {
		return nil, "", nil
	}
	dir := given(cfg, seat, reply)
	if err := os.RemoveAll(dir); err != nil {
		return nil, "", unwritten(dir, err)
	}
	limit := int64(cfg.GetInt(gatewayconfig.MaxInbound))
	taken := map[string]bool{}
	var media []*sessionsv1.Media
	var told strings.Builder
	var total int64
	for _, file := range files {
		size := int64(len(file.Data))
		switch {
		case limit > 0 && size > limit:
			told.WriteString(fmt.Sprintf("\n[Shared attachment] %s was omitted: size %s exceeds this profile's %s per-file limit.\n",
				file.Name, strs.Size(float64(size)), strs.Size(float64(limit))))
			continue
		case limit > 0 && total+size > limit:
			told.WriteString(fmt.Sprintf("\n[Shared attachment] %s was omitted: reply attachments exceed the %s total limit.\n",
				file.Name, strs.Size(float64(limit))))
			continue
		}
		total += size
		path, err := write(dir, file.Name, file.Data, taken)
		if err != nil {
			return nil, "", unwritten(dir, err)
		}
		if shells != nil {
			path = shells.Visible(cfg, path)
		}
		if file.Kind == room.FileImage && slices.Contains(pictures, file.Mime) {
			media = append(media, &sessionsv1.Media{MimeType: file.Mime, Data: file.Data})
			told.WriteString(imageLine + path + "\n")
			continue
		}
		told.WriteString(documentLine + path + "\n")
	}
	return media, told.String(), nil
}

// Forget removes staged guest reply attachments and prunes the parent seat directory if empty.
func Forget(cfg *config.Config, seat, reply string) error {
	dir := given(cfg, seat, reply)
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("Could not remove reply files from %s: %s", dir, strs.Sentence(err.Error()))
	}
	os.Remove(filepath.Dir(dir))
	return nil
}

// Clear removes staged attachments for task across all local profiles (including renamed profiles).
func Clear(cfg *config.Config, task room.Task) error {
	names, err := profile.Names(cfg)
	if err != nil {
		return fmt.Errorf("Could not list profiles to remove room reply files: %s",
			strs.Sentence(err.Error()))
	}
	var errs []error
	for _, name := range names {
		dir := place(cfg, name, task)
		if err := os.RemoveAll(dir); err != nil {
			errs = append(errs, fmt.Errorf("Could not remove reply files from %s: %s", dir, strs.Sentence(err.Error())))
			continue
		}
		// Remove the room directory if empty
		os.Remove(filepath.Dir(dir))
	}
	return errors.Join(errs...)
}

// Drop removes the reply files staged for every task of the room across all local profiles, once no member reply of the room runs.
func Drop(cfg *config.Config, id string) error {
	names, err := profile.Names(cfg)
	if err != nil {
		return fmt.Errorf("Could not list profiles to remove room reply files: %s", strs.Sentence(err.Error()))
	}
	var errs []error
	for _, name := range names {
		dir := filepath.Join(cfg.ProfileDir(name), filepath.FromSlash(folder), key(id))
		if err := os.RemoveAll(dir); err != nil {
			errs = append(errs, fmt.Errorf("Could not remove reply files from %s: %s", dir, strs.Sentence(err.Error())))
		}
	}
	return errors.Join(errs...)
}

// Removes staged files for deleted rooms and non-active tasks under root, preserving current.
func tidy(ctx context.Context, store *room.Store, root string, current room.Task) {
	rooms, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, entry := range rooms {
		id, ok := unkey(entry.Name())
		if !ok || !entry.IsDir() {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		if _, err := store.Room(ctx, id, false); errors.Is(err, room.ErrNoRoom) {
			gone(dir)
			continue
		} else if err != nil {
			log.Debug().Str("room", id).Err(err).
				Msg("Kept room reply files because room state could not be read")
			continue
		}
		running, err := store.Tasks(ctx, id, room.Running, room.Stopping, room.Indeterminate)
		if err != nil {
			log.Debug().Str("room", id).Err(err).
				Msg("Kept room reply files because room tasks could not be read")
			continue
		}
		live := map[string]bool{}
		for _, task := range running {
			live[task.Task] = true
		}
		if id == current.Room {
			live[current.Task] = true
		}
		tasks, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, held := range tasks {
			if task, ok := unkey(held.Name()); ok && held.IsDir() && !live[task] {
				gone(filepath.Join(dir, held.Name()))
			}
		}
		os.Remove(dir)
	}
}

// Removes a stale attachment staging directory, logging failures at debug level.
func gone(dir string) {
	if err := os.RemoveAll(dir); err != nil {
		log.Debug().Str("path", dir).Err(err).Msg("Could not remove stale room reply files")
	}
}

// Writes data into dir with a sanitized unique filename (deduplicated case-insensitively) and 0600 permissions.
func write(dir, name string, data []byte, taken map[string]bool) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	safe := diskName(name)
	stem, ending := safe, filepath.Ext(safe)
	if ending != safe {
		stem = strings.TrimSuffix(safe, ending)
	} else {
		ending = ""
	}
	for try := 1; ; try++ {
		called := safe
		if try > 1 {
			called = fmt.Sprintf("%s (%d)%s", stem, try, ending)
		}
		if taken[strings.ToLower(called)] {
			continue
		}
		path := filepath.Join(dir, called)
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			taken[strings.ToLower(called)] = true
			continue
		}
		if err != nil {
			return "", err
		}
		taken[strings.ToLower(called)] = true
		_, err = file.Write(data)
		if closed := file.Close(); err == nil {
			err = closed
		}
		if err != nil {
			os.Remove(path)
			return "", err
		}
		return path, nil
	}
}

// Sanitizes name for cross-platform filesystem compatibility, enforcing Windows reserved names and nameBytes length limits.
func diskName(name string) string {
	safe := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || strings.ContainsRune(`<>:"/\|?*`, r) {
			return '_'
		}
		return r
	}, name)
	safe = strings.TrimRight(strings.TrimSpace(safe), ". ")
	if len(safe) > nameBytes {
		ending := filepath.Ext(safe)
		if len(ending) > 16 {
			ending = ""
		}
		stem := safe[:nameBytes-len(ending)]
		for !utf8.ValidString(stem) {
			stem = stem[:len(stem)-1]
		}
		safe = strings.TrimRight(strings.TrimSpace(stem), ". ") + ending
	}
	if base, _, _ := strings.Cut(safe, "."); slices.Contains(reserved, strings.ToUpper(strings.TrimSpace(base))) {
		safe = "_" + safe
	}
	if strings.Trim(safe, "._ ") == "" {
		return "file"
	}
	return safe
}

// Formats a user-actionable error when staging reply files fails, marked as a failure a later try may not meet.
func unwritten(dir string, err error) error {
	return unstaged{fmt.Errorf("Could not write room reply files in %s: %s Check disk space and directory permissions.",
		dir, strs.Sentence(err.Error()))}
}

// ErrUnstaged matches a failure to stage reply files that says nothing about the files themselves, such as a failed disk write or a
// rooms database read. Nothing was started, so the reply is queued again with backoff instead of being put off.
var ErrUnstaged = errors.New("Room reply files could not be staged. The reply will be tried again.")

// unstaged wraps a staging failure a later try may not meet, keeping its message.
type unstaged struct{ err error }

func (u unstaged) Error() string { return u.err.Error() }

func (u unstaged) Unwrap() error { return u.err }

// Is reports whether target is ErrUnstaged.
func (u unstaged) Is(target error) bool { return target == ErrUnstaged }

// passing marks err as ErrUnstaged unless the rooms store refused the request, which a later try meets again.
func passing(err error) error {
	if _, refused := errors.AsType[*room.Refusal](err); refused {
		return err
	}
	return unstaged{err}
}
