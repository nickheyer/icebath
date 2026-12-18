package tools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
	"golang.org/x/image/draw"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	"github.com/nickheyer/icebath/v2/internal/images"
	cuconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/cua"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Minimum pixel dimension accepted by vision providers.
	minImageSide = 8
	// Maximum label length included inline before truncating and spilling the full element list to disk.
	maxLabel = 120
	// Maximum number of files retained per cache directory.
	maxCacheFiles = 20
	// Maximum image dimension sent to auxiliary vision models.
	maxVisionSide = 1456
)

const (
	// Summary header prefix and unchanged-screen marker parsed by ReadSummary.
	captureLead   = "capture mode="
	unchangedNote = "screen unchanged since the previous capture"
)

// lazyRegexp returns an accessor that compiles expr on first use and returns the same regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Patterns matching capture summary lines for ReadSummary.
var (
	summaryHead    = lazyRegexp(`^` + captureLead + `(\S*) (\d+)x(\d+)(?: app=(.*?))?(?: window='(.*)')?$`)
	summaryCount   = lazyRegexp(`^([\d,]+) interactable elements?:$`)
	summaryElement = lazyRegexp(`^  #(\d+) (.*?) '(.*)' @ `)
)

// Screen summarizes a captured window, its dimensions, element list, and unchanged status.
type Screen struct {
	Mode      string    `json:"mode"`
	App       string    `json:"app"`
	Title     string    `json:"window_title"`
	Width     int       `json:"width"`
	Height    int       `json:"height"`
	Total     int       `json:"total_elements"`
	Elements  []Control `json:"elements"`
	Unchanged bool      `json:"screen_unchanged"`
}

// Control summarizes an interactable element from a capture.
type Control struct {
	Index int    `json:"index"`
	Role  string `json:"role"`
	Label string `json:"label"`
}

// ReadSummary parses a Screen summary from capture text output, returning false if not present.
func ReadSummary(text string) (Screen, bool) {
	var s Screen
	found := false
	head, count, element := summaryHead(), summaryCount(), summaryElement()
	for line := range strings.SplitSeq(text, "\n") {
		if !found {
			if m := head.FindStringSubmatch(line); m != nil {
				found = true
				s.Mode, s.App, s.Title = m[1], m[4], m[5]
				s.Width, _ = strconv.Atoi(m[2])
				s.Height, _ = strconv.Atoi(m[3])
			}
			continue
		}
		if m := count.FindStringSubmatch(line); m != nil {
			s.Total, _ = strconv.Atoi(strings.ReplaceAll(m[1], ",", ""))
		} else if m := element.FindStringSubmatch(line); m != nil {
			index, _ := strconv.Atoi(m[1])
			s.Elements = append(s.Elements, Control{Index: index, Role: m[2], Label: m[3]})
		} else if strings.HasPrefix(line, "  ("+unchangedNote) {
			s.Unchanged = true
		}
	}
	return s, found
}

const visionPrompt = "Describe what is visible in this desktop application screenshot in concise but specific terms. Mention the app name and window " +
	"title if visible, the overall layout, any labelled buttons, menus or text fields, and any prominent text content the user would need to know " +
	"about. Do not invent details that are not actually visible.\n\nAX/SOM index for cross-reference:\n"

// format determines the screenshot MIME type and file extension.
func format(c *cua.Capture) (string, string) {
	mime := c.Mime
	if mime == "" {
		mime = "image/png"
		if strings.HasPrefix(c.Image, "/9j/") {
			mime = "image/jpeg"
		}
	}
	if strings.EqualFold(mime, "image/jpeg") {
		return mime, ".jpg"
	}
	return mime, ".png"
}

func unknownBounds(b [4]int) bool { return b == [4]int{} }

// element formats a cua.Element for JSON output with label truncation.
func element(e cua.Element) map[string]any {
	out := map[string]any{"index": e.Index, "role": e.Role, "label": strs.Head(e.Label, maxLabel), "app": e.App, "bounds": nil}
	if !unknownBounds(e.Bounds) {
		out["bounds"] = e.Bounds[:]
	}
	if utf8.RuneCountInString(e.Label) > maxLabel {
		out["label_truncated"] = true
	}
	return out
}

// lines formats up to most element summary lines, truncating labels at 60 characters.
func lines(elements []cua.Element, most int) []string {
	var out []string
	for i, e := range elements {
		if i >= most {
			out = append(out, fmt.Sprintf("  ... +%d more (call capture with app= to narrow)", len(elements)-most))
			break
		}
		line := fmt.Sprintf("  #%d %s '%s' ", e.Index, e.Role, strs.Clip(strings.ReplaceAll(e.Label, "\n", " "), 60))
		if unknownBounds(e.Bounds) {
			line += "@ bounds-unknown (click by element index)"
		} else {
			line += fmt.Sprintf("@ (%d, %d, %d, %d)", e.Bounds[0], e.Bounds[1], e.Bounds[2], e.Bounds[3])
		}
		if e.App != "" {
			line += " [" + e.App + "]"
		}
		out = append(out, line)
	}
	return out
}

