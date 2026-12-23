package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Suggestion represents a proposed scheduled job from the starter catalog or agent.
type Suggestion struct {
	ID          string `json:"id"`
	Key         string `json:"key,omitempty"`
	Title       string `json:"title"`
	Description string `json:"description"`
	// Source is "catalog" or "agent".
	Source    string    `json:"source"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at,omitzero"`
	// Job template fields applied if accepted.
	Schedule string   `json:"schedule"`
	Prompt   string   `json:"prompt"`
	Skills   []string `json:"skills,omitempty"`
	Deliver  string   `json:"deliver,omitempty"`
	Name     string   `json:"name,omitempty"`
	// JobID records the created job ID once accepted.
	JobID string `json:"job_id,omitempty"`
}

// Suggestion status constants.
const (
	Pending   = "pending"
	Accepted  = "accepted"
	Dismissed = "dismissed"
)

func (s *Store) suggestions() string { return filepath.Join(s.dir, "suggestions.json") }

// maxPending caps the pending suggestions: past it, new ones wait until some are accepted or dismissed.
const maxPending = 5

// Suggestions loads stored suggestions. A profile that never stored any is offered the catalog starters. Afterwards starters are added only
// by Catalog, so clearing an accepted one does not bring it back on its own.
func (s *Store) Suggestions() ([]*Suggestion, error) {
	data, err := os.ReadFile(s.suggestions())
	var out []*Suggestion
	switch {
	case errors.Is(err, os.ErrNotExist):
		return starters(), nil
	case err != nil:
		return nil, err
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("Failed to parse suggestions file %s: %w.", s.suggestions(), err)
	}
	return out, nil
}

// pending counts the pending suggestions in all.
func pending(all []*Suggestion) int {
	n := 0
	for _, g := range all {
		if g.Status == Pending {
			n++
		}
	}
	return n
}

// Catalog adds the catalog starters not yet offered, accepted, or dismissed to the pending suggestions, while fewer than maxPending are
// pending, and returns the ones added.
func (s *Store) Catalog(ctx context.Context) ([]*Suggestion, error) {
	var added []*Suggestion
	err := s.changeSuggestions(ctx, func(all []*Suggestion) ([]*Suggestion, error) {
		added = nil
		for _, starter := range starters() {
			if pending(all) >= maxPending {
				break
			}
			if slices.ContainsFunc(all, func(g *Suggestion) bool { return g.Key == starter.Key }) {
				continue
			}
			starter.CreatedAt = time.Now()
			all, added = append(all, starter), append(added, starter)
		}
		return all, nil
	})
	return added, err
}

// ClearSuggestions removes accepted suggestion records, whose jobs exist now, and returns how many it removed. Dismissed records stay so
// they are not offered again.
func (s *Store) ClearSuggestions(ctx context.Context) (int, error) {
	cleared := 0
	err := s.changeSuggestions(ctx, func(all []*Suggestion) ([]*Suggestion, error) {
		kept := slices.DeleteFunc(all, func(g *Suggestion) bool { return g.Status == Accepted })
		cleared = len(all) - len(kept)
		return kept, nil
	})
	return cleared, err
}

// starters builds pending suggestions from default catalog blueprints.
func starters() []*Suggestion {
	var out []*Suggestion
	for _, key := range []string{"morning-brief", "important-mail", "weekly-review", "workday-start"} {
		b, err := blueprint(catalog, key)
		if err != nil {
			continue
		}
		schedule, prompt, err := fill(b, nil)
		if err != nil {
			continue
		}
		out = append(out, &Suggestion{ID: "catalog:" + key, Key: "catalog:" + key, Title: b.Title, Description: b.Description, Source: "catalog",
			Status: Pending, Schedule: schedule, Prompt: prompt, Skills: b.Skills, Deliver: b.Deliver, Name: b.Title})
	}
	return out
}

// changeSuggestions locks, loads, mutates, and saves suggestions.json.
func (s *Store) changeSuggestions(ctx context.Context, change func(all []*Suggestion) ([]*Suggestion, error)) error {
	return s.Change(ctx, func(jobs []*Job) ([]*Job, error) {
		all, err := s.Suggestions()
		if err != nil {
			return nil, err
		}
		if all, err = change(all); err != nil {
			return nil, err
		}
		data, err := json.MarshalIndent(all, "", "  ")
		if err != nil {
			return nil, err
		}
		return jobs, fsx.Replace(s.suggestions(), data, 0o600)
	})
}

// Suggest validates and stores a new agent-proposed job suggestion.
func (s *Store) Suggest(ctx context.Context, suggestion Suggestion) (*Suggestion, error) {
	suggestion.ID, suggestion.Status, suggestion.Source = strs.Random(8), Pending, "agent"
	suggestion.CreatedAt = time.Now()
	if strings.TrimSpace(suggestion.Title) == "" || strings.TrimSpace(suggestion.Prompt) == "" || strings.TrimSpace(suggestion.Schedule) == "" {
		return nil, errors.New("Suggestion requires a title, prompt, and schedule.")
	}
	if _, err := ParseSchedule(suggestion.Schedule, time.Now()); err != nil {
		return nil, err
	}
	if problem := Scan(suggestion.Prompt); problem != "" {
		return nil, errors.New(problem)
	}
	err := s.changeSuggestions(ctx, func(all []*Suggestion) ([]*Suggestion, error) {
		for _, g := range all {
			if g.Status == Pending && strings.EqualFold(g.Title, suggestion.Title) {
				return nil, fmt.Errorf("A pending suggestion named %q already exists.", g.Title)
			}
		}
		if pending(all) >= maxPending {
			return nil, fmt.Errorf("There are already %d pending suggestions. Ask the user to accept or dismiss some before suggesting more.",
				maxPending)
		}
		return append(all, &suggestion), nil
	})
	return &suggestion, err
}

