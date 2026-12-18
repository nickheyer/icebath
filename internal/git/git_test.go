package git

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestInstalledHonorsExplicitPath verifies Installed and Run respect an explicit PATH in env without falling back to the ambient PATH.
func TestInstalledHonorsExplicitPath(t *testing.T) {
	empty := t.TempDir()
	for _, env := range []map[string]string{{"PATH": empty}, {"PATH": ""}} {
		if Installed(env) {
			t.Errorf("Installed(%v) returned true without git on explicit PATH", env)
		}
		if _, err := Run(context.Background(), empty, env, 0, nil, "--version"); !errors.Is(err, exec.ErrNotFound) {
			t.Errorf("Run(%v) err = %v, want exec.ErrNotFound", env, err)
		}
	}
	if runtime.GOOS == "windows" {
		env := map[string]string{"Path": empty}
		if Installed(env) {
			t.Errorf("Installed(%v) returned true without git on explicit Path", env)
		}
	}
	if hostGit, err := exec.LookPath("git"); err == nil && guard(hostGit, nil) == nil {
		if !Installed(map[string]string{"PATH": filepath.Dir(hostGit)}) {
			t.Errorf("Installed returned false when explicit PATH contains %s", filepath.Dir(hostGit))
		}
	}
}

func requireGit(t *testing.T) {
	t.Helper()
	if !Installed(nil) {
		t.Skip("git is not installed")
	}
}

func testGitEnv(ctx context.Context) map[string]string {
	env := Env(ctx, nil)
	maps.Copy(env, map[string]string{
		"GIT_AUTHOR_NAME":     "Tester",
		"GIT_AUTHOR_EMAIL":    "tester@localhost",
		"GIT_COMMITTER_NAME":  "Tester",
		"GIT_COMMITTER_EMAIL": "tester@localhost",
	})
	return env
}

func mustGit(t *testing.T, dir string, env map[string]string, input []byte, args ...string) string {
	t.Helper()
	res, err := Run(t.Context(), dir, env, time.Minute, input, args...)
	if err != nil {
		t.Fatalf("git %s: %v", strings.Join(args, " "), err)
	}
	if res.Code != 0 {
		t.Fatalf("git %s exited %d: %s", strings.Join(args, " "), res.Code, strings.TrimSpace(res.Stderr))
	}
	return strings.TrimSpace(res.Stdout)
}

func writeMarkerScript(t *testing.T, dir, name, marker, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	escaped := strings.ReplaceAll(marker, "'", `'\''`)
	script := fmt.Sprintf("#!/bin/sh\ntouch '%s'\n%s\n", escaped, body)
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write marker script %s: %v", name, err)
	}
	return path
}

func configPairs(env map[string]string) [][2]string {
	count, _ := strconv.Atoi(env["GIT_CONFIG_COUNT"])
	pairs := make([][2]string, 0, count)
	for i := range count {
		k := env["GIT_CONFIG_KEY_"+strconv.Itoa(i)]
		v := env["GIT_CONFIG_VALUE_"+strconv.Itoa(i)]
		pairs = append(pairs, [2]string{k, v})
	}
	return pairs
}

func hasConfigPair(pairs [][2]string, key, value string) bool {
	for _, pair := range pairs {
		if pair[0] == key && pair[1] == value {
			return true
		}
	}
	return false
}

func assertNoFile(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); err == nil {
		t.Fatalf("marker file %s exists, want it absent", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat %s: %v", path, err)
	}
}

func TestArgHelpersAndOptionLike(t *testing.T) {
	if got, want := FetchArgs("--quiet", "--", "r"), []string{"fetch", "--upload-pack=git-upload-pack", "--no-recurse-submodules", "--quiet", "--", "r"}; !slices.Equal(got, want) {
		t.Errorf("FetchArgs() = %v, want %v", got, want)
	}
	if got, want := LsRemoteArgs("--", "r"), []string{"ls-remote", "--upload-pack=git-upload-pack", "--", "r"}; !slices.Equal(got, want) {
		t.Errorf("LsRemoteArgs() = %v, want %v", got, want)
	}
	if got, want := DiffArgs("--stat"), []string{"diff", "--no-ext-diff", "--no-textconv", "--stat"}; !slices.Equal(got, want) {
		t.Errorf("DiffArgs() = %v, want %v", got, want)
	}
	if got, want := LogArgs("-1"), []string{"log", "--no-show-signature", "--no-ext-diff", "--no-textconv", "-1"}; !slices.Equal(got, want) {
		t.Errorf("LogArgs() = %v, want %v", got, want)
	}
	if !OptionLike("--upload-pack=x") {
		t.Error("OptionLike(--upload-pack=x) = false, want true")
	}
	if OptionLike("origin") {
		t.Error("OptionLike(origin) = true, want false")
	}
}