// boundsHint computes the DPI scale factor and a coordinate note when element bounds exceed image dimensions by >5%.
func boundsHint(elements []cua.Element, width, height int) (float64, string) {
	if len(elements) == 0 || width <= 0 || height <= 0 {
		return 0, ""
	}
	maxX, maxY := 0, 0
	for _, e := range elements {
		maxX, maxY = max(maxX, e.Bounds[0]+e.Bounds[2]), max(maxY, e.Bounds[1]+e.Bounds[3])
	}
	if float64(maxX) <= float64(width)*1.05 && float64(maxY) <= float64(height)*1.05 {
		return 0, ""
	}
	note := fmt.Sprintf("element bounds are in native desktop coordinates (extend to ~%dx%d), NOT screenshot pixels (%dx%d). coordinate= clicks "+
		"expect the native space. Derive click points from element bounds, or scale screenshot positions up accordingly", maxX, maxY, width, height)
	return math.Round(max(float64(maxX)/float64(width), float64(maxY)/float64(height))*100) / 100, note
}

// pyFloat formats f in Python float style, keeping a trailing .0 for whole numbers.
func pyFloat(f float64) string {
	text := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.ContainsAny(text, ".e") {
		text += ".0"
	}
	return text
}

// view contains the formatted capture summary, JSON fields, and optional media attachment.
type view struct {
	summary string
	fields  map[string]any
	media   *sessionsv1.Media
}

// render attaches any screenshot media to tc and returns the text or JSON response.
func (v *view) render(tc *tools.Call) string {
	if v.media != nil {
		tc.Media = append(tc.Media, v.media)
		return v.summary
	}
	return tools.JSON(v.fields)
}

