package runner

// Blueprint defines a user-configurable automation template with brace-delimited placeholders (such as {time} or {topic}) in its
// schedule and prompt.
type Blueprint struct {
	Key, Title, Description string
	// Category is the listing group, such as daily or weekly.
	Category string
	// Schedule and Prompt define the job template with {slot} placeholders.
	Schedule, Prompt string
	Slots            []Slot
	// Deliver is the default delivery target, and Skills lists the skills loaded by the job.
	Deliver string
	Skills  []string
	// Plugin identifies the providing plugin, or empty for built-in blueprints.
	Plugin string
}

// Blueprint slot types.
const (
	// SlotTime expects a 24-hour HH:MM time of day.
	SlotTime = "time"
	// SlotChoice expects one of the defined options.
	SlotChoice = "enum"
	// SlotText expects free-form text.
	SlotText = "text"
	// SlotDays expects days of the week: everyday, weekdays, weekends, or a specific day.
	SlotDays = "weekdays"
)

// Slot defines a single user-configurable parameter in a Blueprint.
type Slot struct {
	Name, Kind, Label string
	Default           string
	Options           []string
	Optional          bool
	Help              string
	// Strict restricts SlotChoice inputs to the listed Options.
	Strict bool
}
