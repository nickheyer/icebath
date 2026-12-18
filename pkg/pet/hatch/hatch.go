// Package hatch generates animated petdex sprite sheets from text prompts via an image generation function.
package hatch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/png"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"
)

const (
	// Concurrency limit, per-row retry budget, and minimum populated animation rows.
	parallel  = 4
	attempts  = 3
	minFilled = 6
)

// required lists animation states that must succeed for a valid sheet.
var required = []string{"idle", "running-right", "waving"}

// Draw generates an image from prompt (optionally conditioned on from) with the given aspect ratio.
type Draw func(ctx context.Context, prompt string, from []byte, aspect string) ([]byte, error)

// Supported aspect ratio identifiers passed to Draw.
const (
	Square    = "square"
	Landscape = "landscape"
)

// Look represents an initial concept candidate: its index, background-removed PNG, original PNG, and any generation error.
type Look struct {
	Index int
	PNG   []byte
	Drawn []byte
	Err   error
}

// lookStrip defines the 9-frame directional gaze strip (up clockwise to down; remaining 7 angles are mirrored).
var lookStrip = RowSpec{State: "looking", Row: -1, Frames: 9}

// FramesOf returns the expected frame count for state, or 0 if state has no generated strip.
func FramesOf(state string) int {
	if state == lookStrip.State {
		return lookStrip.Frames
	}
	for _, spec := range append(slices.Clone(RowSpecs), LookSpecs...) {
		if spec.State == state {
			return spec.Frames
		}
	}
	return 0
}

// stateWords maps internal row state names to user-facing labels, built on first use.
var stateWords = sync.OnceValue(func() map[string]string {
	return map[string]string{"idle": "resting", "running-right": "walking right", "running-left": "walking left", "waving": "waving",
		"jumping": "jumping", "failed": "sad", "waiting": "waiting", "running": "working", "review": "reviewing",
		"looking": "looking around", "look-1-8": "looking around", "look-9-16": "looking around"}
})

// Words returns the user-facing label for state.
func Words(state string) string {
	if words, ok := stateWords()[state]; ok {
		return words
	}
	return state
}

// Steps returns the total number of animation row steps tracked during a hatch.
func Steps(looking bool) int {
	if looking {
		return len(RowSpecs) + 1
	}
	return len(RowSpecs)
}

// Pictures returns the minimum and maximum Draw calls required for looks initial candidates and optional directional looking.
func Pictures(looks int, looking bool) (least, most int) {
	rows := Steps(looking) - 1
	return looks + rows, looks + rows*attempts
}

// Looks generates up to n initial concept images in parallel (skipping indices where skip returns true),
// invoking done for each result and returning ordered successes or a user-facing error if all fail.
func Looks(ctx context.Context, draw Draw, concept, style string, n int, skip func(i int) bool, done func(look Look)) ([]Look, error) {
	var indices []int
	for i := range max(n, 1) {
		if skip == nil || !skip(i) {
			indices = append(indices, i)
		}
	}
	var mu sync.Mutex
	var looks []Look
	var failures []error
	each(ctx, indices, func(i int) {
		variation := BaseVariations[i%len(BaseVariations)]
		look := Look{Index: i}
		data, err := draw(ctx, BuildBasePrompt(concept, style, variation), nil, Square)
		if err == nil {
			look.PNG, look.Drawn, err = keyed(data)
		}
		look.Err = err
		mu.Lock()
		if err != nil {
			failures = append(failures, err)
		} else {
			looks = append(looks, look)
		}
		mu.Unlock()
		if done != nil {
			done(look)
		}
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	slices.SortFunc(looks, func(a, b Look) int { return a.Index - b.Index })
	if len(looks) == 0 && len(failures) > 0 {
		return nil, errors.New(Explain(mostCommon(failures)))
	}
	return looks, nil
}

// each runs work across items with up to parallel concurrent goroutines until completion or context cancellation.
func each(ctx context.Context, items []int, work func(item int)) {
	slots := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for _, item := range items {
		if ctx.Err() != nil {
			break
		}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-slots }()
			work(item)
		}()
	}
	wg.Wait()
}

// keyed decodes raw image bytes and returns both the background-removed PNG and the original PNG.
func keyed(data []byte) ([]byte, []byte, error) {
	img, err := decode(data)
	if err != nil {
		return nil, nil, fmt.Errorf("image service returned an unreadable image: %v", err)
	}
	var cut, drawn bytes.Buffer
	if err := png.Encode(&cut, ClearTransparentRGB(RemoveBackground(img, nil, keyThreshold))); err != nil {
		return nil, nil, err
	}
	if err := png.Encode(&drawn, img); err != nil {
		return nil, nil, err
	}
	return cut.Bytes(), drawn.Bytes(), nil
}

// Step reports progress for an individual animation row or final sheet composition.
type Step struct {
	Kind        string
	State       string
	Done, Total int
	// Final error after all retry attempts for this row failed.
	Failed error
}

// Step kind constants.
const (
	StepRow     = "row"
	StepCompose = "compose"
)

