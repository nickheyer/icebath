// Package hatch makes a pet from words: first looks drawn by an image model, the look picked drawn again as a strip of poses for each
// state, each strip cut into frames, the frames put on one scale and one baseline, and the sheet of petdex composed and checked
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
)

const (
	// Pictures drawn at once, tries of each row, and the rows a pet needs at least
	parallel  = 4
	attempts  = 3
	minFilled = 6
)

// Rows a pet can't do without
var required = []string{"idle", "running-right", "waving"}

// Draws one picture: from the prompt, held to the picture handed when there is one, in the shape asked for, square or landscape. Honours
// the context, so a hatch stopped ends at once
type Draw func(ctx context.Context, prompt string, from []byte, aspect string) ([]byte, error)

// Shapes of the pictures a hatch asks for
const (
	Square    = "square"
	Landscape = "landscape"
)

// A first look drawn: its place among those asked for, and its picture with the background keyed out as PNG; or why it was not drawn
type Look struct {
	Index int
	PNG   []byte
	Err   error
}

// Strip drawn for a pet that looks around: nine poses from looking up, clockwise, to looking down, which give the sixteen ways it looks
// with the seven between down and up mirrored
var lookStrip = RowSpec{State: "looking", Row: -1, Frames: 9}

// Rows a hatch draws one by one: every row of the sheet, running-left mirrored among them, and the strip of the ways the pet looks when it
// looks around
func Steps(looking bool) int {
	if looking {
		return len(RowSpecs) + 1
	}
	return len(RowSpecs)
}

// Pictures drawn in all for a hatch of so many first looks: the looks, then every row but the one mirrored, and the strip of the ways the
// pet looks when it looks around, once each and at most three times each
func Pictures(looks int, looking bool) (least, most int) {
	rows := Steps(looking) - 1
	return looks + rows, looks + rows*attempts
}

// Draws the first looks of a pet the words describe, four at a time, each a little different from the others, handing each to done as
// it comes with its background keyed out; those skip says were drawn before are not drawn again. The looks drawn, in their order, and an
// error in words when none could be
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
			look.PNG, err = keyed(data)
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

// Runs the work for every item, four at a time, until all ran or the context ended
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

// Picture with a flat background keyed out and nothing of the key left in clear pixels, as PNG
func keyed(data []byte) ([]byte, error) {
	img, err := decode(data)
	if err != nil {
		return nil, fmt.Errorf("the picture drawn does not read: %w", err)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, ClearTransparentRGB(RemoveBackground(img, nil, keyThreshold))); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// How far a hatch got: a row drawn or given up on, with its state, the rows done and of how many; the sheet being put together
type Step struct {
	Kind        string
	State       string
	Done, Total int
	// The row was given up on after every try, with the last reason
	Failed error
}

// Kinds of step
const (
	StepRow     = "row"
	StepCompose = "compose"
)

// Draws the rows of a pet held to the look picked, four at a time and each tried three times, the first two cut strictly and the last
// leniently; rows handed in were drawn before and are not drawn again, and each row drawn is handed to row as it comes. Running left is
// running right mirrored, the pet at rest falls back to the look itself; a pet that looks around gets the sixteen ways it looks from one
// strip of nine and the look itself as its neutral frame, or the first layout with a warning when that strip could not be drawn. Then
// every frame goes on one scale and baseline and the sheet is composed and checked. The sheet, what its check found, and an error in words
// when the pet can't be made of what was drawn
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
		return nil, AtlasValidation{}, fmt.Errorf("the look picked does not read: %w", err)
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
		looking, lost = false, "the ways it looks could not be drawn, so it keeps still at rest"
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
		return nil, validation, fmt.Errorf("the sheet made of the rows can't be used: %s", strings.Join(validation.Errors, "; "))
	}
	var missing []string
	for _, state := range required {
		if !slices.Contains(validation.FilledStates, state) {
			missing = append(missing, state)
		}
	}
	if len(missing) > 0 {
		return nil, validation, fmt.Errorf("the rows %s could not be drawn, and a pet needs them", strings.Join(missing, ", "))
	}
	if len(validation.FilledStates) < minFilled {
		return nil, validation, fmt.Errorf("only %d of %d rows could be drawn", len(validation.FilledStates), len(layout(looking)))
	}
	return sheet, validation, nil
}

// Draws the strip of a row and cuts it into frames, three times at most: the first two cut strictly, the last leniently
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

// The error given most often, the first of them winning a tie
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

// Words a person can act on for what an image service said when it refused, matched by the words it used, alpha's advice
var hints = []struct {
	needles []string
	message string
}{
	{[]string{"moderation_blocked", "safety system", "content policy", "content_policy"},
		"The image service refused the description: its safety filter turns down characters of brands and real people. Describe a pet of your own."},
	{[]string{"api key", "unauthorized", "401", "auth"}, "The image service turned down its key. Check the key of the service in /images."},
	{[]string{"rate limit", "429"}, "The image service is limiting how fast it draws. Wait a moment and try again."},
}

// What an image service's failure means for a person: advice for a refusal it is known for, else the first line of what it said, cut
// to 200 characters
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
	if runes := []rune(first); len(runes) > 200 {
		first = string(runes[:200])
	}
	return first
}
