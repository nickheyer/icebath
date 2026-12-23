package export

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// traceVersion identifies the agent in exported trace records.
const traceVersion = "icebath-agent"

// gitBranch returns the current Git branch for dir, or "" outside a Git repository.
func gitBranch(dir string) string {
	if dir == "" {
		return ""
	}
	branch, _ := git.Output(context.Background(), dir, nil, 3*time.Second, "rev-parse", "--abbrev-ref", "HEAD")
	return branch
}

// Trace encodes t as Claude Code JSONL for the Hugging Face Agent Trace Viewer,
// applying mask to message and argument strings when non-nil.
func Trace(t *sessionsv1.Transcript, mask func(text string) string) ([]byte, error) {
	s := t.GetSession()
	scrub := func(text string) string {
		if mask != nil {
			return mask(text)
		}
		return text
	}
	branch := cmp.Or(s.GetGitBranch(), gitBranch(s.GetDirectory()))
	var b bytes.Buffer
	var parent any
	for _, m := range t.GetMessages() {
		if m.GetRole() == sessionsv1.Role_ROLE_SYSTEM || m.GetCompacted() {
			continue
		}
		kind, body := "user", map[string]any{}
		switch m.GetRole() {
		case sessionsv1.Role_ROLE_ASSISTANT:
			kind = "assistant"
			var content []map[string]any
			if text := scrub(m.GetText()); text != "" {
				content = append(content, map[string]any{"type": "text", "text": text})
			}
			for _, call := range m.GetToolCalls() {
				input := map[string]any{}
				arguments := scrub(call.GetArguments())
				if strings.TrimSpace(arguments) != "" {
					if err := json.Unmarshal([]byte(arguments), &input); err != nil {
						if mask != nil && strings.TrimSpace(call.GetArguments()) != "" && json.Valid([]byte(call.GetArguments())) {
							return nil, errors.New("Trace export aborted because secret redaction failed.")
						}
						input = map[string]any{"_raw": arguments}
					}
				}
				id := call.GetId()
				if id == "" {
					id = "toolu_" + hex.EncodeToString([]byte(uuid.NewString()))[:16]
				}
				content = append(content, map[string]any{"type": "tool_use", "id": id, "name": cmp.Or(call.GetName(), "tool"), "input": input})
			}
			if len(content) == 0 {
				content = []map[string]any{{"type": "text", "text": ""}}
			}
			body = map[string]any{"role": "assistant", "model": cmp.Or(s.GetModel(), "unknown"), "content": content}
		case sessionsv1.Role_ROLE_TOOL:
			body = map[string]any{"role": "user", "content": []map[string]any{{"type": "tool_result",
				"tool_use_id": cmp.Or(m.GetToolCallId(), cmp.Or(m.GetToolName(), "tool")), "content": scrub(m.GetText())}}}
		default:
			var content any = scrub(m.GetText())
			if len(m.GetMedia()) > 0 {
				blocks := []map[string]any{{"type": "text", "text": scrub(m.GetText())}}
				for range m.GetMedia() {
					blocks = append(blocks, map[string]any{"type": "text", "text": "[image omitted]"})
				}
				content = blocks
			}
			body = map[string]any{"role": "user", "content": content}
		}
		at := time.Now()
		if m.GetTime() != nil {
			at = m.GetTime().AsTime()
		}
		id := uuid.NewString()
		line, err := encode(map[string]any{"parentUuid": parent, "isSidechain": false, "userType": "external", "cwd": s.GetDirectory(),
			"sessionId": s.GetId(), "version": traceVersion, "gitBranch": branch, "uuid": id, "timestamp": at.UTC().Format("2006-01-02T15:04:05.000Z"),
			"type": kind, "message": body})
		if err != nil {
			return nil, err
		}
		b.Write(line)
		b.WriteByte('\n')
		parent = id
	}
	return b.Bytes(), nil
}

// TokenVariables lists environment variable names checked for a Hugging Face token, in priority order.
var TokenVariables = []string{"HF_TOKEN", "HUGGINGFACE_HUB_TOKEN", "HUGGING_FACE_HUB_TOKEN", "HUGGINGFACE_TOKEN"}

// Token returns the first non-empty Hugging Face token from TokenVariables via lookup.
func Token(lookup func(name string) string) string {
	for _, name := range TokenVariables {
		if value := strings.TrimSpace(lookup(name)); value != "" {
			return value
		}
	}
	return ""
}