// respond formats a capture into a view, omitting repeated screenshots or routing through auxiliary vision when needed.
func (r *registrant) respond(ctx context.Context, tc *tools.Call, device string, c *cua.Capture, most int) *view {
	cfg := tc.Env.Config
	visible := c.Elements[:min(most, len(c.Elements))]
	var raw []byte
	width, height := c.Width, c.Height
	if c.Image != "" {
		if decoded, err := base64.StdEncoding.DecodeString(c.Image); err == nil {
			raw = decoded
			if w, h, err := images.Size(decoded, ""); err == nil && w > 0 && h > 0 {
				width, height = w, h
			}
		}
	}
	scale, boundsNote := boundsHint(visible, width, height)
	lost := len(c.Elements) > len(visible) || slices.ContainsFunc(visible, func(e cua.Element) bool { return utf8.RuneCountInString(e.Label) > maxLabel })
	tooSmall := raw != nil && min(width, height) < minImageSide
	withImage := c.Image != "" && c.Mode != "ax" && !tooSmall
	capped := c.AXMax > 0 && len(c.Elements) >= c.AXMax
	elementsFile, screenshotPath := "", ""
	if lost {
		elementsFile = r.spillElements(cfg, tc.Env, c)
	}
	if withImage {
		screenshotPath = r.persist(cfg, tc.Env, c)
	}
	var notes []string
	if boundsNote != "" {
		if scale != 0 {
			boundsNote += fmt.Sprintf(". The estimated scale is ~%sx, so a screenshot position times %s is about the native coordinate", pyFloat(scale),
				pyFloat(scale))
		}
		notes = append(notes, boundsNote)
	}
	if screenshotPath != "" {
		notes = append(notes, "shareable screenshot saved to "+screenshotPath)
	}
	if c.Note != "" {
		notes = append(notes, c.Note)
	}
	if elementsFile != "" {
		full := "full "
		if capped {
			full = ""
		}
		notes = append(notes, full+"element tree with untruncated labels saved to "+elementsFile+". Read it with read_file or search_files if you need "+
			"dropped label text or elements beyond the cap")
	}
	if capped {
		notes = append(notes, fmt.Sprintf("accessibility walk capped at %d elements. Pass app= to narrow it", c.AXMax))
	}
	head := fmt.Sprintf(captureLead+"%s %dx%d", c.Mode, width, height)
	if c.App != "" {
		head += " app=" + c.App
	}
	if c.Title != "" {
		head += " window='" + c.Title + "'"
	}
	summary := []string{head, strs.Count(len(c.Elements), "interactable element") + ":"}
	for _, n := range notes {
		summary = append(summary, "  ("+n+")")
	}
	summary = append(summary, lines(visible, 40)...)
	if tooSmall {
		summary = append(summary, fmt.Sprintf("  (screenshot omitted: %dx%d is below the %dx%d provider minimum)", width, height, minImageSide, minImageSide))
	}
	elements := make([]any, len(visible))
	for i, e := range visible {
		elements[i] = element(e)
	}
	fields := map[string]any{"mode": c.Mode, "width": width, "height": height, "app": c.App, "window_title": c.Title, "elements": elements,
		"total_elements": len(c.Elements)}
	for key, value := range map[string]string{"elements_file": elementsFile, "screenshot_path": screenshotPath} {
		if value != "" {
			fields[key] = value
		}
	}
	if scale != 0 {
		fields["bounds_scale"] = scale
	}
	if truncated := len(c.Elements) - len(visible); truncated != 0 {
		fields["truncated_elements"] = truncated
	}
	mime, _ := format(c)
	unchanged := withImage && tc.SessionID != "" && r.unchanged(cfg, tc.SessionID, device, digest(c), [2]string{c.App, c.Title})
	// Attach a display thumbnail for new captures.
	if withImage && !unchanged {
		if small, kind := tools.Thumbnail(raw); small != nil {
			tc.Display = generation.DataURL(kind, small)
		}
	}
	switch {
	case unchanged:
		summary = append(summary, "  ("+unchangedNote+", so the image is omitted to save context. The previous capture's screenshot or analysis "+
			"still shows the current state. Element indices below are fresh and remain the preferred way to act.)")
		fields["screen_unchanged"] = true
	case withImage && (tc.Env.Aux == nil || tc.Env.Aux.NativeImages(ctx)):
		return &view{summary: strings.Join(summary, "\n"), fields: fields, media: &sessionsv1.Media{MimeType: mime, Data: raw}}
	case withImage:
		if analysis := r.describe(ctx, tc, raw, c, strings.Join(summary, "\n")); analysis != "" {
			fields["summary"], fields["vision_analysis"], fields["vision_analysis_routed_via"] = strings.Join(summary, "\n"), analysis, "auxiliary.vision"
			return &view{summary: strings.Join(summary, "\n"), fields: fields}
		}
		summary = append(summary, "  (vision unavailable: the auxiliary vision model could not be reached, so the screenshot is omitted. Element-index "+
			"actions still work, so drive via the element list above.)")
		fields["vision_unavailable"] = true
	}
	if truncated := len(c.Elements) - len(visible); truncated != 0 {
		summary = append(summary, fmt.Sprintf("  (response truncated to %d of %d elements. The full tree is in elements_file. Read it with read_file "+
			"or search_files, or pass app= to narrow scope)", len(visible), len(c.Elements)))
	}
	fields["summary"] = strings.Join(summary, "\n")
	return &view{summary: fields["summary"].(string), fields: fields}
}

// digest returns a SHA-256 hex digest identifying the screenshot MIME type and image payload.
func digest(c *cua.Capture) string {
	sum := sha256.Sum256([]byte(c.Mime + ":" + c.Image))
	return hex.EncodeToString(sum[:])
}

// cacheFile prepares a 0700 cache subdirectory, prunes old matching files, and returns a new file path.
func cacheFile(cfg *config.Config, sub, name, pattern string) (string, error) {
	dir := filepath.Join(cfg.ProfileDir(cfg.Profile()), filepath.FromSlash(sub))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	os.Chmod(dir, 0o700)
	if pattern != "" {
		prune(dir, pattern, maxCacheFiles)
	}
	return filepath.Join(dir, name), nil
}

// prune deletes the oldest files matching pattern so at most limit-1 remain.
func prune(dir, pattern string, limit int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type stamped struct {
		path string
		at   int64
	}
	var files []stamped
	for _, e := range entries {
		if !tools.Glob(e.Name(), pattern) {
			continue
		}
		info, err := e.Info()
		if err != nil {
			return
		}
		files = append(files, stamped{filepath.Join(dir, e.Name()), info.ModTime().UnixNano()})
	}
	slices.SortStableFunc(files, func(a, b stamped) int { return int(a.at - b.at) })
	for _, f := range files[:max(0, len(files)-(limit-1))] {
		if err := os.Remove(f.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return
		}
	}
}

// visible maps a host cache path to the path visible to the session.
func visible(env *tools.Env, path string) string {
	if env.Visible != nil {
		return env.Visible(path)
	}
	return path
}

// Folder under the profile that keeps shareable capture screenshots, and the file name prefix shared by every capture, which the
// gateway mender (computeruse/gateway) recognizes too.
const (
	captureDir    = cuconfig.CaptureDir
	capturePrefix = cuconfig.CapturePrefix
)

