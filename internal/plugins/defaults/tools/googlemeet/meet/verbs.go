package meet

import (
	"context"
	"errors"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	meetconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/config"
)

// Told contains the result of a local or peer Meet command.
type Told struct {
	Status Status
	// True if a matching call was found.
	Found bool
	// Additional status note for the user.
	Said string
	// Target peer name. Empty targets the local host.
	Node string
}

// JoinAt joins a call locally or on the specified peer.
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
		return Told{}, errors.New("Cannot start a browser locally, so the bot cannot join here. Enable browser tools or specify a peer.")
	}
	st, said, err := m.Join(cfg, joining)
	if err != nil {
		return Told{}, err
	}
	if st.Mode == meetconfig.Speak && cfg.GetString(meetconfig.VoiceRoute) == meetconfig.Device {
		if missing := DeviceMissing(ctx); missing != "" {
			said = strings.TrimSpace(said + " " + missing + " Speaking through the call page in the meantime.")
		}
	}
	return Told{Status: st, Found: true, Said: said}, nil
}

// StatusAt returns the current or last call status locally or from a peer.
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

// TranscriptAt returns call transcript lines locally or from a peer.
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

// SayAt queues speech text locally or on the specified peer.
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

// LeaveAt stops the active call locally or on the specified peer.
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

// CallsAt lists saved calls locally or on the specified peer, newest first.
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