// Default Hugging Face dataset names for trace and trajectory uploads.
const (
	TraceDataset      = "icebath-traces"
	TrajectoryDataset = "icebath-trajectories"
)

// Sending configures a single file upload to a Hugging Face dataset.
type Sending struct {
	// Dataset name, repository-relative file path, and commit summary.
	Dataset, Path, Summary string
	Data                   []byte
	// Public creates newly initialized datasets as public instead of private.
	Public bool
	// Token grants write access; Endpoint defaults to huggingface.co.
	Token, Endpoint string
	Client          *http.Client
	// Folder is the profile's exports directory for recording upload history (optional).
	Folder string
}

// Uploaded records a completed Hugging Face dataset upload in uploads.json.
type Uploaded struct {
	// Repo in owner/name form, file path, visibility, and upload timestamp.
	Repo   string    `json:"repo"`
	Path   string    `json:"path"`
	Public bool      `json:"public"`
	At     time.Time `json:"at"`
	// Endpoint URL of the Hugging Face Hub instance.
	Endpoint string `json:"endpoint"`
}

// uploads is the upload history filename inside the exports directory.
const uploads = "uploads.json"

// Uploads returns recorded uploads from folder, oldest first.
func Uploads(folder string) []Uploaded {
	var out []Uploaded
	if data, err := os.ReadFile(filepath.Join(folder, uploads)); err == nil {
		json.Unmarshal(data, &out)
	}
	return out
}

// remember records an upload in uploads.json, replacing any prior entry for the same repo and path.
func remember(folder string, upload Uploaded) error {
	path := filepath.Join(folder, uploads)
	release, err := fsx.Lock(context.Background(), path+".lock", 10*time.Second)
	if err != nil {
		return err
	}
	defer release()
	kept := slices.DeleteFunc(Uploads(folder), func(u Uploaded) bool { return u.Repo == upload.Repo && u.Path == upload.Path })
	data, err := json.MarshalIndent(append(kept, upload), "", "  ")
	if err != nil {
		return err
	}
	return fsx.Replace(path, append(data, '\n'), 0o600)
}

// Private marks a Hugging Face dataset repo private and updates matching upload records in folder.
func Private(ctx context.Context, client *http.Client, folder, repo, token, endpoint string) error {
	hub := &hfClient{client: client, endpoint: strings.TrimRight(cmp.Or(strings.TrimSpace(endpoint), "https://huggingface.co"), "/"),
		token: strings.TrimSpace(token)}
	if hub.token == "" {
		return errors.New("Making the dataset private requires a Hugging Face token. Save a write-scoped token as " + TokenVariables[0] +
			" in the profile's keys file.")
	}
	if err := hub.call(ctx, "PUT", "/api/datasets/"+repo+"/settings", map[string]any{"private": true}, nil); err != nil {
		return fmt.Errorf("Failed to make dataset %s private on Hugging Face: %s", repo, strings.TrimSuffix(err.Error(), ".")+".")
	}
	for _, upload := range Uploads(folder) {
		if upload.Repo == repo && upload.Public {
			upload.Public = false
			if err := remember(folder, upload); err != nil {
				return err
			}
		}
	}
	return nil
}

