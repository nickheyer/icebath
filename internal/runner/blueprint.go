package runner

// Automation a person fills in and schedules: a job's schedule and prompt with slots in braces, such as {time} or {topic}, that the person
// gives values for
type Blueprint struct {
	Key, Title, Description string
	// Heading the blueprint is listed under, such as daily or weekly
	Category string
	// Schedule and prompt of the job, with the slots in braces
	Schedule, Prompt string
	Slots            []Slot
	// Where the job delivers when the person picks nothing else, and the skills it loads
	Deliver string
	Skills  []string
	// Plugin that offers it, empty for icebath's own
	Plugin string
}

// Kinds of slot of a blueprint
const (
	// A time of day, HH:MM on a 24 hour clock
	SlotTime = "time"
	// One of the options
	SlotChoice = "enum"
	// Free text
	SlotText = "text"
	// Days of the week: everyday, weekdays, weekends or one day
	SlotDays = "weekdays"
)

// One value a person gives a blueprint
type Slot struct {
	Name, Kind, Label string
	Default           string
	Options           []string
	Optional          bool
	Help              string
	// Only the options are taken, for a choice
	Strict bool
}