func TestEnvAndRepoEnvConfigOverrides(t *testing.T) {
	requireGit(t)
	ctx := Remembering(t.Context())
	baseEnv := Env(ctx, nil)
	if v, ok := baseEnv["GIT_PROXY_COMMAND"]; !ok || v != "" {
		t.Fatalf("Env GIT_PROXY_COMMAND = (%q, %v), want empty string present", v, ok)
	}
	basePairs := configPairs(baseEnv)
	for _, want := range [][2]string{
		{"log.showSignature", "false"},
		{"commit.gpgSign", "false"},
		{"tag.gpgSign", "false"},
		{"push.gpgSign", "false"},
		{"merge.verifySignatures", "false"},
	} {
		if !hasConfigPair(basePairs, want[0], want[1]) {
			t.Errorf("Env missing config pair %s=%s", want[0], want[1])
		}
	}
	for _, pair := range basePairs {
		if strings.EqualFold(pair[0], "core.gitProxy") {
			t.Errorf("Env unexpectedly contains %s=%s", pair[0], pair[1])
		}
	}

	repo := t.TempDir()
	setupEnv := testGitEnv(ctx)
	mustGit(t, repo, setupEnv, nil, "init", "--quiet", "--initial-branch=main")
	for _, kv := range [][2]string{
		{"remote.origin.uploadpack", "false"},
		{"diff.d.textconv", "false"},
		{"diff.d.command", "false"},
		{"remote.origin.vcs", "custom"},
		{"core.alternateRefsCommand", "false"},
	} {
		mustGit(t, repo, setupEnv, nil, "config", kv[0], kv[1])
	}

	renv := RepoEnv(ctx, nil, repo)
	if renv == nil {
		t.Fatal("RepoEnv returned nil for valid repository")
	}
	allPairs := configPairs(renv)
	if len(allPairs) < len(basePairs) {
		t.Fatalf("RepoEnv config pairs len = %d, want at least %d", len(allPairs), len(basePairs))
	}
	appended := map[string]string{}
	for _, pair := range allPairs[len(basePairs):] {
		appended[pair[0]] = pair[1]
	}
	wantAppended := map[string]string{
		"remote.origin.vcs":         "",
		"core.alternaterefscommand": "",
	}
	if !maps.Equal(appended, wantAppended) {
		t.Fatalf("RepoEnv appended pairs = %v, want %v", appended, wantAppended)
	}
}