// Upload creates or opens the user's Hugging Face dataset, commits data at s.Path, and records the upload in s.Folder.
func Upload(ctx context.Context, s Sending) (string, sessions.Tone, error) {
	token, data, dataset, path := strings.TrimSpace(s.Token), s.Data, s.Dataset, s.Path
	if token == "" {
		return "", 0, errors.New("Upload skipped: no Hugging Face token configured. Create a Write token at " +
			"https://huggingface.co/settings/tokens and save it as " + TokenVariables[0] +
			" in the profile's keys file, or upload again with /storage export and its token and keep options.")
	}
	if len(data) == 0 {
		return "Nothing to upload.", sessions.ToneSaid, nil
	}
	hub := &hfClient{client: s.Client, endpoint: strings.TrimRight(cmp.Or(strings.TrimSpace(s.Endpoint), "https://huggingface.co"), "/"),
		token: token}
	var who struct {
		Name string `json:"name"`
	}
	if err := hub.call(ctx, "GET", "/api/whoami-v2", nil, &who); err != nil {
		return "", 0, errors.New("Hugging Face rejected your token. Verify it has write access and has not expired.")
	}
	if who.Name == "" {
		return "", 0, errors.New("Hugging Face did not return a username for the token; upload aborted.")
	}
	repo := who.Name + "/" + dataset
	visibility := "private"
	if s.Public {
		visibility = "public"
	}
	if err := hub.createRepo(ctx, who.Name, dataset, visibility); err != nil {
		if hub.call(ctx, "GET", "/api/datasets/"+repo, nil, nil) != nil {
			return "", 0, fmt.Errorf("Failed to create or open dataset %s: %s", repo, strings.TrimSuffix(err.Error(), ".")+".")
		}
	}
	skipped, err := hub.upload(ctx, repo, path, s.Summary, data)
	if err != nil {
		return "", 0, errors.New("Hugging Face upload failed: " + strings.TrimSuffix(err.Error(), ".") + ".")
	}
	if s.Folder != "" {
		// Query visibility from the Hub because pre-existing datasets retain their original visibility.
		var info struct {
			Private bool `json:"private"`
		}
		public := s.Public
		if hub.call(ctx, "GET", "/api/datasets/"+repo, nil, &info) == nil {
			public = !info.Private
		}
		if err := remember(s.Folder, Uploaded{Repo: repo, Path: path, Public: public, At: time.Now(), Endpoint: hub.endpoint}); err != nil {
			log.Warn().Err(err).Msg("Failed to record Hugging Face upload in the exports directory")
		}
	}
	if skipped {
		return "Remote file on Hugging Face already matches; upload skipped.", sessions.ToneSaid, nil
	}
	said := fmt.Sprintf("Uploaded to %s/datasets/%s/blob/main/%s.", hub.endpoint, repo, path)
	if dataset == TraceDataset {
		said += fmt.Sprintf("\nView in the trace viewer at %s/datasets/%s.", hub.endpoint, repo)
	}
	return said, sessions.ToneGood, nil
}

// hfClient calls the Hugging Face Hub API using the configured bearer token and HTTP client.
type hfClient struct {
	client          *http.Client
	endpoint, token string
}

type statusError struct {
	code int
	body string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("HTTP %d: %s", e.code, strings.TrimSpace(e.body))
}

func (h *hfClient) call(ctx context.Context, method, path string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	return h.raw(ctx, method, h.endpoint+path, reader, "application/json", out)
}

func (h *hfClient) raw(ctx context.Context, method, url string, body io.Reader, contentType string, out any) error {
	request, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	request.Header.Set("authorization", "Bearer "+h.token)
	if body != nil {
		request.Header.Set("content-type", contentType)
	}
	response, err := h.client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(response.Body)
	if response.StatusCode >= 300 {
		return &statusError{code: response.StatusCode, body: string(data)}
	}
	if out != nil && len(data) > 0 {
		return json.Unmarshal(data, out)
	}
	return nil
}

// createRepo ensures the dataset repo exists, retrying transient 409 conflicts.
func (h *hfClient) createRepo(ctx context.Context, user, dataset, visibility string) error {
	for attempt := 0; ; attempt++ {
		err := h.call(ctx, "POST", "/api/repos/create", map[string]any{"name": dataset, "organization": user, "visibility": visibility, "type": "dataset"}, nil)
		var status *statusError
		if err == nil || errors.As(err, &status) && status.code == 409 && !strings.Contains(status.body, "conflicting operation is in progress") {
			return nil
		}
		if errors.As(err, &status) && status.code == 409 && attempt < 5 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second << attempt):
			}
			continue
		}
		return err
	}
}

