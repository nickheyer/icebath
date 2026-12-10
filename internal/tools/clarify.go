package tools

// Outcomes for a user clarification prompt.
const (
	// User answered or skipped every question.
	Submitted = "submitted"
	// User dismissed the prompt (prior answers are preserved).
	Cancelled = "cancelled"
	// Prompt timed out before completion (prior answers are preserved).
	TimedOut = "timed_out"
	// Prompt could not be delivered (Notice explains why).
	Undelivered = "undelivered"
)

// Question represents a single prompt item presented by Env.Clarify.
type Question struct {
	// Unique identifier within the prompt set, used as the key in Reply.Answers.
	ID   string
	Text string
	// Selectable options (recommended first), or empty for free-text input.
	Choices []string
	// Allows selecting multiple choices.
	MultiSelect bool
	// Masks typed input and prevents storing or displaying the answer in plaintext.
	Secret bool
}

// Reply contains the outcome and user responses for a clarification prompt.
type Reply struct {
	// Selected choices or typed text keyed by Question.ID. Skipped questions map to an empty slice, and unanswered questions are omitted.
	Answers map[string][]string
	Outcome string
	// Explanation for the model when Outcome is not Submitted.
	Notice string
}
