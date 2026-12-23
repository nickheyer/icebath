package engine

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// toolEnv returns the session's tool environment, which decides where archived originals go and how read_file reaches them, or one
// for host files when the agent passed none.
func toolEnv(env *contexts.Env) *tools.Env {
	if env.Tools != nil {
		return env.Tools
	}
	return &tools.Env{Config: env.Config}
}

// archiveDrops archives the originals of the tool results that after shortened from before (index for index) and returns the rows
// pointing at their archives, adding the files written to written. Where read_file cannot open an archive the plain stubs stand.
func archiveDrops(env *contexts.Env, session string, before, after []*sessionsv1.Message, written *[]string) []*sessionsv1.Message {
	if len(before) != len(after) {
		return after
	}
	rows, paths, _ := tools.ArchiveDrops(toolEnv(env), session, before, after)
	*written = append(*written, paths...)
	return rows
}

// archiveUnlocked runs archiveDrops with c.mu released, since it writes files and may push them into a sandbox, and reports whether
// attempt gen still owns the engine once the lock is taken again. The caller holds c.mu.
func (c *compressor) archiveUnlocked(ctx context.Context, gen uint64, env *contexts.Env, before, after []*sessionsv1.Message,
	written *[]string) ([]*sessionsv1.Message, bool) {
	session := c.session
	c.mu.Unlock()
	rows := archiveDrops(env, session, before, after, written)
	c.mu.Lock()
	return rows, c.owns(ctx, gen)
}

// archiveListed appends to summary the archives the summarized rows pointed at that neither the rows kept around it nor the summary
// itself still names, so the model keeps a way back to each exact original and the retention sweep keeps the files.
func archiveListed(env *contexts.Env, summary string, summarized, kept []*sessionsv1.Message) string {
	named := tools.PrunedRefs(summarized)
	if len(named) == 0 {
		return summary
	}
	around := append(kept[:len(kept):len(kept)], &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: summary})
	return summary + tools.ArchiveList(toolEnv(env), named, around)
}
