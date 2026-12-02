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
	"unicode"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Folder of a profile the files handed to the replies of its members are written under, one folder a room and in it one a reply, among
// the documents people send the profile, which its sandboxes are handed too
const folder = "cache/documents/rooms"

// What the prompt of a reply gains for each file written for it: the line and then the path of the file, an image the model is shown
// told apart from any other file
const (
	documentLine = "\n[Shared attachment] file: "
	imageLine    = "\n[Shared attachment] image: "
)

// Kinds of picture a model is shown
var pictures = []string{"image/png", "image/jpeg", "image/gif", "image/webp"}

// Names of the folders of rooms and replies: their ids in letters and digits of one case, which every file system keeps apart and which
// read back as the ids
var folderNames = base32.StdEncoding.WithPadding(base32.NoPadding)

// What an id of a room or a task is, which a folder name must read back as to be taken for one
var idShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

// Names a file can't have on Windows, whatever follows them after a dot
var reserved = strs.Set("CON", "PRN", "AUX", "NUL", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9", "LPT1", "LPT2",
	"LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9")

// Most bytes of the name a file is written under, which every file system takes
const nameBytes = 200

// Name of the folder of the id
func key(id string) string {
	return folderNames.EncodeToString([]byte(id))
}

// The id the name of a folder stands for, false for a name no id was written as
func unkey(name string) (string, bool) {
	raw, err := folderNames.DecodeString(name)
	if err != nil || !idShape.Match(raw) {
		return "", false
	}
	return string(raw), true
}

// Folder the files handed to the task are written in, under the folder of the profile of the name
func place(cfg *config.Config, name string, task room.Task) string {
	return filepath.Join(cfg.ProfileDir(name), filepath.FromSlash(folder), key(task.Room), key(task.Task))
}

// What the member is handed of task.Work.Files: images as media the model sees, every other file written under the member profile's
// folder with one line of text each ("[Shared attachment] file: <path>"); the lines to put after the prompt. An image is written too,
// named by a line of its own, so the member can work on it and share it on. Each file is read as the member, from the message it came
// with, checked against the digest it was kept with; one the room no longer gives, or past the largest file the member's profile takes
// from a message (gateway.max_inbound_media_bytes, which the files of one message may take together too), is left out with a line that
// says why. A file is named where the member's commands see it: in the sandbox they run in, where its profile has one, at the place the
// sandbox is handed the profile's documents. What earlier tries of the task wrote is replaced, and what replies of the profile that no
// longer run left behind goes
func Hand(ctx context.Context, store *room.Store, shells *terminal.Terminal, cfg *config.Config, task room.Task) (media []*sessionsv1.Media,
	lines string, err error) {
	if len(task.Work.Files) == 0 {
		return nil, "", nil
	}
	found, err := store.Room(ctx, task.Room, false)
	if err != nil {
		return nil, "", err
	}
	member, ok := found.Member(task.Work.Member)
	if !ok {
		return nil, "", fmt.Errorf("The room %s seats no member %s any more, so its reply was handed no files.", found.Name,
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
			told.WriteString("\n[Shared attachment] " + bound.Name + " was left out. " + why + "\n")
		}
		kept, event, err := store.File(ctx, task.Room, bound.ID, task.Work.Member)
		switch {
		case errors.Is(err, room.ErrFile):
			left(err.Error())
			continue
		case err != nil:
			return nil, "", err
		case kept != bound.File || event != bound.Event:
			left("The room keeps another file under its id than the one the message listed.")
			continue
		case limit > 0 && kept.Size > limit:
			left(fmt.Sprintf("It takes %s, over the %s the profile of the member takes of one file.", strs.Size(float64(kept.Size)),
				strs.Size(float64(limit))))
			continue
		case limit > 0 && total+kept.Size > limit:
			left(fmt.Sprintf("The files handed with the reply take %s at most together, as the profile of the member takes them.",
				strs.Size(float64(limit))))
			continue
		}
		_, data, err := store.Fetch(ctx, task.Room, bound.ID, task.Work.Member)
		switch {
		case errors.Is(err, room.ErrFile):
			left(err.Error())
			continue
		case err != nil:
			return nil, "", err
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

// Folder of a profile the files handed to the replies it answers for rooms of other icebaths are written under, one folder a seat and in
// it one a reply
const guests = "cache/documents/guests"

// One file a room of another icebath hands a reply of a profile of this computer, with its bytes
type Given struct {
	Name, Kind, Mime string
	Data             []byte
}

// Folder the files handed to a reply for a room elsewhere are written in, under the folder of the profile
func given(cfg *config.Config, seat, reply string) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), filepath.FromSlash(guests), key(seat), key(reply))
}

