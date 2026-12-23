package tree

import (
	"context"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	projectsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/projects/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Marking reads the conversations running a turn in profile and turns the client's pinned IDs into the conversations they name, so
// a pin on any segment of a compressed conversation matches its latest segment.
func Marking(ctx context.Context, store sessions.Store, profile string, pinned []string) Marks {
	marks := Marks{Pinned: map[string]bool{}, Running: map[string]bool{}}
	for _, conversation := range store.Coordination().ActiveTurnLeases(ctx, profile) {
		marks.Running[conversation] = true
	}
	for _, id := range pinned {
		if id == "" {
			continue
		}
		marks.Pinned[id] = true
		if session, err := store.Get(ctx, id); err == nil && session.GetConversationId() != "" {
			marks.Pinned[session.GetConversationId()] = true
		}
	}
	return marks
}

// rows visits every session row a node carries.
func rows(node *projectsv1.TreeNode, visit func(*sessionsv1.Session)) {
	for _, row := range node.GetPreviews() {
		visit(row)
	}
	for _, row := range node.GetShelf() {
		visit(row)
	}
	for _, repo := range node.GetRepos() {
		for _, lane := range repo.GetLanes() {
			for _, row := range lane.GetSessions() {
				visit(row)
			}
		}
	}
}

// Finish copies nodes for a reply, since builds and snapshots are shared between requests. Only the returned rows get their
// previews read, running turns are marked, every row carries the profile the request was answered for so clients route it to
// that profile, and per-session overrides are dropped to keep replies small.
func Finish(ctx context.Context, store sessions.Store, profile string, nodes []*projectsv1.TreeNode, marks Marks) ([]*projectsv1.TreeNode,
	error) {
	out := make([]*projectsv1.TreeNode, len(nodes))
	var ids []string
	seen := map[string]bool{}
	for i, node := range nodes {
		out[i] = proto.Clone(node).(*projectsv1.TreeNode)
		rows(out[i], func(row *sessionsv1.Session) {
			if id := row.GetId(); id != "" && !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		})
	}
	previews := map[string]string{}
	if len(ids) > 0 {
		found, err := store.Sessions(ctx, ids)
		if err != nil {
			return nil, err
		}
		for _, session := range found {
			previews[session.GetId()] = session.GetPreview()
		}
	}
	for _, node := range out {
		rows(node, func(row *sessionsv1.Session) {
			if preview, ok := previews[row.GetId()]; ok {
				row.Preview = preview
			}
			row.TurnRunning = marks.running(row)
			row.Profile = profile
			row.ModelConfig, row.Helpers = "", nil
		})
	}
	return out, nil
}
