package app

import (
	tea "charm.land/bubbletea/v2"

	vaultv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/vault/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// toKeychain and toFile are the vault key destinations that MoveKeyRequest.To accepts
const (
	toKeychain = "keychain"
	toFile     = "file"
)

// keyPage opens the vault key page: a sentence about where the key is kept, then the moves to the keychain or to a file. Each move first
// asks a question that explains what happens to the key
func (p *page) keyPage() tea.Cmd {
	t := p.kit.Env.Theme
	var moves []string
	var view *cards.List
	view = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Vault key",
		Glyph:   t.Glyphs.Keys,
		Key:     Screen + ":" + KeyOf,
		Context: cards.HubContext,
		Primary: "hub.use",
		// The key's location is one line over the rows, so no row moves
		Intro:   func() []string { return p.keyState() },
		Columns: []render.Column{{}},
		Rows: func() [][]string {
			moves = p.moves()
			rows := make([][]string, len(moves))
			for i, to := range moves {
				rows[i] = []string{moveTitle(to)}
			}
			return rows
		},
		Detail: func(i int) []string { return p.moveDetail(moves[i]) },
		Facts:  func(int) []render.Fact { return p.keyFacts() },
		Empty:  func() string { return tui.Waiting(p.loaded, p.err, "") },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(moves) {
				return nil
			}
			return []wm.Hint{{Action: "hub.use", Label: "move"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				to := moves[i]
				l.Confirm(p.moveQuestion(to), func() tea.Cmd { return p.moveKey(to) })
				return nil
			},
		},
	})
	view.ToggleDetail()
	p.watch(view)
	return p.hub.Push(view)
}

// moves returns the moves open to the key from its current place: to the keychain from a file, to a file from the keychain or while the
// keychain still has a copy, and either way before a key exists
func (p *page) moves() []string {
	key := p.state.GetKey()
	var moves []string
	if key.GetStorage() != "keychain" && (key.GetStorage() != "none" || key.GetConfigured() != "keychain") {
		moves = append(moves, toKeychain)
	}
	if key.GetStorage() == "keychain" || key.GetKeychainLeft() != "" || key.GetStorage() == "none" && key.GetConfigured() == "keychain" {
		moves = append(moves, toFile)
	}
	return moves
}

// moveTitle returns the row title for a key move
func moveTitle(to string) string {
	if to == toKeychain {
		return "Move it to the keychain"
	}
	return "Move it to a file"
}

// keyState returns the first line of the vault key's page: where the key is kept.
func (p *page) keyState() []string {
	key := p.state.GetKey()
	var lines []string
	switch {
	case key.GetStorage() == "file":
		lines = append(lines, "Kept in a file beside the vault.")
	case key.GetStorage() == "keychain":
		lines = append(lines, "Stored in this computer's keychain.")
	case key.GetConfigured() == "keychain":
		lines = append(lines, "Created in this computer's keychain when you save the first item.")
	default:
		lines = append(lines, "When you save your first item, icebath creates the key in a file beside the vault.")
	}
	return lines
}

// moveDetail returns the line under a move's row: what the move does. The key's current place is in its facts.
func (p *page) moveDetail(to string) []string {
	if to == toKeychain {
		return []string{"After the move, profile backups will include the vault but not its key."}
	}
	return []string{"Store the key with the vault so you can use both when you move the profile to another computer."}
}

// keyFacts returns where the vault key is now: its file, its keychain entry and account, and the system keychain.
func (p *page) keyFacts() []render.Fact {
	key := p.state.GetKey()
	file, entry := "", key.GetService()
	if key.GetStorage() == "file" {
		file = key.GetPath()
	}
	if entry != "" && key.GetAccount() != "" {
		entry += ", account " + key.GetAccount()
	}
	return []render.Fact{{Label: "File", Value: file}, {Label: "Keychain entry", Value: entry}, {Label: "System keychain", Value: key.GetKeychain()}}
}

// moveQuestion returns the question before a key move, which explains what happens to the key
func (p *page) moveQuestion(to string) cards.Question {
	if p.state.GetKey().GetStorage() == "none" {
		if to == toKeychain {
			return cards.Question{Text: "Use this computer's keychain for the vault key when you save your first item?", Verb: "Use keychain"}
		}
		return cards.Question{Text: "Store the key in a file beside the vault when you save your first item?", Verb: "Use file"}
	}
	if to == toKeychain {
		return cards.Question{Text: "Move the vault key to this computer's keychain? The key file is deleted once the keychain copy opens " +
			"the vault.", Verb: "Move"}
	}
	return cards.Question{Text: "Move the vault key to a file beside the vault? The keychain entry is deleted once the file opens the vault.", Verb: "Move"}
}

// moveKey moves the vault key and reports where the key is after the move
func (p *page) moveKey(to string) tea.Cmd {
	return p.change("Moving the vault key...", func() (string, error) {
		key, err := p.service.MoveKey(p.kit.Env.Ctx, &vaultv1.MoveKeyRequest{Profile: p.profile, To: to})
		switch {
		case err != nil:
			return "", err
		case key.GetStorage() == "none" && to == toKeychain:
			return "The vault key is created in this computer's keychain when you save the first item.", nil
		case key.GetStorage() == "none":
			return "When you save your first item, icebath will create the key in a file beside the vault.", nil
		case key.GetKeychainLeft() != "":
			return "The key is now in a file, but a copy remains in the keychain. Repeat the move when the keychain is available to remove that copy.", nil
		case to == toKeychain:
			return "The vault key is now in this computer's keychain.", nil
		}
		return "The vault key is in a file beside the vault now.", nil
	})
}
