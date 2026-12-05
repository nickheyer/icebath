package speech

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	speechpackages "github.com/nickheyer/icebath/v2/internal/speech/packages"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Folders a Homebrew or hand built ffmpeg sits in that a program started from a desktop may not have on its PATH
var localBins = []string{"/opt/homebrew/bin", "/usr/local/bin"}

// Program of the name in the local folders, otherwise on PATH, otherwise in the package store, installed now when the profile allows
// installs on first use. Empty when there is none
func (j *Job) program(ctx context.Context, name, pkg string) string {
	for _, dir := range localBins {
		if candidate := filepath.Join(dir, name); fsx.Executable(candidate) {
			return candidate
		}
	}
	if pkg == "" {
		return j.Which(name)
	}
	found := j.Speech.packages.Program(ctx, j.Config, pkg, name, true)
	// The call may install it, which the readings of how services stand then look for again
	j.Speech.forget()
	return found
}

// ffmpeg of this machine, empty when there is none
func (j *Job) FFmpeg(ctx context.Context) string {
	return j.program(ctx, "ffmpeg", speechpackages.FFmpeg)
}

// ffprobe beside ffmpeg, otherwise of this machine, empty when there is none
func (j *Job) FFprobe(ctx context.Context) string {
	if ffmpeg := j.FFmpeg(ctx); ffmpeg != "" {
		beside := filepath.Join(filepath.Dir(ffmpeg), "ffprobe"+filepath.Ext(ffmpeg))
		if fsx.Executable(beside) {
			return beside
		}
	}
	return j.program(ctx, "ffprobe", "")
}

// Runs a helper program with its output captured in the environment given, such as a job's Environ, this machine's variables alone when
// nil as Capture takes them: an error naming it for a failure, a non-zero exit or a time out
func Run(ctx context.Context, argv []string, timeout time.Duration, env []string) (*terminal.Captured, error) {
	captured, err := terminal.Capture(ctx, argv, timeout, env)
	switch {
	case errors.Is(err, terminal.ErrTimedOut):
		return nil, fmt.Errorf("%s timed out after %d seconds", strings.Join(argv, " "), int(timeout.Seconds()))
	case errors.Is(err, exec.ErrNotFound), errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("%s is not installed or not on PATH: %w", argv[0], err)
	case err != nil:
		return nil, err
	}
	return captured, captured.Err(argv)
}

// What a failed helper said, its error output first, then its output, otherwise the error itself
func Detail(captured *terminal.Captured, err error) string {
	if exited, ok := errors.AsType[*terminal.ExitError](err); ok {
		if detail := strings.TrimSpace(exited.Stderr); detail != "" {
			return detail
		}
	}
	if captured != nil {
		for _, text := range []string{captured.Stderr, captured.Stdout} {
			if detail := strings.TrimSpace(text); detail != "" {
				return detail
			}
		}
	}
	return err.Error()
}

// Raw little endian PCM in a RIFF WAV
func WAV(pcm []byte, rate, channels, width int) []byte {
	align := channels * width
	var b bytes.Buffer
	b.WriteString("RIFF")
	binary.Write(&b, binary.LittleEndian, uint32(36+len(pcm)))
	b.WriteString("WAVEfmt ")
	binary.Write(&b, binary.LittleEndian, uint32(16))
	binary.Write(&b, binary.LittleEndian, uint16(1))
	binary.Write(&b, binary.LittleEndian, uint16(channels))
	binary.Write(&b, binary.LittleEndian, uint32(rate))
	binary.Write(&b, binary.LittleEndian, uint32(rate*align))
	binary.Write(&b, binary.LittleEndian, uint16(align))
	binary.Write(&b, binary.LittleEndian, uint16(width*8))
	b.WriteString("data")
	binary.Write(&b, binary.LittleEndian, uint32(len(pcm)))
	b.Write(pcm)
	return b.Bytes()
}

// Header and frames of a PCM WAV
type Wave struct {
	Channels, Width, Rate int
	Frames                []byte
}

// PCM WAV a file holds, extensible headers of plain PCM included
func ReadWave(path string) (*Wave, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseWave(data)
}

