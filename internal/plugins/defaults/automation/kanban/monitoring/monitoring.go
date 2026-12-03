package monitoring

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/dispatch"
)

// Statuses of a task, as the label names them
var statuses = []string{board.Triage, board.Todo, board.Scheduled, board.Ready, board.Running, board.Blocked, board.Review, board.Done}

type measures struct {
	boards     *board.Boards
	dispatcher *dispatch.Dispatcher
}

// What the task boards measure of themselves: the tasks of each board by status, the tasks running on every board, and the boards whose
// ready work waits
func Register(registry *monitoring.Registry, boards *board.Boards, dispatcher *dispatch.Dispatcher) {
	registry.Register(measures{boards: boards, dispatcher: dispatcher})
}

func (m measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.kanban.tasks", About: "Tasks of each board by status", Unit: "{task}", Kind: monitoring.Gauge,
			Labels: []monitoring.Label{{Name: "board", Opaque: true}, {Name: "status", Values: statuses}},
			Read: func(ctx context.Context) []monitoring.Point {
				listed, err := m.boards.List(false)
				if err != nil {
					return nil
				}
				var out []monitoring.Point
				for _, each := range listed {
					// Opening the default board makes it, and a measure never makes a board
					if !m.boards.Made(each.Slug) {
						continue
					}
					store, err := m.boards.Open(each.Slug)
					if err != nil {
						continue
					}
					counts, err := store.Counts(ctx, false)
					if err != nil {
						continue
					}
					for _, status := range statuses {
						out = append(out, monitoring.Point{Labels: map[string]string{"board": each.Slug, "status": status},
							Value: float64(counts[status])})
					}
				}
				return out
			}},
		{Name: "icebath.kanban.running", About: "Tasks running now on every board", Unit: "{task}", Kind: monitoring.Gauge,
			Read: func(ctx context.Context) []monitoring.Point {
				_, running, err := m.boards.Running(ctx)
				if err != nil {
					return nil
				}
				return []monitoring.Point{{Value: float64(running)}}
			}},
		{Name: "icebath.kanban.stuck", About: "Boards whose ready tasks wait for something the dispatcher lacks", Unit: "{board}",
			Kind: monitoring.Gauge, Read: func(context.Context) []monitoring.Point {
				listed, err := m.boards.List(false)
				if err != nil {
					return nil
				}
				stuck := 0
				for _, each := range listed {
					if m.dispatcher.Stuck(each.Slug) != "" {
						stuck++
					}
				}
				return []monitoring.Point{{Value: float64(stuck)}}
			}},
	}
}
