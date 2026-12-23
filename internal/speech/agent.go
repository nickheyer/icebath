package speech

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// HereSurface is the surface of the sessions voice mode on this computer's own microphone and speakers writes to.
const HereSurface = "voice-here"

// Conversant is the ability of a registrant that runs sessions. Voice mode starts sessions with it, follows the replies they write,
// and sends them what the user said.
type Conversant interface {
	// Start creates a session in cfg's profile, recorded under surface, and returns its ID.
	Start(ctx context.Context, cfg *config.Config, surface string) (string, error)
	// Follow streams the events of session as they happen, without its history, and first loads the session into this process. The
	// channel closes when ctx ends or the session leaves this process.
	Follow(ctx context.Context, session string) (<-chan Reply, error)
	// Converse sends said to session as AgentService.Send sends a voice message from the client whose identity ctx carries.
	Converse(ctx context.Context, session string, said Utterance) error
}

// Utterance is one message voice mode sends to a session.
type Utterance struct {
	// Text is what the user said
	Text string
	// Surface is what the conversation names itself with, recorded on the session it writes to
	Surface string
	// Interrupted marks words the user said by talking over the session's spoken reply, which the session tells the model
	Interrupted bool
	// Heard is the part of the interrupted spoken reply the user had heard when they cut in, which the session tells the model too
	Heard string
}

// Reply is one event of a session that voice mode follows.
type Reply struct {
	// Delta is new reply text, and Restart drops the reply text so far because the agent writes it again
	Delta   string
	Restart bool
	// Message is the text of an assistant message that is complete, and Interim marks one that tool calls follow
	Message string
	Interim bool
	// Turn marks the start of one reply, and Unasked one that no message of a person started
	Turn, Unasked bool
	// Busy and Idle mark when the session starts and stops working
	Busy, Idle bool
	// Stopped marks a reply that was stopped before it finished
	Stopped bool
	// Continued is the session that takes over from this one after compaction
	Continued string
}

// Conversant returns the registered agent voice mode talks to, or false when no registrant runs sessions.
func (s *Speech) Conversant() (Conversant, bool) {
	for _, registrant := range s.all() {
		if agent, ok := registrant.(Conversant); ok {
			return agent, true
		}
	}
	return nil, false
}