// persist saves a copy of the capture screenshot to the profile image cache and returns its visible path.
func (r *registrant) persist(cfg *config.Config, env *tools.Env, c *cua.Capture) string {
	_, ext := format(c)
	path, err := cacheFile(cfg, captureDir, capturePrefix+strs.Random(16)+ext, capturePrefix+"*.*")
	if err == nil {
		var raw []byte
		if raw, err = base64.StdEncoding.DecodeString(c.Image); err == nil {
			err = os.WriteFile(path, raw, 0o600)
		}
	}
	if err != nil {
		log.Debug().Msgf("computer_use: screenshot persistence failed: %v", err)
		return ""
	}
	return visible(env, path)
}

// spillElements writes the full element list to a JSON cache file and returns its visible path.
func (r *registrant) spillElements(cfg *config.Config, env *tools.Env, c *cua.Capture) string {
	elements := make([]map[string]any, len(c.Elements))
	for i, e := range c.Elements {
		elements[i] = map[string]any{"index": e.Index, "role": e.Role, "label": e.Label, "bounds": e.Bounds[:], "app": e.App}
	}
	path, err := cacheFile(cfg, "cache/computer_use", "elements_"+strs.Random(16)+".json", "elements_*.json")
	if err == nil {
		var text []byte
		if text, err = json.MarshalIndent(map[string]any{"app": c.App, "window_title": c.Title, "total_elements": len(c.Elements), "elements": elements},
			"", " "); err == nil {
			err = os.WriteFile(path, text, 0o600)
		}
	}
	if err != nil {
		log.Debug().Msgf("computer_use: element spill failed: %v", err)
		return ""
	}
	return visible(env, path)
}

// shrink downscales raw to fit maxVisionSide and returns coordinate scaling instructions if resized. The capture is read through the
// guarded images reader, which contains a panicking decoder and refuses images past images.MaxPixels.
func shrink(raw []byte, ext string) ([]byte, string) {
	kind := images.Sniff(raw)
	img, err := images.Decode(raw, kind)
	if err != nil {
		log.Debug().Msgf("computer_use: vision downscale skipped: decode capture image: %v", err)
		return raw, ""
	}
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	if max(w, h) <= maxVisionSide {
		return raw, ""
	}
	ratio := float64(maxVisionSide) / float64(max(w, h))
	nw, nh := max(1, int(math.Round(float64(w)*ratio))), max(1, int(math.Round(float64(h)*ratio)))
	small := image.NewNRGBA(image.Rect(0, 0, nw, nh))
	scaler := draw.Interpolator(draw.CatmullRom)
	// A GIF frame decodes onto a full-color canvas, so it is named here to keep the nearest-neighbor scaling of paletted images.
	if _, paletted := img.(*image.Paletted); paletted || kind == "image/gif" {
		scaler = draw.NearestNeighbor
	}
	scaler.Scale(small, small.Bounds(), img, img.Bounds(), draw.Src, nil)
	var buf bytes.Buffer
	if ext == ".jpg" {
		err = jpeg.Encode(&buf, small, &jpeg.Options{Quality: 75})
	} else {
		err = png.Encode(&buf, small)
	}
	if err != nil {
		log.Debug().Msgf("computer_use: vision downscale skipped: %v", err)
		return raw, ""
	}
	fx, fy := float64(w)/float64(nw), float64(h)/float64(nh)
	clause := fmt.Sprintf("multiply any coordinates you report by %.2f to map back to the real screen.", fx)
	if fmt.Sprintf("%.2f", fx) != fmt.Sprintf("%.2f", fy) {
		clause = fmt.Sprintf("multiply any x coordinates you report by %.2f and any y coordinates by %.2f to map back to the real screen.", fx, fy)
	}
	return buf.Bytes(), fmt.Sprintf("Screenshot downscaled from %dx%d to %dx%d for vision. %s", w, h, nw, nh, strs.Capital(clause))
}

// describe sends the screenshot to the auxiliary vision model and returns its text description.
func (r *registrant) describe(ctx context.Context, tc *tools.Call, raw []byte, c *cua.Capture, summary string) string {
	if raw == nil || tc.Env.Aux == nil {
		return ""
	}
	mime, ext := format(c)
	raw, note := shrink(raw, ext)
	prompt := visionPrompt + summary
	if note != "" {
		prompt += "\n\nNote: " + note
	}
	temperature := auxiliary.VisionTemperature(tc.Env.Config)
	analysis, err := tc.Env.Aux.Complete(ctx, auxiliary.Request{Task: auxiliaryconfig.Vision, Messages: auxiliary.Prompt("", prompt,
		&sessionsv1.Media{MimeType: mime, Data: raw}), Temperature: &temperature})
	if err != nil {
		log.Warn().Msgf("computer_use: auxiliary.vision pre-analysis failed: %v", err)
		return ""
	}
	return strings.TrimSpace(analysis)
}