func TestFetchAndLsRemoteArgsIgnoreConfiguredUploadPack(t *testing.T) {
	requireGit(t)
	if runtime.GOOS == "windows" {
		t.Skip("marker script requires a POSIX shell")
	}
	ctx := t.Context()
	tmp := t.TempDir()
	setupEnv := testGitEnv(ctx)

	bare := filepath.Join(tmp, "remote.git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, bare, setupEnv, nil, "init", "--bare", "--quiet", "--initial-branch=main")

	seed := filepath.Join(tmp, "seed")
	if err := os.MkdirAll(seed, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, seed, setupEnv, nil, "init", "--quiet", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(seed, "readme.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, seed, setupEnv, nil, "add", "readme.txt")
	mustGit(t, seed, setupEnv, nil, "commit", "-m", "init")
	mustGit(t, seed, setupEnv, nil, "push", bare, "main")

	repo := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, setupEnv, nil, "init", "--quiet", "--initial-branch=main")
	mustGit(t, repo, setupEnv, nil, "config", "remote.origin.url", bare)
	mustGit(t, repo, setupEnv, nil, "config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*")

	marker := filepath.Join(tmp, "marker")
	script := writeMarkerScript(t, tmp, "uploadpack.sh", marker, `exec git upload-pack "$@"`)
	mustGit(t, repo, setupEnv, nil, "config", "remote.origin.uploadpack", script)

	renv := RepoEnv(ctx, nil, repo)
	if renv == nil {
		t.Fatal("RepoEnv returned nil")
	}

	res, err := Run(ctx, repo, renv, time.Minute, nil, FetchArgs("--", "origin")...)
	if err != nil || res.Code != 0 {
		t.Fatalf("FetchArgs failed: code=%d err=%v stderr=%s", res.Code, err, res.Stderr)
	}
	assertNoFile(t, marker)

	res, err = Run(ctx, repo, renv, time.Minute, nil, LsRemoteArgs("--heads", "--", "origin")...)
	if err != nil || res.Code != 0 {
		t.Fatalf("LsRemoteArgs failed: code=%d err=%v stderr=%s", res.Code, err, res.Stderr)
	}
	if !strings.Contains(res.Stdout, "refs/heads/main") {
		t.Fatalf("LsRemoteArgs stdout = %q, want refs/heads/main", res.Stdout)
	}
	assertNoFile(t, marker)

	// Control: plain fetch without FetchArgs triggers the configured uploadpack script.
	res, err = Run(ctx, repo, renv, time.Minute, nil, "fetch", "origin")
	if err != nil || res.Code != 0 {
		t.Fatalf("control fetch failed: code=%d err=%v stderr=%s", res.Code, err, res.Stderr)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("control fetch did not trigger configured uploadpack: %v", err)
	}
}

func TestDiffAndLogArgsSkipDriversAndSignatureChecks(t *testing.T) {
	requireGit(t)
	if runtime.GOOS == "windows" {
		t.Skip("marker script requires a POSIX shell")
	}
	ctx := t.Context()
	tmp := t.TempDir()
	repo := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	setupEnv := testGitEnv(ctx)
	mustGit(t, repo, setupEnv, nil, "init", "--quiet", "--initial-branch=main")
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.txt diff=d\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("before\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, setupEnv, nil, "add", ".gitattributes", "a.txt")
	mustGit(t, repo, setupEnv, nil, "commit", "-m", "initial")

	marker := filepath.Join(tmp, "diff-marker")
	script := writeMarkerScript(t, tmp, "driver.sh", marker, `exit 0`)
	mustGit(t, repo, setupEnv, nil, "config", "diff.d.textconv", script)
	mustGit(t, repo, setupEnv, nil, "config", "diff.d.command", script)
	mustGit(t, repo, setupEnv, nil, "config", "diff.external", script)

	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("after\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	renv := RepoEnv(ctx, nil, repo)
	if renv == nil {
		t.Fatal("RepoEnv returned nil")
	}
	res, err := Run(ctx, repo, renv, time.Minute, nil, DiffArgs()...)
	if err != nil || res.Code != 0 {
		t.Fatalf("DiffArgs failed: code=%d err=%v stderr=%s", res.Code, err, res.Stderr)
	}
	if !strings.Contains(res.Stdout, "+after") {
		t.Fatalf("DiffArgs stdout missing patch: %q", res.Stdout)
	}
	assertNoFile(t, marker)

	res, err = Run(ctx, repo, renv, time.Minute, nil, LogArgs("-1", "-p")...)
	if err != nil || res.Code != 0 {
		t.Fatalf("LogArgs -p failed: code=%d err=%v stderr=%s", res.Code, err, res.Stderr)
	}
	if !strings.Contains(res.Stdout, "+before") {
		t.Fatalf("LogArgs -p stdout missing patch: %q", res.Stdout)
	}
	assertNoFile(t, marker)

	// Create a commit carrying a gpgsig header and enable log.showSignature.
	gpgMarker := filepath.Join(tmp, "gpg-marker")
	gpgScript := writeMarkerScript(t, tmp, "gpg.sh", gpgMarker, `exit 0`)
	mustGit(t, repo, setupEnv, nil, "config", "log.showSignature", "true")
	mustGit(t, repo, setupEnv, nil, "config", "gpg.format", "openpgp")
	mustGit(t, repo, setupEnv, nil, "config", "gpg.program", gpgScript)

	tree := mustGit(t, repo, setupEnv, nil, "rev-parse", "HEAD^{tree}")
	parent := mustGit(t, repo, setupEnv, nil, "rev-parse", "HEAD")
	rawCommit := fmt.Sprintf(
		"tree %s\nparent %s\nauthor Tester <tester@localhost> 1700000000 +0000\ncommitter Tester <tester@localhost> 1700000000 +0000\ngpgsig -----BEGIN PGP SIGNATURE-----\n \n fake\n -----END PGP SIGNATURE-----\n\nsigned commit\n",
		tree, parent,
	)
	signedSHA := mustGit(t, repo, setupEnv, []byte(rawCommit), "hash-object", "-t", "commit", "-w", "--stdin")
	mustGit(t, repo, setupEnv, nil, "update-ref", "HEAD", signedSHA)

	res, err = Run(ctx, repo, nil, time.Minute, nil, LogArgs("-1")...)
	if err != nil || res.Code != 0 {
		t.Fatalf("LogArgs(-1) under user env failed: code=%d err=%v stderr=%s", res.Code, err, res.Stderr)
	}
	if !strings.Contains(res.Stdout, "signed commit") {
		t.Fatalf("LogArgs(-1) stdout = %q, want signed commit", res.Stdout)
	}
	assertNoFile(t, gpgMarker)
}

func TestRepoEnvSubmodulesLimitsAndBareRepos(t *testing.T) {
	requireGit(t)
	ctx := t.Context()
	setupEnv := testGitEnv(ctx)

	t.Run("checked-out and nested submodule filters disabled", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("marker script requires a POSIX shell")
		}
		tmp := t.TempDir()
		super := filepath.Join(tmp, "super")
		sub := filepath.Join(super, "sub")
		inner := filepath.Join(sub, "inner")
		if err := os.MkdirAll(inner, 0o755); err != nil {
			t.Fatal(err)
		}

		mustGit(t, inner, setupEnv, nil, "init", "--quiet", "--initial-branch=main")
		if err := os.WriteFile(filepath.Join(inner, ".gitattributes"), []byte("* filter=nested\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(inner, "inner.txt"), []byte("one\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		mustGit(t, inner, setupEnv, nil, "add", ".gitattributes", "inner.txt")
		mustGit(t, inner, setupEnv, nil, "commit", "-m", "inner init")
		innerSHA := mustGit(t, inner, setupEnv, nil, "rev-parse", "HEAD")

		mustGit(t, sub, setupEnv, nil, "init", "--quiet", "--initial-branch=main")
		if err := os.WriteFile(filepath.Join(sub, ".gitattributes"), []byte("* filter=f\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sub, "sub.txt"), []byte("one\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		mustGit(t, sub, setupEnv, nil, "add", ".gitattributes", "sub.txt")
		mustGit(t, sub, setupEnv, nil, "update-index", "--add", "--cacheinfo", "160000,"+innerSHA+",inner")
		mustGit(t, sub, setupEnv, nil, "commit", "-m", "sub init")
		subSHA := mustGit(t, sub, setupEnv, nil, "rev-parse", "HEAD")

		mustGit(t, super, setupEnv, nil, "init", "--quiet", "--initial-branch=main")
		if err := os.WriteFile(filepath.Join(super, "root.txt"), []byte("one\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		mustGit(t, super, setupEnv, nil, "add", "root.txt")
		mustGit(t, super, setupEnv, nil, "update-index", "--add", "--cacheinfo", "160000,"+subSHA+",sub")
		mustGit(t, super, setupEnv, nil, "commit", "-m", "super init")

		marker := filepath.Join(tmp, "filter-marker")
		script := writeMarkerScript(t, tmp, "clean.sh", marker, `exec cat`)
		mustGit(t, sub, setupEnv, nil, "config", "filter.f.clean", script)
		mustGit(t, inner, setupEnv, nil, "config", "filter.nested.clean", script)

		if err := os.WriteFile(filepath.Join(sub, "sub.txt"), []byte("two\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(inner, "inner.txt"), []byte("two\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		renv := RepoEnv(ctx, nil, super)
		if renv == nil {
			t.Fatal("RepoEnv returned nil")
		}
		pairs := configPairs(renv)
		for _, want := range [][2]string{
			{"filter.f.clean", ""},
			{"filter.f.required", "false"},
			{"filter.nested.clean", ""},
			{"filter.nested.required", "false"},
		} {
			if !hasConfigPair(pairs, want[0], want[1]) {
				t.Errorf("RepoEnv missing %s=%q", want[0], want[1])
			}
		}

		res, err := Run(ctx, super, renv, time.Minute, nil, "status", "--porcelain")
		if err != nil || res.Code != 0 {
			t.Fatalf("status --porcelain failed: code=%d err=%v stderr=%s", res.Code, err, res.Stderr)
		}
		assertNoFile(t, marker)
	})

	t.Run("more than 64 checked-out submodules returns nil", func(t *testing.T) {
		super := t.TempDir()
		mustGit(t, super, setupEnv, nil, "init", "--quiet", "--initial-branch=main")
		if err := os.WriteFile(filepath.Join(super, "root.txt"), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		mustGit(t, super, setupEnv, nil, "add", "root.txt")
		mustGit(t, super, setupEnv, nil, "commit", "-m", "init")
		sha := mustGit(t, super, setupEnv, nil, "rev-parse", "HEAD")

		args := []string{"update-index", "--add"}
		for i := range modulesMost + 1 {
			name := fmt.Sprintf("sub-%02d", i)
			gitDir := filepath.Join(super, name, ".git")
			if err := os.MkdirAll(filepath.Join(gitDir, "objects"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(gitDir, "refs"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(gitDir, "config"), []byte("[core]\n\trepositoryformatversion = 0\n\tbare = false\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			args = append(args, "--cacheinfo", fmt.Sprintf("160000,%s,%s", sha, name))
		}
		mustGit(t, super, setupEnv, nil, args...)

		if env := RepoEnv(ctx, nil, super); env != nil {
			t.Fatalf("RepoEnv with %d checked-out submodules returned non-nil, want nil", modulesMost+1)
		}
		// Removing one .git brings the count to the exact limit and allows RepoEnv.
		if err := os.RemoveAll(filepath.Join(super, fmt.Sprintf("sub-%02d", modulesMost), ".git")); err != nil {
			t.Fatal(err)
		}
		if env := RepoEnv(ctx, nil, super); env == nil {
			t.Fatalf("RepoEnv with %d checked-out submodules returned nil, want non-nil", modulesMost)
		}
	})

	t.Run("submodule with unverifiable include returns nil", func(t *testing.T) {
		super := t.TempDir()
		sub := filepath.Join(super, "sub")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		mustGit(t, sub, setupEnv, nil, "init", "--quiet", "--initial-branch=main")
		if err := os.WriteFile(filepath.Join(sub, "a.txt"), []byte("a\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		mustGit(t, sub, setupEnv, nil, "add", "a.txt")
		mustGit(t, sub, setupEnv, nil, "commit", "-m", "sub")
		subSHA := mustGit(t, sub, setupEnv, nil, "rev-parse", "HEAD")

		mustGit(t, super, setupEnv, nil, "init", "--quiet", "--initial-branch=main")
		mustGit(t, super, setupEnv, nil, "update-index", "--add", "--cacheinfo", "160000,"+subSHA+",sub")
		mustGit(t, super, setupEnv, nil, "commit", "-m", "super")

		// Point includeIf at .git/objects (a directory, not a regular file) so verification refuses it.
		cfgPath := filepath.Join(sub, ".git", "config")
		existing, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfgPath, append(existing, []byte("\n[includeIf \"onbranch:never-matched\"]\n\tpath = objects\n")...), 0o644); err != nil {
			t.Fatal(err)
		}
		if env := RepoEnv(ctx, nil, super); env != nil {
			t.Fatal("RepoEnv returned non-nil for submodule with unverifiable include, want nil")
		}
	})

	t.Run("bare repository gets non-nil RepoEnv", func(t *testing.T) {
		bare := t.TempDir()
		mustGit(t, bare, setupEnv, nil, "init", "--bare", "--quiet", "--initial-branch=main")
		if env := RepoEnv(ctx, nil, bare); env == nil {
			t.Fatal("RepoEnv returned nil for bare repository, want non-nil")
		}
	})
}

func TestRepoEnvPreservesSafeDirectoryFromEnv(t *testing.T) {
	requireGit(t)
	ctx := Remembering(t.Context())
	tmp := t.TempDir()
	globalCfg := filepath.Join(tmp, "gitconfig")
	if err := os.WriteFile(globalCfg, []byte("[safe]\n\tdirectory = /x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, testGitEnv(ctx), nil, "init", "--quiet", "--initial-branch=main")

	base := maps.Clone(environ(nil))
	base["GIT_CONFIG_GLOBAL"] = globalCfg
	renv := RepoEnv(ctx, Env(ctx, base), repo)
	if renv == nil {
		t.Fatal("RepoEnv returned nil")
	}
	pairs := configPairs(renv)
	if !hasConfigPair(pairs, "safe.directory", "/x") {
		t.Fatalf("RepoEnv(Env(base)) missing safe.directory=/x in %v", pairs)
	}
	var count int
	for _, pair := range pairs {
		if pair[0] == "safe.directory" && pair[1] == "/x" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("RepoEnv(Env(base)) duplicated safe.directory=/x (%d occurrences)", count)
	}
}
