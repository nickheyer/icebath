package skills

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Publish scans a local skill (under the skills directory or an absolute/~ path) and submits it to target if not dangerous.
func (h *Hub) Publish(ctx context.Context, scope *skills.Scope, skillPath, target, repo string, say Say) (bool, error) {
	r := h.run(scope, say)
	dir := fsx.ExpandHome(skillPath)
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(scope.Dir(), dir)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "SKILL.md"))
	if errors.Is(err, fs.ErrNotExist) {
		r.fail("No SKILL.md found in %s.", dir)
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !utf8.Valid(raw) {
		return false, errors.New("SKILL.md is not valid UTF-8 and cannot be published. Save it as UTF-8 and retry.")
	}
	fm, _ := skills.Parse(string(bytes.TrimPrefix(raw, []byte("\uFEFF"))))
	name := filepath.Base(dir)
	if v, ok := fm["name"]; ok && v != nil {
		name = fmt.Sprint(v)
	}
	if !config.Truthy(fm["description"]) {
		r.fail("SKILL.md requires a description field in its frontmatter.")
		return false, nil
	}
	r.line(Heading, "Scanning %s before publishing...", name)
	result, _, err := r.scan(ctx, skills.ScanRequest{Dir: dir, Source: "self", Skill: true}, "", "")
	if err != nil {
		return false, err
	}
	r.line(Plain, report(result))
	if result.Verdict == "dangerous" {
		r.line(Bad, "Skill was rated dangerous by the scan and was not published.")
		return false, nil
	}
	switch target {
	case "github":
		if repo == "" {
			r.fail("Publishing to GitHub requires a target repository (e.g., owner/repo).")
			return false, nil
		}
		if !r.gh.auth.signedIn(ctx) {
			r.fail("Publishing to GitHub requires authentication. Configure a skills hub GitHub token or run gh auth login.")
			return false, nil
		}
		r.line(Heading, "Publishing %s to %s...", name, repo)
		message, ok := r.publish(ctx, dir, name, repo)
		if !ok {
			r.fail("%s", message)
			return false, nil
		}
		r.line(Good, message)
		return true, nil
	case "clawhub":
		r.line(Warn, "Automatic ClawHub publishing is not supported yet. Submit the skill at https://clawhub.ai/submit.")
		return true, nil
	}
	r.line(Bad, "Unsupported publish target %q. Use github or clawhub.", target)
	return false, nil
}

// githubCall executes a GitHub API request and returns status code and body.
func (r *run) githubCall(ctx context.Context, method, path string, timeout time.Duration, payload any) (int, []byte, error) {
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, err
		}
		body = bytes.NewReader(data)
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, githubAPI+"/"+path, body)
	if err != nil {
		return 0, nil, err
	}
	for name, value := range r.gh.auth.headers(ctx) {
		req.Header.Set(name, value)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := r.follow.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	return resp.StatusCode, data, err
}

// publish forks target, commits skill files to a new branch under skills/<name>, and opens a pull request.
func (r *run) publish(ctx context.Context, dir, name, target string) (string, bool) {
	status, body, err := r.githubCall(ctx, http.MethodPost, target+"/forks", 30*time.Second, nil)
	if err != nil {
		return "Failed to fork repository (GitHub unreachable): " + strs.Sentence(err.Error()), false
	}
	var fork struct {
		FullName string `json:"full_name"`
	}
	switch status {
	case 200, 202:
		if json.Unmarshal(body, &fork) != nil || fork.FullName == "" {
			return "GitHub fork response did not include repository name.", false
		}
	case 403:
		return "Your GitHub token does not have permission to fork repositories.", false
	default:
		return fmt.Sprintf("Failed to fork %s (GitHub status %d).", target, status), false
	}
	branch := "main"
	if status, body, err := r.githubCall(ctx, http.MethodGet, target, 15*time.Second, nil); err == nil && status == 200 {
		var info struct {
			DefaultBranch string `json:"default_branch"`
		}
		if json.Unmarshal(body, &info) == nil && info.DefaultBranch != "" {
			branch = info.DefaultBranch
		}
	}
	status, body, err = r.githubCall(ctx, http.MethodGet, fork.FullName+"/git/refs/heads/"+branch, 15*time.Second, nil)
	var ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err == nil && (status != 200 || json.Unmarshal(body, &ref) != nil || ref.Object.SHA == "") {
		err = fmt.Errorf("GitHub status %d", status)
	}
	if err != nil {
		return "Failed to read fork main branch: " + strs.Sentence(err.Error()), false
	}
	head := "add-skill-" + name
	status, body, err = r.githubCall(ctx, http.MethodPost, fork.FullName+"/git/refs", 15*time.Second, map[string]string{"ref": "refs/heads/" + head, "sha": ref.Object.SHA})
	if err == nil && status != 201 && status != 422 {
		err = fmt.Errorf("GitHub status %d %s", status, string(body))
	}
	if err != nil {
		return "Failed to create skill branch: " + strs.Sentence(err.Error()), false
	}
	for _, rel := range walkFiles(dir) {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if err == nil {
			status, body, err = r.githubCall(ctx, http.MethodPut, fmt.Sprintf("%s/contents/skills/%s/%s", fork.FullName, name, escapePath(rel)), 15*time.Second,
				map[string]string{"message": fmt.Sprintf("Add %s skill: %s", name, rel), "content": base64.StdEncoding.EncodeToString(data), "branch": head})
			if err == nil && status/100 != 2 {
				err = fmt.Errorf("GitHub status %d %s", status, string(body))
			}
		}
		if err != nil {
			return "Failed to upload " + rel + ": " + strs.Sentence(err.Error()), false
		}
	}
	owner, _, _ := strings.Cut(fork.FullName, "/")
	status, body, err = r.githubCall(ctx, http.MethodPost, target+"/pulls", 15*time.Second, map[string]string{
		"title": "Add skill: " + name,
		"body":  fmt.Sprintf("Submitting the `%s` skill from the icebath skills hub.\n\nChecked by the icebath skill scanner before submission.", name),
		"head":  owner + ":" + head, "base": branch})
	if err != nil {
		return "Failed to create pull request (GitHub unreachable): " + strs.Sentence(err.Error()), false
	}
	if status == 201 {
		var pr struct {
			HTMLURL string `json:"html_url"`
		}
		json.Unmarshal(body, &pr)
		return "Created pull request: " + pr.HTMLURL, true
	}
	return fmt.Sprintf("Failed to create pull request (GitHub status %d): %s", status, strings.ToValidUTF8(string(body), "?")), false
}
