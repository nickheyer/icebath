package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/tokenizers"
	"github.com/lotekrelay/icebath/v2/internal/trajectories"
	trajectoriesaux "github.com/lotekrelay/icebath/v2/internal/trajectories/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

func TestCompressVerbRefusesANonFiniteSample(t *testing.T) {
	root := fsx.Resolved(t.TempDir())
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv(config.ManagedDirEnv, filepath.Join(root, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")

	cfg := config.New(filepath.Join(root, "icebath"))
	providers := provider.New(cfg)
	catalog := models.New(cfg, &providers.Registry)
	ax := auxiliary.New(cfg, &providers.Registry, catalog, nil)
	trajectoriesaux.Register(ax)
	wires := transport.New(cfg)
	creds := credentials.New()
	tk := tokenizers.New(cfg, nil, &wires.Registry, nil)
	tj := trajectories.New(cfg, ax, &providers.Registry, &wires.Registry, &creds.Registry, tk)

	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = tj.Hold(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	tok := filepath.Join(root, "tok")
	if err := os.MkdirAll(tok, 0o755); err != nil {
		t.Fatal(err)
	}
	const tokJSON = `{"added_tokens":[{"id":0,"content":"<unk>","special":true}],"pre_tokenizer":{"type":"Whitespace"},"model":{"type":"WordLevel","vocab":{"<unk>":0,"hello":1},"unk_token":"<unk>"}}`
	if err := os.WriteFile(filepath.Join(tok, "tokenizer.json"), []byte(tokJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	inPath := filepath.Join(root, "in.jsonl")
	if err := os.WriteFile(inPath, []byte(`{"conversations":[{"from":"human","value":"hello"}]}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	verbs := &Verbs{trajectories: tj}
	from := From{Config: cfg}

	// Wait until Hold has initialized its service context and completed its startup scan.
	if _, err := tj.Begin(t.Context(), cfg, trajectories.Options{}); err == trajectories.ErrDown {
		t.Fatalf("trajectories service did not start: %v", err)
	}

	for _, bad := range []string{"nan", "inf", "-Inf%", "abc"} {
		line := fmt.Sprintf("compress %q --tokenizer %q --dry --sample %s", inPath, tok, bad)
		_, err := verbs.Run(t.Context(), from, line)
		if err == nil || !strings.Contains(err.Error(), "--sample must be a percentage from 0 to 100") {
			t.Errorf("Run(%q) error = %v, want --sample percentage usage error", line, err)
		}
		if got := tj.Jobs(cfg); len(got) != 0 {
			t.Fatalf("bad sample %q started a job: %+v", bad, got)
		}
	}

	for i, good := range []string{"10%", "0"} {
		line := fmt.Sprintf("compress %q --tokenizer %q --dry --sample %s", inPath, tok, good)
		if _, err := verbs.Run(t.Context(), from, line); err != nil {
			t.Fatalf("Run(%q) failed: %v", line, err)
		}
		jobs := tj.Jobs(cfg)
		if len(jobs) != i+1 {
			t.Fatalf("after %q: jobs count = %d, want %d", good, len(jobs), i+1)
		}
		_, _ = tj.Follow(t.Context(), cfg, jobs[0].ID)
	}
}
