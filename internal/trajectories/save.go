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

// Default JSONL filenames for saved session trajectories.
const (
	Samples  = "trajectory_samples.jsonl"
	Failures = "failed_trajectories.jsonl"
)

// Folder returns the absolute directory where profile trajectories are saved.
func Folder(cfg *config.Config) string {
	return cfg.GetPath(trajectoriesconfig.Folder)
}

// Saving reports whether trajectory saving is enabled for cfg.
func Saving(cfg *config.Config) bool {
	return cfg.GetBool(trajectoriesconfig.Save)
}

// Turn exports transcript as a masked ShareGPT trajectory entry and appends it to Samples or Failures.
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

// Append appends line to path under an advisory file lock, creating the parent directory and file with owner-only permissions.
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

// Kept returns all trajectory files for the profile: session logs, compressed outputs, and plugin files.
func (t *Trajectories) Kept(cfg *config.Config) []File {
	dir := Folder(cfg)
	var out []File
	for _, own := range []File{
		{Path: filepath.Join(dir, Samples), Title: "Completed sessions", Kind: KindTurns, Name: "sessions/" + Samples},
		{Path: filepath.Join(dir, Failures), Title: "Incomplete sessions", Kind: KindFailed, Name: "sessions/" + Failures},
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

// Listed describes a trajectory file with its size, line count, and modification time.
type Listed struct {
	File
	Size     int64
	Lines    int64
	Modified time.Time
}

// List stats file and counts its JSONL lines; returns false if the file is missing.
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

// Size returns the total byte size of all trajectory files for cfg.
func (t *Trajectories) Size(cfg *config.Config) int64 {
	var total int64
	for _, file := range t.Kept(cfg) {
		if info, err := os.Stat(file.Path); err == nil {
			total += info.Size()
		}
	}
	return total
}

// Upload redacts secrets from a profile trajectory file and uploads it to the user's Hugging Face dataset.
func (t *Trajectories) Upload(ctx context.Context, cfg *config.Config, path string, public bool, token string) (string, bool, error) {
	path = filepath.Clean(fsx.ExpandHome(strings.TrimSpace(path)))
	// Snapshot Kept once so concurrent Turn writes cannot shift file ordering.
	kept := t.Kept(cfg)
	i := slices.IndexFunc(kept, func(f File) bool { return f.Path == path })
	if i < 0 {
		return "", false, fmt.Errorf("%s is not a trajectory file for this profile. View files on the Trajectories screen.", path)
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
			return "", false, errors.New("Upload aborted because a line in the file is not valid JSON, so secrets cannot be safely masked. " +
				"Fix the file and retry.")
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