// Hatch generates missing animation rows from base in parallel, normalizes and composes the sprite sheet,
// and validates the resulting atlas. Pre-populated drawn rows are reused; running-left mirrors running-right.
func Hatch(ctx context.Context, draw Draw, base []byte, style string, looking bool, drawn map[string][]*image.NRGBA, row func(state string,
	frames []*image.NRGBA), progress func(step Step)) (*image.NRGBA, AtlasValidation, error) {
	if progress == nil {
		progress = func(Step) {}
	}
	var mu sync.Mutex
	frames := map[string][]*image.NRGBA{}
	for state, f := range drawn {
		frames[state] = f
	}
	specs := slices.Clone(RowSpecs)
	if looking {
		specs = append(specs, lookStrip)
	}
	total := len(specs)
	done := len(frames)
	var lacking []int
	for i, spec := range specs {
		if spec.State != "running-left" && len(frames[spec.State]) == 0 {
			lacking = append(lacking, i)
		}
	}
	each(ctx, lacking, func(i int) {
		spec := specs[i]
		got, err := drawRow(ctx, draw, spec, base, style)
		if ctx.Err() != nil {
			return
		}
		mu.Lock()
		done++
		step := Step{Kind: StepRow, State: spec.State, Done: done, Total: total, Failed: err}
		if err == nil {
			frames[spec.State] = got
		}
		mu.Unlock()
		if err == nil && row != nil {
			row(spec.State, got)
		}
		progress(step)
	})
	if err := ctx.Err(); err != nil {
		return nil, AtlasValidation{}, err
	}
	if right := frames["running-right"]; len(right) > 0 {
		frames["running-left"] = MirrorFrames(right)
		progress(Step{Kind: StepRow, State: "running-left", Done: total, Total: total})
	}
	front, err := SingleFrame(base, false)
	if err != nil {
		return nil, AtlasValidation{}, fmt.Errorf("selected base image cannot be read: %v", err)
	}
	if len(frames["idle"]) == 0 {
		frames["idle"] = []*image.NRGBA{front}
	}
	var lost string
	if strip := frames[lookStrip.State]; looking && len(strip) == lookStrip.Frames {
		ways := append([]*image.NRGBA{}, strip...)
		for d := lookStrip.Frames - 2; d >= 1; d-- {
			ways = append(ways, flipLeftRight(strip[d]))
		}
		frames[LookSpecs[0].State], frames[LookSpecs[1].State] = ways[:LookSpecs[0].Frames], ways[LookSpecs[0].Frames:]
		frames[neutralState] = []*image.NRGBA{front}
	} else if looking {
		looking, lost = false, "Look-around poses failed to generate; directional looking is disabled."
	}
	progress(Step{Kind: StepCompose})
	var ordered []StateFrames
	for _, spec := range append(layout(looking), RowSpec{State: neutralState}) {
		if f := frames[spec.State]; len(f) > 0 {
			ordered = append(ordered, StateFrames{State: spec.State, Frames: f})
		}
	}
	sheet := ComposeAtlas(NormalizeCells(ordered, normalizePad), looking)
	validation := ValidateAtlas(sheet)
	if lost != "" {
		validation.Warnings = append(validation.Warnings, lost)
	}
	if !validation.OK {
		return nil, validation, errors.New("Generated sprite sheet is invalid. " + strings.Join(validation.Errors, " "))
	}
	var missing []string
	for _, state := range required {
		if !slices.Contains(validation.FilledStates, state) {
			missing = append(missing, Words(state))
		}
	}
	if len(missing) > 0 {
		return nil, validation, fmt.Errorf("missing required animations: %s", strings.Join(missing, ", "))
	}
	if len(validation.FilledStates) < minFilled {
		return nil, validation, fmt.Errorf("only %d of %d animation rows succeeded", len(validation.FilledStates), len(layout(looking)))
	}
	return sheet, validation, nil
}

// drawRow generates and slices a strip for spec, using Strict extraction first and Lenient on the final retry.
func drawRow(ctx context.Context, draw Draw, spec RowSpec, base []byte, style string) ([]*image.NRGBA, error) {
	var last error
	for attempt := range attempts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		strip, err := draw(ctx, BuildRowPrompt(spec.State, spec.Frames, style), base, Landscape)
		if err != nil {
			last = err
			continue
		}
		method := Lenient
		if attempt < attempts-1 {
			method = Strict
		}
		frames, err := ExtractStripFrames(strip, spec.Frames, method, false)
		if err == nil {
			return frames, nil
		}
		last = err
	}
	return nil, last
}

// mostCommon returns the most frequent error. In a tie, the earliest error wins.
func mostCommon(errs []error) error {
	counts := map[string]int{}
	for _, err := range errs {
		counts[err.Error()]++
	}
	best, most := errs[0], 0
	for _, err := range errs {
		if counts[err.Error()] > most {
			best, most = err, counts[err.Error()]
		}
	}
	return best
}

// hints maps common image-service error substrings to actionable user messages.
var hints = []struct {
	needles []string
	message string
}{
	{[]string{"moderation_blocked", "safety system", "content policy", "content_policy"},
		"Image service rejected the prompt due to safety filters (brand characters and real people are blocked). Describe an original pet."},
	{[]string{"api key", "unauthorized", "401", "auth"}, "Image service rejected the API key. Check your key in /images."},
	{[]string{"rate limit", "429"}, "Image service rate limit reached. Wait a moment and try again."},
}

// Explain formats an image-service error into a concise, actionable user message capped at explainMost characters.
func Explain(err error) string {
	text := err.Error()
	low := strings.ToLower(text)
	for _, hint := range hints {
		for _, needle := range hint.needles {
			if strings.Contains(low, needle) {
				return hint.message
			}
		}
	}
	first, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	if utf8.RuneCountInString(first) <= explainMost {
		return first
	}
	if sentence, _, found := strings.Cut(first, ". "); found && utf8.RuneCountInString(sentence) < explainMost {
		return sentence + "."
	}
	words := strings.Fields(first)
	for len(words) > 1 && utf8.RuneCountInString(strings.Join(words, " ")) > explainMost {
		words = words[:len(words)-1]
	}
	return strings.Join(words, " ")
}

// explainMost limits the length of user-facing error summaries from Explain.
const explainMost = 200
