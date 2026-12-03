package skills

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Source a trusted project's own skills are scanned as, which quarantines a dangerous one
const projectLocal = "project-local"

// Scans a skill folder as coming from the source: a trusted project's skill, held back when dangerous, or one the agent wrote, whose
// write is undone unless the guard allows it. A project's skills are scanned once while their content is unchanged
func (h *Hub) Scan(ctx context.Context, cfg *config.Config, dir, source string) (skills.Verdict, error) {
	scope := h.registry.Scope(cfg, "")
	key := ""
	cache := ""
	if source == projectLocal {
		digest, err := h.digestOf(dir)
		if err != nil {
			return skills.Verdict{}, err
		}
		key = source + "\x00" + fsx.Resolved(dir) + "\x00" + digest
		h.mu.Lock()
		verdict, ok := h.verdicts[key]
		h.mu.Unlock()
		if ok {
			return verdict, nil
		}
		cache = filepath.Join(scope.Home(), "cache", "project_skill_scans")
	}
	result, _, err := h.run(scope, nil).scan(ctx, dir, source, "", cache)
	if err != nil {
		return skills.Verdict{}, err
	}
	decision, reason := decide(result, false)
	if decision == "ask" {
		log.Warn().Msg("Agent-created skill blocked (dangerous findings): " + reason)
	}
	verdict := skills.Verdict{Level: result.Verdict, Allowed: decision == "allow", Reason: reason, Report: report(result)}
	// The verdict is kept for the digest only when the folder still holds it after the scan: one changed while the scan ran answers for no
	// content but what the scan read
	if key != "" {
		if after, err := h.digestOf(dir); err == nil && key == source+"\x00"+fsx.Resolved(dir)+"\x00"+after {
			h.mu.Lock()
			h.verdicts[key] = verdict
			h.mu.Unlock()
		}
	}
	return verdict, nil
}

// Most folders whose digest is kept before the kept ones start over
const digestsKept = 1024

// Digest of a skill's files as contentDigest reads them, with the fingerprint of the folder it was read under
type keptDigest struct {
	mark, digest string
}

// Digest of a skill folder's files as contentDigest reads them, read again only once the folder's fingerprint moved, and on each look while
// one of its files changed a moment ago, as a change right after it may keep its version: the verdict of a scan stands on the digest, so
// a skill changed since must never pass on it. One that failed is never kept
func (h *Hub) digestOf(dir string) (string, error) {
	mark, settled := folderMark(dir)
	h.mu.Lock()
	known, ok := h.digests[dir]
	h.mu.Unlock()
	if ok && settled && known.mark == mark {
		return known.digest, nil
	}
	digest, err := contentDigest(dir)
	if err != nil || !settled {
		return digest, err
	}
	h.mu.Lock()
	if h.digests == nil || len(h.digests) >= digestsKept {
		h.digests = map[string]keptDigest{}
	}
	h.digests[dir] = keptDigest{mark: mark, digest: digest}
	h.mu.Unlock()
	return digest, nil
}

// Every path under a folder as walkFiles walks it, with its kind and version (fsx.Settled), a link looked through as contentDigest reads
// it: what the digest is read again for once it moves; and whether every one was settled
func folderMark(root string) (string, bool) {
	var b strings.Builder
	settled := true
	filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			b.WriteString(p + "\x00!\x01")
			return nil
		}
		version, still := fsx.Settled(p)
		if version == "" {
			b.WriteString(p + "\x00?\x01")
			return nil
		}
		settled = settled && still
		fmt.Fprintf(&b, "%s\x00%d\x00%s\x01", p, d.Type(), version)
		return nil
	})
	return b.String(), settled
}
