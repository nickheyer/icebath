package speech

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// decodeWait bounds one decode of a speech file to PCM.
const decodeWait = time.Minute

// formatName matches an audio file extension.
var formatName = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-z0-9]{1,8}$`) })

// PCM decodes an audio file held in data, of the container format names, into 16-bit little-endian mono PCM at rate with ffmpeg.
func (j *Job) PCM(ctx context.Context, data []byte, format string, rate int) ([]byte, error) {
	format = strings.ToLower(strings.TrimPrefix(format, "."))
	if !formatName().MatchString(format) {
		return nil, fmt.Errorf("%q is not an audio file extension.", format)
	}
	ffmpeg := j.FFmpeg(ctx)
	if ffmpeg == "" {
		return nil, errors.New("Speech came as " + format + " audio, and turning it into PCM needs ffmpeg, which is not installed.")
	}
	dir, err := os.MkdirTemp(j.Scratch(), "icebath-decode-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	in, out := filepath.Join(dir, "speech."+format), filepath.Join(dir, "speech.raw")
	if err := os.WriteFile(in, data, 0o600); err != nil {
		return nil, err
	}
	argv := []string{ffmpeg, "-nostdin", "-loglevel", "error", "-y", "-i", in, "-f", "s16le", "-ac", "1", "-ar", strconv.Itoa(max(1, rate)), out}
	if captured, err := Run(ctx, argv, decodeWait, j.Environ(nil)); err != nil {
		return nil, fmt.Errorf("Could not turn the %s speech into PCM: %s.", format, strings.TrimSuffix(Detail(captured, err), "."))
	}
	return os.ReadFile(out)
}

// Recorded writes 16-bit mono PCM at rate as a WAV file under the profile's scratch folder and returns its path. The scratch folder
// prunes itself, and the caller removes the file when it is done with it.
func (j *Job) Recorded(pcm []byte, rate int) (string, error) {
	file, err := os.CreateTemp(j.Scratch(), "icebath-voice-*.wav")
	if err != nil {
		return "", err
	}
	_, err = file.Write(WAV(pcm, rate, 1, 2))
	if cerr := file.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(file.Name())
		return "", err
	}
	return file.Name(), nil
}