// Answer updates a pending suggestion's status to accepted or dismissed.
func (s *Store) Answer(ctx context.Context, id, status, job string) (*Suggestion, error) {
	var out *Suggestion
	err := s.changeSuggestions(ctx, func(all []*Suggestion) ([]*Suggestion, error) {
		for _, g := range all {
			if g.ID == id {
				if g.Status != Pending {
					return nil, fmt.Errorf("Suggestion %q was already %s.", g.Title, g.Status)
				}
				g.Status, g.JobID, out = status, job, g
				return all, nil
			}
		}
		return nil, fmt.Errorf("Suggestion %q not found.", id)
	})
	return out, err
}

// Accept creates a scheduled job from suggestion id and marks the suggestion accepted. origin, when set, is the chat that accepted it, so
// the job delivers its results back there; author, when set, is the chat user who accepted it from the chat app whose tool surface is
// place, whose limits the job keeps (Job.Author). A job the profile's external scheduler could not register yet is saved and returned
// with that error, as Create returns it.
func (s *Scheduler) Accept(ctx context.Context, cfg *config.Config, id string, origin *runner.Origin, author *tools.Author,
	place string) (*Job, error) {
	store := storeOf(cfg)
	all, err := store.Suggestions()
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(all, func(g *Suggestion) bool { return g.ID == id })
	if i < 0 {
		return nil, fmt.Errorf("Suggestion %q not found.", id)
	}
	g := all[i]
	if g.Status != Pending {
		return nil, fmt.Errorf("Suggestion %q was already %s.", g.Title, g.Status)
	}
	name, deliver := strs.Filled(g.Name, g.Title), strs.Filled(g.Deliver, runner.FromOrigin)
	job, err := s.Create(ctx, cfg, Spec{Name: &name, Prompt: &g.Prompt, Schedule: &g.Schedule, Skills: &g.Skills, Deliver: &deliver,
		FromSuggestion: g.ID, Origin: origin, Author: author, Place: place})
	if job == nil {
		return nil, err
	}
	// A job its external scheduler could not register yet is saved all the same, so the suggestion is answered and is not accepted twice.
	if _, answered := store.Answer(ctx, id, Accepted, job.ID); answered != nil {
		return job, answered
	}
	s.raise(cfg, job.ID)
	return job, err
}

// Pending returns the pending suggestions in the order they are listed.
func (s *Scheduler) Pending(cfg *config.Config) ([]*Suggestion, error) {
	all, err := storeOf(cfg).Suggestions()
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(g *Suggestion) bool { return g.Status != Pending }), nil
}

// Suggested resolves ref, a 1-based position in the pending list or a suggestion ID, to the pending suggestion it names.
func (s *Scheduler) Suggested(cfg *config.Config, ref string) (*Suggestion, error) {
	listed, err := s.Pending(cfg)
	if err != nil {
		return nil, err
	}
	ref = strings.TrimSpace(ref)
	if n, err := strconv.Atoi(ref); err == nil && n >= 1 && n <= len(listed) {
		return listed[n-1], nil
	}
	for _, g := range listed {
		if g.ID == ref || strings.EqualFold(g.Title, ref) {
			return g, nil
		}
	}
	return nil, fmt.Errorf("No pending suggestion matches %q. Run /suggestions to list them.", ref)
}

// TickWords summarizes a manual job check that started started runs.
func TickWords(started int) string {
	if started == 0 {
		return "Checked the jobs, and none was due."
	}
	return "Checked the jobs and started " + strs.Count(started, "due run") + "."
}

// Dismiss marks pending suggestion id dismissed, so it is not offered again.
func (s *Scheduler) Dismiss(ctx context.Context, cfg *config.Config, id string) (*Suggestion, error) {
	dismissed, err := storeOf(cfg).Answer(ctx, id, Dismissed, "")
	if err != nil {
		return nil, err
	}
	s.raise(cfg)
	return dismissed, nil
}

// Starters adds the catalog starters not yet offered or answered to cfg's pending suggestions and returns the ones added.
func (s *Scheduler) Starters(ctx context.Context, cfg *config.Config) ([]*Suggestion, error) {
	added, err := storeOf(cfg).Catalog(ctx)
	if err != nil {
		return nil, err
	}
	if len(added) > 0 {
		s.raise(cfg)
	}
	return added, nil
}

// ClearSuggestions removes cfg's accepted suggestion records and returns how many it removed. The pending suggestions a client lists do
// not change, so nothing is raised.
func (s *Scheduler) ClearSuggestions(ctx context.Context, cfg *config.Config) (int, error) {
	return storeOf(cfg).ClearSuggestions(ctx)
}