// What a reply of the profile for a room of another icebath is handed of the files the room gives, as Hand hands the files of a room of
// this computer: images as media the model sees and named by a line, every other file written under the profile's folder with a line,
// each named where the profile's commands see it. A file past what the profile takes from a message is left out with a line saying why.
// What earlier tries of the reply wrote is replaced; seat and reply name the folder, which Forget removes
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
			told.WriteString(fmt.Sprintf("\n[Shared attachment] %s was left out. It takes %s, over the %s this profile takes of one file.\n",
				file.Name, strs.Size(float64(size)), strs.Size(float64(limit))))
			continue
		case limit > 0 && total+size > limit:
			told.WriteString(fmt.Sprintf("\n[Shared attachment] %s was left out. The files handed with the reply take %s at most together.\n",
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

// Removes what Give wrote for the reply of the seat, and the folder of the seat once no reply of it has files there
func Forget(cfg *config.Config, seat, reply string) error {
	dir := given(cfg, seat, reply)
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("The files handed to a reply could not be removed from %s: %s", dir, strs.Sentence(err.Error()))
	}
	os.Remove(filepath.Dir(dir))
	return nil
}

// Removes what Hand wrote for the task, in the folder of whichever profile it was written under, the profile renamed since included
func Clear(cfg *config.Config, task room.Task) error {
	names, err := profile.Names(cfg)
	if err != nil {
		return fmt.Errorf("The profiles can't be listed, so the files handed to a reply of a room were not removed: %s",
			strs.Sentence(err.Error()))
	}
	var errs []error
	for _, name := range names {
		dir := place(cfg, name, task)
		if err := os.RemoveAll(dir); err != nil {
			errs = append(errs, fmt.Errorf("The files handed to a reply could not be removed from %s: %s", dir, strs.Sentence(err.Error())))
			continue
		}
		// The folder of the room goes once no reply of it has files there
		os.Remove(filepath.Dir(dir))
	}
	return errors.Join(errs...)
}

// Removes the files handed to replies under the folder of a profile that no longer run: all of a room that is gone, and those of a reply
// of a room that lives that neither runs, nor is being stopped, nor was lost, the reply being handed its files now aside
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
				Msg("The files handed to the replies of a room were left in place, as the room could not be read")
			continue
		}
		running, err := store.Tasks(ctx, id, room.Running, room.Stopping, room.Indeterminate)
		if err != nil {
			log.Debug().Str("room", id).Err(err).
				Msg("The files handed to the replies of a room were left in place, as its replies could not be read")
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

// Removes a folder of files handed to replies, what can't be removed told in the log
func gone(dir string) {
	if err := os.RemoveAll(dir); err != nil {
		log.Debug().Str("path", dir).Err(err).Msg("Files handed to a reply of a room that no longer runs could not be removed")
	}
}

// Writes the bytes as a file of the folder, owner only, under the name the room keeps for it as far as a file system takes it, numbered
// where a file handed before took it; the path written. Names are told apart whatever their case, as some file systems tell none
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

// The name of a file as every file system takes it: what Windows keeps out of a name and what is no part of a line of text underscores, no
// dot or space at its end, no name Windows keeps for a device, at most the bytes a name takes with its ending kept; file when nothing is
// left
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
	if base, _, _ := strings.Cut(safe, "."); reserved[strings.ToUpper(strings.TrimSpace(base))] {
		safe = "_" + safe
	}
	if strings.Trim(safe, "._ ") == "" {
		return "file"
	}
	return safe
}

// Failure to write the files handed to a reply, said so a person can act on it
func unwritten(dir string, err error) error {
	return fmt.Errorf("The files handed to a reply of a room can't be written in %s: %s Check that the disk has space and that your user "+
		"may write there.", dir, strs.Sentence(err.Error()))
}
