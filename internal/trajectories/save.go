package trajectories

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/export"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	trajectoriesconfig "github.com/nickheyer/icebath/v2/internal/trajectories/config"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// Files the trajectories of sessions go to as their replies end: those that ended in an answer, and the others
const (
	Samples  = "trajectory_samples.jsonl"
	Failures = "failed_trajectories.jsonl"
)

// Folder the trajectories of the profile's sessions are saved in
func Folder(cfg *config.Config) string {
	if dir := strings.TrimSpace(cfg.GetString(trajectoriesconfig.Folder)); dir != "" {
		return filepath.Clean(fsx.ExpandHome(dir))
	}
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "trajectories")
}

// Whether the profile saves the trajectory of a session each time one of its replies ends
func Saving(cfg *config.Config) bool {
	return cfg.GetBool(trajectoriesconfig.Save)
}

// Saves the trajectory of the session as the reply that just ended leaves it: the session's messages as the ShareGPT turns training tools
// read, headed by the tools it was offered, with its model and whether the reply ended in an answer, every secret masked; added as one line
// to the samples of the profile, or its failures
func (t *Trajectories) Turn(cfg *config.Config, transcript *sessionsv1.Transcript, definitions []map[string]any, model string,
	completed bool) error {
	turns, err := export.Trajectory(transcript, definitions)
	if err != nil {
		return err
	}
	line, err := jsonx.Encode(export.Mask(export.Entry(turns, model, completed, time.Now()), export.FileMask))
	if err != nil {
		return err
	}
	name := Failures
	if completed {
		name = Samples
	}
	if err := Append(filepath.Join(Folder(cfg), name), line); err != nil {
		return err
	}
	t.mu.Lock()
	told := t.told
	t.mu.Unlock()
	if told != nil {
		told(Told{Profile: cfg.Profile(), Completed: completed, Bytes: len(line) + 1})
	}
	return nil
}

// Adds one line to a file of trajectories under the lock of the file itself, which other programs appending to it take too, so lines of
// several writers never mix; the file made the owner's alone in a folder that is too
func Append(path string, line []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	made := !fsx.Exists(path)
	f, _, err := fsx.OpenLocked(path, true)
	if err != nil {
		return err
	}
	if made {
		f.Chmod(0o600)
	}
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(append(slices.Clone(line), '\n')); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// Files of trajectories the profile keeps: the sessions saved, what the compressions wrote, then those of every feature, each once
func (t *Trajectories) Kept(cfg *config.Config) []File {
	dir := Folder(cfg)
	var out []File
	for _, own := range []File{
		{Path: filepath.Join(dir, Samples), Title: "Sessions that ended in an answer", Kind: KindTurns, Name: "sessions/" + Samples},
		{Path: filepath.Join(dir, Failures), Title: "Sessions that did not", Kind: KindFailed, Name: "sessions/" + Failures},
	} {
		if fsx.IsFile(own.Path) {
			out = append(out, own)
		}
	}
	out = append(out, t.compressed(cfg)...)
	for _, file := range t.Registry.Files(cfg) {
		if !slices.ContainsFunc(out, func(f File) bool { return f.Path == file.Path }) {
			out = append(out, file)
		}
	}
	return out
}

// A file of trajectories as a listing shows it
type Listed struct {
	File
	Size     int64
	Lines    int64
	Modified time.Time
}

// The file with its size, the trajectories it holds and when it last changed; false for one that is gone
func List(file File) (Listed, bool) {
	info, err := os.Stat(file.Path)
	if err != nil || info.IsDir() {
		return Listed{}, false
	}
	out := Listed{File: file, Size: info.Size(), Modified: info.ModTime()}
	if f, err := os.Open(file.Path); err == nil {
		reader := bufio.NewReaderSize(f, 1<<20)
		for {
			chunk, err := reader.ReadSlice('\n')
			if len(chunk) > 0 && chunk[len(chunk)-1] == '\n' {
				out.Lines++
			}
			if errors.Is(err, bufio.ErrBufferFull) {
				continue
			}
			if err != nil {
				if len(chunk) > 0 && chunk[len(chunk)-1] != '\n' {
					out.Lines++
				}
				break
			}
		}
		f.Close()
	}
	return out, true
}

// Bytes the profile's files of trajectories hold in all
func (t *Trajectories) Size(cfg *config.Config) int64 {
	var total int64
	for _, file := range t.Kept(cfg) {
		if info, err := os.Stat(file.Path); err == nil {
			total += info.Size()
		}
	}
	return total
}

// Sends a file of trajectories the profile keeps to the person's Hugging Face dataset of trajectories at the path its feature names, each
// line masked of what must not leave this computer, the profile's secrets among it; what a person is told of it, and whether it went
func (t *Trajectories) Upload(ctx context.Context, cfg *config.Config, path string, public bool, token string) (string, bool, error) {
	path = filepath.Clean(fsx.ExpandHome(strings.TrimSpace(path)))
	// The files are listed once, as a session saved meanwhile can add one ahead of the file found
	kept := t.Kept(cfg)
	i := slices.IndexFunc(kept, func(f File) bool { return f.Path == path })
	if i < 0 {
		return "", false, fmt.Errorf("%s is no file of trajectories of the profile. The files are listed on the Trajectories screen.", path)
	}
	file := kept[i]
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false, err
	}
	known := status.Secrets(cfg)
	mask := func(text string) string { return redact.Shared(text, known...) }
	var out bytes.Buffer
	for _, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		decoded, err := jsonx.Decode([]byte(line))
		if err != nil {
			return "", false, errors.New("Nothing was uploaded, because a line of the file is no JSON, so its secrets could not be masked " +
				"safely. Check the file, and upload it once every line reads.")
		}
		masked, err := jsonx.Encode(export.Mask(decoded, mask))
		if err != nil {
			return "", false, err
		}
		out.Write(masked)
		out.WriteByte('\n')
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	said, tone, err := export.Upload(ctx, export.Sending{Dataset: export.TrajectoryDataset, Path: cmp.Or(file.Name, "files/"+filepath.Base(path)),
		Summary: "add trajectories " + cmp.Or(file.Name, filepath.Base(path)), Data: out.Bytes(), Public: public,
		Token: cmp.Or(strings.TrimSpace(token), export.Token(cfg.Getenv)), Endpoint: cfg.Getenv("HF_ENDPOINT"), Client: web.Client(cfg, 0, true),
		Folder: export.Exports(cfg.ProfileDir(cfg.Profile()))})
	if err != nil {
		return "", false, err
	}
	return said, tone == sessions.ToneGood, nil
}