func ParseWave(data []byte) (*Wave, error) {
	if len(data) < 12 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return nil, errors.New("not a WAVE file")
	}
	end := min(len(data), 8+int(binary.LittleEndian.Uint32(data[4:8])))
	var w Wave
	formatRead := false
	for at := 12; at+8 <= end; {
		name, size := string(data[at:at+4]), int(binary.LittleEndian.Uint32(data[at+4:at+8]))
		body := data[at+8 : min(end, at+8+size)]
		switch name {
		case "fmt ":
			if len(body) < 16 {
				return nil, io.ErrUnexpectedEOF
			}
			tag := binary.LittleEndian.Uint16(body[0:2])
			if tag != 1 && tag != 0xFFFE {
				return nil, fmt.Errorf("unknown WAVE format %d", tag)
			}
			w.Channels, w.Rate = int(binary.LittleEndian.Uint16(body[2:4])), int(binary.LittleEndian.Uint32(body[4:8]))
			w.Width = (int(binary.LittleEndian.Uint16(body[14:16])) + 7) / 8
			if w.Width == 0 || w.Channels == 0 {
				return nil, errors.New("bad WAVE sample width or channel count")
			}
			formatRead = true
		case "data":
			if !formatRead {
				return nil, errors.New("WAVE data chunk before its fmt chunk")
			}
			frame := w.Channels * w.Width
			w.Frames = body[:min(len(body), size/frame*frame)]
			return &w, nil
		}
		at += 8 + size + size%2
	}
	return nil, errors.New("WAVE fmt chunk and/or data chunk missing")
}

// Container of audio bytes by their magic, empty when they match none
func Container(head []byte) string {
	switch {
	case len(head) >= 8 && string(head[4:8]) == "ftyp":
		if len(head) >= 12 {
			if brand := strings.ToLower(string(head[8:12])); brand == "m4a " || brand == "m4b " {
				return "m4a"
			}
		}
		return "mp4"
	case bytes.HasPrefix(head, []byte("OggS")):
		return "ogg"
	case bytes.HasPrefix(head, []byte("fLaC")):
		return "flac"
	case bytes.HasPrefix(head, []byte("ID3")):
		return "mp3"
	case len(head) >= 12 && string(head[:4]) == "RIFF" && string(head[8:12]) == "WAVE":
		return "wav"
	case len(head) >= 2 && head[0] == 0xFF && head[1]&0xE0 == 0xE0:
		if head[1]&0xF6 == 0xF0 {
			return "aac"
		}
		return "mp3"
	case bytes.HasPrefix(head, []byte{0x1a, 0x45, 0xdf, 0xa3}):
		return "webm"
	}
	return ""
}

// Container of a file by its first bytes
func sniff(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	head := make([]byte, 12)
	n, _ := f.Read(head)
	return Container(head[:n])
}

// Arguments of the voip tuned mono Opus encode
var opusArgs = []string{"-acodec", "libopus", "-ac", "1", "-b:a", "48k", "-vbr", "on", "-application", "voip", "-compression_level", "10"}

// Encodes audio ffmpeg reads into voip tuned Ogg Opus at the path, in place when it is the source. Empty when ffmpeg is missing or fails
func (j *Job) Opus(ctx context.Context, source, output string) string {
	ffmpeg := j.FFmpeg(ctx)
	if ffmpeg == "" {
		return ""
	}
	work := output
	inPlace := absolute(source) == absolute(output)
	if inPlace {
		work = output + ".tmp.ogg"
	}
	argv := append(append([]string{ffmpeg, "-v", "error", "-y", "-i", source}, opusArgs...), "-f", "ogg", work)
	captured, err := Run(ctx, argv, 30*time.Second, j.Environ(nil))
	if err != nil {
		os.Remove(work)
		log.Warn().Msgf("An ffmpeg Ogg/Opus transcode failed for %s: %s", source, strs.Head(Detail(captured, err), 500))
		return ""
	}
	if info, err := os.Stat(work); err != nil || info.Size() == 0 {
		os.Remove(work)
		return ""
	}
	if inPlace {
		if err := os.Rename(work, output); err != nil {
			os.Remove(work)
			return ""
		}
	}
	return output
}

// A kind of file chat apps play as a voice message
type voiceNote struct {
	// Media type of such a file, and the arguments that have ffmpeg make one of other sound
	mime string
	args []string
	// Whether the first bytes of a file say it is one already
	holds func(head []byte) bool
}

// The kinds of voice message ffmpeg makes, by how the names of their files end: Opus in Ogg tuned for speech, AAC in MPEG-4, and narrow
// band AMR, which takes an ffmpeg built with the encoder for it
var voiceNotes = map[string]voiceNote{
	"ogg": {mime: "audio/ogg", args: append(slices.Clone(opusArgs), "-f", "ogg"), holds: func(head []byte) bool {
		return bytes.HasPrefix(head, []byte("OggS")) && bytes.Contains(head, []byte("OpusHead"))
	}},
	"m4a": {mime: "audio/mp4", args: []string{"-vn", "-ac", "1", "-c:a", "aac", "-b:a", "64k", "-movflags", "+faststart", "-f", "ipod"},
		holds: func(head []byte) bool { return len(head) >= 8 && string(head[4:8]) == "ftyp" }},
	"amr": {mime: "audio/amr", args: []string{"-vn", "-ac", "1", "-ar", "8000", "-c:a", "libopencore_amrnb", "-b:a", "12.2k", "-f", "amr"},
		holds: func(head []byte) bool { return bytes.HasPrefix(head, []byte("#!AMR\n")) }},
}

