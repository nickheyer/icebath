// Package hatch makes a pet from a description: an image model draws first looks, then draws the picked look again as a strip of poses
// for each state. Each strip is cut into frames, the frames go on one scale and one baseline, and the petdex sheet is composed and
// checked.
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
	// parallel is the limit for pictures drawn at once, attempts the tries per row, and minFilled the fewest rows a pet needs.
	parallel  = 4
	attempts  = 3
	minFilled = 6
)

// required has the rows that every pet needs.
var required = []string{"idle", "running-right", "waving"}

// Draw draws one picture from the prompt, kept to the reference picture when one is given, in the requested shape, square or landscape.
// It honours the context, so a stopped hatch ends immediately.
type Draw func(ctx context.Context, prompt string, from []byte, aspect string) ([]byte, error)

// Square and Landscape are the picture shapes that a hatch requests.
const (
	Square    = "square"
	Landscape = "landscape"
)

// Look is a first look: its number among the requested looks, its keyed picture as PNG, and its original drawing with the flat background
// as PNG, the source of the moves. Err says why it was not drawn.
type Look struct {
	Index int
	PNG   []byte
	Drawn []byte
	Err   error
}

// Strip drawn for a pet that looks around: nine poses from looking up, clockwise, to looking down, which give the sixteen ways it looks
// with the seven between down and up mirrored
var lookStrip = RowSpec{State: "looking", Row: -1, Frames: 9}

// FramesOf returns the frame count in a state's strip, and zero when no strip is drawn for the state.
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

// stateWords has each row's state in a user's words.
var stateWords = map[string]string{"idle": "resting", "running-right": "walking right", "running-left": "walking left", "waving": "waving",
	"jumping": "jumping", "failed": "sad", "waiting": "waiting", "running": "working", "review": "reviewing", "looking": "looking around",
	"look-1-8": "looking around", "look-9-16": "looking around"}

// Words returns a row's state in a user's words, such as "walking right" for running-right.
func Words(state string) string {
	if words, ok := stateWords[state]; ok {
		return words
	}
	return state
}

// Steps returns the rows that a hatch counts one by one: every sheet row, running-left mirrored among them, and the looking poses' strip
// when the pet looks around.
func Steps(looking bool) int {
	if looking {
		return len(RowSpecs) + 1
	}
	return len(RowSpecs)
}

// Pictures returns the fewest and most pictures that a hatch with the first looks draws: the looks, then every row except the mirrored
// row, and the looking poses' strip when the pet looks around, each row once at the fewest and three times at the most.
func Pictures(looks int, looking bool) (least, most int) {
	rows := Steps(looking) - 1
	return looks + rows, looks + rows*attempts
}

// Looks draws the first looks for the described pet, four at a time, each slightly different from the others, and passes each look to
// done when it arrives with its background keyed out. Looks that skip reports were drawn before are not drawn again. It returns the drawn
// looks in their order, and an error in words when no look could be drawn.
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

// keyed returns a drawn picture with its flat background keyed out and no key color left in clear pixels, and the original picture, both
// as PNG regardless of the format that the service returned.
func keyed(data []byte) ([]byte, []byte, error) {
	img, err := decode(data)
	if err != nil {
		return nil, nil, fmt.Errorf("The image service returned a picture that can't be read: %v", err)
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

// How far a hatch got: a row drawn or given up on, with its state, the rows done and of how many. The sheet being put together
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

// Hatch draws a pet's rows kept to the picked look, four at a time with three tries each, the first two cut strictly and the last
// leniently. The given rows were drawn before and are not drawn again, and each new row is passed to row when it arrives. Running left
// is running right mirrored, and the resting row falls back to the look itself. A pet that looks around gets its sixteen looking poses
// from one strip of nine and the look itself as its neutral frame, or the first layout with a warning when that strip could not be drawn.
// Then every frame goes on one scale and baseline, and the sheet is composed and checked. It returns the sheet, the check's result, and
// an error in words when the drawn rows can't make a pet.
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
		return nil, AtlasValidation{}, fmt.Errorf("The picked look can't be read: %v", err)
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
		looking, lost = false, "The looking poses could not be drawn, so the pet does not look around."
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
		return nil, validation, errors.New("The sheet can't be used. " + strings.Join(validation.Errors, " "))
	}
	var missing []string
	for _, state := range required {
		if !slices.Contains(validation.FilledStates, state) {
			missing = append(missing, Words(state))
		}
	}
	if len(missing) > 0 {
		return nil, validation, fmt.Errorf("The %s moves could not be drawn, and every pet needs them", strings.Join(missing, ", "))
	}
	if len(validation.FilledStates) < minFilled {
		return nil, validation, fmt.Errorf("Only %d of %d rows of moves could be drawn", len(validation.FilledStates), len(layout(looking)))
	}
	return sheet, validation, nil
}

// drawRow draws a row's strip and cuts it into frames, with three tries at most: the first two cut strictly, the last leniently.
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

// Words a user can act on for what an image service said when it refused, matched by the words it used, alpha's advice
var hints = []struct {
	needles []string
	message string
}{
	{[]string{"moderation_blocked", "safety system", "content policy", "content_policy"},
		"The image service refused the description: its safety filter rejects brand characters and real people. Describe an original pet."},
	{[]string{"api key", "unauthorized", "401", "auth"}, "The image service rejected its key. Check the service's key in /images."},
	{[]string{"rate limit", "429"}, "The image service is limiting how fast it draws. Wait a moment and try again."},
}

// Explain returns what an image service's failure means for the user: advice for a refusal it is known for, otherwise the first line of
// its message. A line over explainMost characters keeps its first sentence, and then its first words up to the limit, never part of a
// word.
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

// explainMost is the character limit for an image service's message in a hatch's failure.
const explainMost = 200
