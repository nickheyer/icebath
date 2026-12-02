package meet

import (
	"context"
	"errors"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	meetconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/config"
)

// What a verb tells of a call, wherever the bot sits in it
type Told struct {
	Status Status
	// A call was found
	Found bool
	// Words for the person, such as that nothing runs the bot now
	Said string
	// Peer the bot sits in the call on, empty for this computer
	Node string
}

// Asks for the call here or on the peer the node names
func (m *Meet) JoinAt(ctx context.Context, cfg *config.Config, node string, joining Invite) (Told, error) {
	target, err := m.Target(ctx, cfg, node)
	if err != nil {
		return Told{}, err
	}
	if target != nil {
		answer, err := m.JoinThere(ctx, cfg, target, joining)
		if err != nil {
			return Told{}, err
		}
		return Told{Status: answer.Status, Found: true, Said: answer.Said, Node: target.String()}, nil
	}
	if !m.browser.Launches() {
		return Told{}, errors.New("No browser can be started by this icebath, so the bot can't join here. Turn the browser tools on, or " +
			"name a peer that sits in calls.")
	}
	st, said, err := m.Join(cfg, joining)
	if err != nil {
		return Told{}, err
	}
	if st.Mode == meetconfig.Speak && cfg.GetString(meetconfig.VoiceRoute) == meetconfig.Device {
		if missing := DeviceMissing(ctx); missing != "" {
			said = strings.TrimSpace(said + " " + missing + " The bot speaks through the page of the call meanwhile.")
		}
	}
	return Told{Status: st, Found: true, Said: said}, nil
}

// How the profile's call stands here or on the peer the node names
func (m *Meet) StatusAt(ctx context.Context, cfg *config.Config, node string) (Told, error) {
	target, err := m.Target(ctx, cfg, node)
	if err != nil {
		return Told{}, err
	}
	if target != nil {
		answer, err := m.StatusThere(ctx, target)
		if err != nil {
			return Told{}, err
		}
		return Told{Status: answer.Status, Found: answer.Status.ID != "", Said: answer.Said, Node: target.String()}, nil
	}
	st, found := m.Status(cfg)
	told := Told{Status: st, Found: found}
	if found && st.State == Waiting {
		told.Said = m.unserved()
	}
	return told, nil
}

// What was said in a call here or on the peer the node names
func (m *Meet) TranscriptAt(ctx context.Context, cfg *config.Config, node, id string, last int) (Transcript, string, error) {
	target, err := m.Target(ctx, cfg, node)
	if err != nil {
		return Transcript{}, "", err
	}
	if target != nil {
		out, err := m.TranscriptThere(ctx, target, id, last)
		return out, target.String(), err
	}
	out, err := m.Transcript(cfg, id, last)
	return out, "", err
}

// Has the bot say the text in the call here or on the peer the node names
func (m *Meet) SayAt(ctx context.Context, cfg *config.Config, node, text string) (string, error) {
	target, err := m.Target(ctx, cfg, node)
	if err != nil {
		return "", err
	}
	if target != nil {
		return m.SayThere(ctx, target, text)
	}
	return m.Say(ctx, cfg, text)
}

// Has the bot leave the call here or on the peer the node names
func (m *Meet) LeaveAt(ctx context.Context, cfg *config.Config, node string) (Told, error) {
	target, err := m.Target(ctx, cfg, node)
	if err != nil {
		return Told{}, err
	}
	if target != nil {
		answer, err := m.LeaveThere(ctx, target)
		if err != nil {
			return Told{}, err
		}
		return Told{Status: answer.Status, Found: true, Said: answer.Said, Node: target.String()}, nil
	}
	st, err := m.Leave(cfg)
	if err != nil {
		return Told{}, err
	}
	return Told{Status: st, Found: true}, nil
}

// Calls kept here or on the peer the node names, newest first
func (m *Meet) CallsAt(ctx context.Context, cfg *config.Config, node string) ([]Status, string, error) {
	target, err := m.Target(ctx, cfg, node)
	if err != nil {
		return nil, "", err
	}
	if target != nil {
		kept, err := m.CallsThere(ctx, target)
		return kept, target.String(), err
	}
	return m.Calls(cfg), "", nil
}