// upload commits data to repo at path, using LFS when requested by preupload and skipping if unchanged.
func (h *hfClient) upload(ctx context.Context, repo, path, summary string, data []byte) (bool, error) {
	sample := data[:min(len(data), 512)]
	var pre struct {
		Files []struct {
			Path         string `json:"path"`
			UploadMode   string `json:"uploadMode"`
			ShouldIgnore bool   `json:"shouldIgnore"`
			OID          string `json:"oid"`
		} `json:"files"`
	}
	if err := h.call(ctx, "POST", "/api/datasets/"+repo+"/preupload/main", map[string]any{"files": []map[string]any{{"path": path,
		"sample": base64.StdEncoding.EncodeToString(sample), "size": len(data)}}}, &pre); err != nil {
		return false, err
	}
	mode, remote := "regular", ""
	if len(pre.Files) > 0 {
		mode, remote = cmp.Or(pre.Files[0].UploadMode, "regular"), pre.Files[0].OID
	}
	digest := sha256.Sum256(data)
	oid := hex.EncodeToString(digest[:])
	if mode == "regular" {
		blob := sha1.Sum(append([]byte(fmt.Sprintf("blob %d\x00", len(data))), data...))
		if remote == hex.EncodeToString(blob[:]) {
			return true, nil
		}
	} else if remote == oid {
		return true, nil
	}
	if mode == "lfs" {
		if err := h.lfs(ctx, repo, oid, data); err != nil {
			return false, err
		}
	}
	var lines bytes.Buffer
	header, _ := json.Marshal(map[string]any{"key": "header", "value": map[string]any{"summary": summary, "description": ""}})
	lines.Write(append(header, '\n'))
	var file []byte
	if mode == "lfs" {
		file, _ = json.Marshal(map[string]any{"key": "lfsFile", "value": map[string]any{"path": path, "algo": "sha256", "oid": oid, "size": len(data)}})
	} else {
		file, _ = json.Marshal(map[string]any{"key": "file", "value": map[string]any{"content": base64.StdEncoding.EncodeToString(data), "path": path,
			"encoding": "base64"}})
	}
	lines.Write(append(file, '\n'))
	var commit struct {
		URL string `json:"commitUrl"`
		OID string `json:"commitOid"`
	}
	if err := h.raw(ctx, "POST", h.endpoint+"/api/datasets/"+repo+"/commit/main", &lines, "application/x-ndjson", &commit); err != nil {
		return false, err
	}
	if commit.URL == "" || commit.OID == "" {
		return false, errors.New("hub did not confirm the commit")
	}
	return false, nil
}

// lfs uploads file content via Git LFS before committing.
func (h *hfClient) lfs(ctx context.Context, repo, oid string, data []byte) error {
	var batch struct {
		Objects []struct {
			Actions map[string]struct {
				Href   string            `json:"href"`
				Header map[string]string `json:"header"`
			} `json:"actions"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		} `json:"objects"`
	}
	request := map[string]any{"operation": "upload", "transfers": []string{"basic"}, "hash_algo": "sha256",
		"objects": []map[string]any{{"oid": oid, "size": len(data)}}}
	body, _ := json.Marshal(request)
	if err := h.raw(ctx, "POST", h.endpoint+"/datasets/"+repo+".git/info/lfs/objects/batch", bytes.NewReader(body), "application/vnd.git-lfs+json",
		&batch); err != nil {
		return err
	}
	if len(batch.Objects) == 0 {
		return nil
	}
	object := batch.Objects[0]
	if object.Error != nil {
		return errors.New(object.Error.Message)
	}
	if upload, ok := object.Actions["upload"]; ok {
		put, err := http.NewRequestWithContext(ctx, "PUT", h.onHub(upload.Href), bytes.NewReader(data))
		if err != nil {
			return err
		}
		for key, value := range upload.Header {
			put.Header.Set(key, value)
		}
		response, err := h.client.Do(put)
		if err != nil {
			return err
		}
		response.Body.Close()
		if response.StatusCode >= 300 {
			return fmt.Errorf("LFS upload returned HTTP %d", response.StatusCode)
		}
	}
	if verify, ok := object.Actions["verify"]; ok {
		// Verify requests carry the auth token, so restrict them to the endpoint's origin.
		href := h.onHub(verify.Href)
		if !httpx.SameBaseOrigin(h.endpoint, href) {
			return fmt.Errorf("Hugging Face returned a verify URL on %s, outside %s; refused to send token.",
				shownOrigin(href), h.endpoint)
		}
		body, _ := json.Marshal(map[string]any{"oid": oid, "size": len(data)})
		return h.raw(ctx, "POST", href, bytes.NewReader(body), "application/vnd.git-lfs+json", nil)
	}
	return nil
}

// Canonical Hugging Face Hub origins rewritten to h.endpoint for custom/proxy endpoints.
var defaultHubs = []string{"https://huggingface.co", "https://hub-ci.huggingface.co"}

// onHub rewrites default Hugging Face Hub origins in address to h.endpoint when using a custom endpoint.
func (h *hfClient) onHub(address string) string {
	if slices.Contains(defaultHubs, h.endpoint) {
		return address
	}
	for _, hub := range defaultHubs {
		address = strings.ReplaceAll(address, hub, h.endpoint)
	}
	return address
}

// shownOrigin returns scheme://host for error reporting, stripping credentials, path, and query parameters.
func shownOrigin(address string) string {
	if parsed, err := url.Parse(address); err == nil && parsed.Host != "" {
		return parsed.Scheme + "://" + parsed.Host
	}
	return "an address without a host"
}
