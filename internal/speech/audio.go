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
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	speechpackages "github.com/lotekrelay/icebath/v2/internal/speech/packages"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// localBins lists common Homebrew and local install paths for ffmpeg when launched outside a login shell.
var localBins = []string{"/opt/homebrew/bin", "/usr/local/bin"}

// program locates executable name in localBins, on PATH, or via the package manager (installing on first use if pkg is non-empty).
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
	// Invalidate cached survey lookups because the call may have installed the package.
	j.Speech.forget()
	return found
}

// FFmpeg returns the path to the ffmpeg executable, or empty if unavailable.
func (j *Job) FFmpeg(ctx context.Context) string {
	return j.program(ctx, "ffmpeg", speechpackages.FFmpeg)
}

// FFprobe returns the path to ffprobe (checking alongside ffmpeg first), or empty if unavailable.
func (j *Job) FFprobe(ctx context.Context) string {
	if ffmpeg := j.FFmpeg(ctx); ffmpeg != "" {
		beside := filepath.Join(filepath.Dir(ffmpeg), "ffprobe"+filepath.Ext(ffmpeg))
		if fsx.Executable(beside) {
			return beside
		}
	}
	return j.program(ctx, "ffprobe", "")
}

// Run executes argv with captured output and timeout using env (or the current environment when nil).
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

// Detail extracts the most useful diagnostic message from captured stderr/stdout or err.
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

// WAV wraps raw little-endian PCM bytes in a RIFF WAVE header.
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

// Wave stores header metadata and audio frames from a PCM WAV file.
type Wave struct {
	Channels, Width, Rate int
	Frames                []byte
}

// ReadWave reads and parses a PCM WAV file at path.
func ReadWave(path string) (*Wave, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseWave(data)
}

// ParseWave parses a PCM WAV file held in data.
func ParseWave(data []byte) (*Wave, error) {
	if len(data) < 12 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WAVE" {
		return nil, errors.New("not a WAVE file")
	}
	riffSize := uint64(binary.LittleEndian.Uint32(data[4:8]))
	end := len(data)
	if 8+riffSize < uint64(end) {
		end = int(8 + riffSize)
	}
	var w Wave
	formatRead := false
	for at := 12; at <= end-8; {
		name := string(data[at : at+4])
		rawSize := uint64(binary.LittleEndian.Uint32(data[at+4 : at+8]))
		avail := uint64(end - (at + 8))
		take := int(min(rawSize, avail))
		body := data[at+8 : at+8+take]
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
			if w.Width == 0 || w.Channels == 0 || w.Rate <= 0 {
				return nil, errors.New("bad WAVE sample width or channel count")
			}
			formatRead = true
		case "data":
			if !formatRead {
				return nil, errors.New("WAVE data chunk before its fmt chunk")
			}
			frame := w.Channels * w.Width
			w.Frames = body[:len(body)/frame*frame]
			return &w, nil
		}
		step := rawSize + rawSize%2
		if step > avail {
			break
		}
		at += 8 + int(step)
	}
	return nil, errors.New("WAVE fmt chunk and/or data chunk missing")
}

// Container detects the audio container format from leading magic bytes, or returns empty if unknown.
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

// sniff reads the leading bytes of path to detect its audio container format.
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

// opusArgs configures ffmpeg for VoIP-tuned mono Opus encoding.
var opusArgs = []string{"-acodec", "libopus", "-ac", "1", "-b:a", "48k", "-vbr", "on", "-application", "voip", "-compression_level", "10"}

// Opus transcodes source audio to Ogg Opus at output (supporting in-place conversion), returning empty if ffmpeg is missing or fails.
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
		log.Warn().Msgf("ffmpeg Ogg/Opus transcode failed for %s: %s", source, strs.Head(Detail(captured, err), 500))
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

// voiceNote describes a chat app voice-message format and how to detect or produce it.
type voiceNote struct {
	// Output MIME type and ffmpeg conversion arguments.
	mime string
	args []string
	// Reports whether leading file bytes already match this format.
	holds func(head []byte) bool
}

// voiceNotes maps voice-message extensions to Ogg Opus, MPEG-4 AAC, and narrowband AMR definitions.
var voiceNotes = sync.OnceValue(func() map[string]voiceNote {
	return map[string]voiceNote{
		"ogg": {mime: "audio/ogg", args: append(slices.Clone(opusArgs), "-f", "ogg"), holds: func(head []byte) bool {
			return bytes.HasPrefix(head, []byte("OggS")) && bytes.Contains(head, []byte("OpusHead"))
		}},
		"m4a": {mime: "audio/mp4", args: []string{"-vn", "-ac", "1", "-c:a", "aac", "-b:a", "64k", "-movflags", "+faststart", "-f", "ipod"},
			holds: func(head []byte) bool { return len(head) >= 8 && string(head[4:8]) == "ftyp" }},
		"amr": {mime: "audio/amr", args: []string{"-vn", "-ac", "1", "-ar", "8000", "-c:a", "libopencore_amrnb", "-b:a", "12.2k", "-f", "amr"},
			holds: func(head []byte) bool { return bytes.HasPrefix(head, []byte("#!AMR\n")) }},
	}
})

// VoiceNoteType returns the MIME type for a voice-message extension, or empty if unsupported.
func VoiceNoteType(format string) string {
	return voiceNotes()[Normal(strings.TrimPrefix(format, "."))].mime
}

// VoiceNote returns source directly if it already matches format, or converts it into a temporary scratch file for the caller to delete.
func (j *Job) VoiceNote(ctx context.Context, source, format string) (string, bool) {
	format = Normal(strings.TrimPrefix(format, "."))
	note, known := voiceNotes()[format]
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
		log.Warn().Msgf("ffmpeg failed to convert %s to voice message: %s", source, strs.Head(Detail(captured, err), 500))
		return "", false
	}
	if info, err := os.Stat(made.Name()); err != nil || info.Size() == 0 {
		os.Remove(made.Name())
		return "", false
	}
	return made.Name(), true
}

// absolute returns the absolute path, or path unchanged on error.
func absolute(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return path
}

// WAVPath returns the intermediate .wav path for a native engine before container conversion.
func WAVPath(output string) string {
	if strings.HasSuffix(output, ".wav") {
		return output
	}
	return strings.TrimSuffix(output, filepath.Ext(output)) + ".wav"
}

// FromWAV converts wav to output via ffmpeg, or renames it directly if ffmpeg is unavailable.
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

// WriteWAV writes wav bytes to output, converting with ffmpeg for non-.wav extensions or writing raw WAV if ffmpeg is missing.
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

// Duration probes the audio duration in seconds using ffprobe.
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