// Media type of the kind of voice message whose files end so, empty for a kind ffmpeg makes none of
func VoiceNoteType(format string) string {
	return voiceNotes[Normal(strings.TrimPrefix(format, "."))].mime
}

// The recording as a file of the kind a chat app plays as a voice message, the kind named by how such a file ends: the file itself when
// it holds that already, otherwise one made of it in the job's scratch folder, which is the caller's to delete. False where ffmpeg makes
// none of the kind, is missing, or fails
func (j *Job) VoiceNote(ctx context.Context, source, format string) (string, bool) {
	format = Normal(strings.TrimPrefix(format, "."))
	note, known := voiceNotes[format]
	if !known {
		return "", false
	}
	f, err := os.Open(source)
	if err != nil {
		return "", false
	}
	head := make([]byte, 64)
	n, _ := io.ReadFull(f, head)
	f.Close()
	if note.holds(head[:n]) {
		return source, true
	}
	ffmpeg := j.FFmpeg(ctx)
	if ffmpeg == "" {
		return "", false
	}
	made, err := os.CreateTemp(j.Scratch(), "voice-*."+format)
	if err != nil {
		return "", false
	}
	made.Close()
	argv := append(append([]string{ffmpeg, "-v", "error", "-y", "-i", source}, note.args...), made.Name())
	captured, err := Run(ctx, argv, time.Minute, j.Environ(nil))
	if err != nil {
		os.Remove(made.Name())
		log.Warn().Msgf("A voice message could not be created from %s with ffmpeg: %s", source, strs.Head(Detail(captured, err), 500))
		return "", false
	}
	if info, err := os.Stat(made.Name()); err != nil || info.Size() == 0 {
		os.Remove(made.Name())
		return "", false
	}
	return made.Name(), true
}

// Path made absolute, as it is when that fails
func absolute(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return path
}

// Path a native engine writes WAV to before it becomes the requested container
func WAVPath(output string) string {
	if strings.HasSuffix(output, ".wav") {
		return output
	}
	return strings.TrimSuffix(output, filepath.Ext(output)) + ".wav"
}

// Moves the WAV an engine wrote into the requested container, converted with ffmpeg, renamed as it is without one
func (j *Job) FromWAV(ctx context.Context, wav, output string) (string, error) {
	if wav == output {
		return output, nil
	}
	ffmpeg := j.FFmpeg(ctx)
	if ffmpeg == "" {
		return output, os.Rename(wav, output)
	}
	if _, err := Run(ctx, []string{ffmpeg, "-i", wav, "-y", "-loglevel", "error", output}, 30*time.Second, j.Environ(nil)); err != nil {
		return "", err
	}
	os.Remove(wav)
	return output, nil
}

// Writes WAV bytes under the path, converted with ffmpeg to the path's container and to voip Opus for .ogg, the raw WAV kept under the
// path's name without ffmpeg
func (j *Job) WriteWAV(ctx context.Context, wav []byte, output string) (string, error) {
	if strings.HasSuffix(strings.ToLower(output), ".wav") {
		return output, os.WriteFile(output, wav, 0o666)
	}
	ffmpeg := j.FFmpeg(ctx)
	if ffmpeg == "" {
		log.Warn().Msgf("ffmpeg not found, writing raw WAV to %s (extension may be misleading)", output)
		return output, os.WriteFile(output, wav, 0o666)
	}
	tmp, err := os.CreateTemp(j.Scratch(), "speech-*.wav")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(wav)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	argv := []string{ffmpeg, "-i", tmp.Name()}
	if strings.HasSuffix(strings.ToLower(output), ".ogg") {
		argv = append(argv, opusArgs...)
	}
	argv = append(argv, "-y", "-loglevel", "error", output)
	if captured, err := Run(ctx, argv, 30*time.Second, j.Environ(nil)); err != nil {
		return "", fmt.Errorf("ffmpeg conversion failed: %s", Detail(captured, err))
	}
	return output, nil
}

// Seconds of audio a file holds as ffprobe reads it, false when it can't
func (j *Job) Duration(ctx context.Context, path string) (float64, bool) {
	ffprobe := j.FFprobe(ctx)
	if ffprobe == "" {
		return 0, false
	}
	captured, err := Run(ctx, []string{ffprobe, "-v", "error", "-show_entries", "format=duration", "-of", "default=noprint_wrappers=1:nokey=1", path},
		30*time.Second, j.Environ(nil))
	if err != nil {
		return 0, false
	}
	seconds, err := strconv.ParseFloat(strings.TrimSpace(captured.Stdout), 64)
	return seconds, err == nil
}
