package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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

// Suggestions loads stored suggestions and ensures built-in catalog starters are present.
func (s *Store) Suggestions() ([]*Suggestion, error) {
	data, err := os.ReadFile(s.suggestions())
	var out []*Suggestion
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(data, &out); err != nil {
			return nil, fmt.Errorf("Failed to parse suggestions file %s: %w.", s.suggestions(), err)
		}
	}
	for _, starter := range starters() {
		if !slices.ContainsFunc(out, func(g *Suggestion) bool { return g.Key == starter.Key }) {
			out = append(out, starter)
		}
	}
	return out, nil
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

// Accept creates a scheduled job from suggestion id and marks the suggestion accepted.
func (s *Scheduler) Accept(ctx context.Context, cfg *config.Config, id string) (*Job, error) {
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
		FromSuggestion: g.ID})
	if err != nil {
		return nil, err
	}
	if _, err := store.Answer(ctx, id, Accepted, job.ID); err != nil {
		return job, err
	}
	return job, nil
}
