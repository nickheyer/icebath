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

	"github.com/nickheyer/icebath/v2/internal/git"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Version the traces name as the tool that wrote them
const traceVersion = "icebath-agent"

// Branch the folder's git checkout is on, read with this machine's variables alone, empty outside one
func gitBranch(dir string) string {
	if dir == "" {
		return ""
	}
	branch, _ := git.Output(context.Background(), dir, nil, 3*time.Second, "rev-parse", "--abbrev-ref", "HEAD")
	return branch
}

// Session as Claude Code JSONL, which the Hugging Face Agent Trace Viewer reads: one line per message the model saw, each pointing at the
// one before. Its secrets are masked by mask, kept for nil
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
							return nil, errors.New("Hiding the secrets failed, so the trace was not exported, to keep them out of it.")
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

// Variables a Hugging Face token is kept in, the first the one icebath keeps it as
var TokenVariables = []string{"HF_TOKEN", "HUGGINGFACE_HUB_TOKEN", "HUGGING_FACE_HUB_TOKEN", "HUGGINGFACE_TOKEN"}

// Hugging Face token of an environment, the first of its variables set. Empty for none
func Token(lookup func(name string) string) string {
	for _, name := range TokenVariables {
		if value := strings.TrimSpace(lookup(name)); value != "" {
			return value
		}
	}
	return ""
}

// Datasets of the user's Hugging Face account uploads go to: traces of sessions, and trajectories
const (
	TraceDataset      = "icebath-traces"
	TrajectoryDataset = "icebath-trajectories"
)

// One file sent to a dataset of the user's Hugging Face account
type Sending struct {
	// Name of the dataset, the path of the file in it, and what its commit says
	Dataset, Path, Summary string
	Data                   []byte
	// A dataset made for it is public, private otherwise
	Public bool
	// Token that may write, the Hugging Face of the endpoint, huggingface.co for none, and the client that reaches it
	Token, Endpoint string
	Client          *http.Client
	// Exports folder of the profile, where the upload is remembered. None when empty
	Folder string
}

// One upload to a dataset of the user's, as the exports folder of the profile remembers it
type Uploaded struct {
	// Dataset as owner/name, the path of the file in it, whether the dataset is public, and when
	Repo   string    `json:"repo"`
	Path   string    `json:"path"`
	Public bool      `json:"public"`
	At     time.Time `json:"at"`
	// Hugging Face it went to
	Endpoint string `json:"endpoint"`
}

// File of the exports folder the uploads are remembered in
const uploads = "uploads.json"

// Uploads the exports folder remembers, oldest first
func Uploads(folder string) []Uploaded {
	var out []Uploaded
	if data, err := os.ReadFile(filepath.Join(folder, uploads)); err == nil {
		json.Unmarshal(data, &out)
	}
	return out
}

// Remembers the upload in the exports folder, the record of the same file in the same dataset replaced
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

// Makes the dataset of the user's private, and the uploads the exports folder remembers of it private too
func Private(ctx context.Context, client *http.Client, folder, repo, token, endpoint string) error {
	hub := &hfClient{client: client, endpoint: strings.TrimRight(cmp.Or(strings.TrimSpace(endpoint), "https://huggingface.co"), "/"),
		token: strings.TrimSpace(token)}
	if hub.token == "" {
		return errors.New("Making the dataset private needs a Hugging Face token. Save a token with write access as " + TokenVariables[0] +
			" in the profile's keys file.")
	}
	if err := hub.call(ctx, "PUT", "/api/datasets/"+repo+"/settings", map[string]any{"private": true}, nil); err != nil {
		return fmt.Errorf("Hugging Face did not make the dataset %s private: %s", repo, strings.TrimSuffix(err.Error(), ".")+".")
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

// Account of an upload the user reads, its link on success: the data as the file at the path of the user's dataset of the name, a
// dataset made for it private unless public, committed with the summary. Remembered in the exports folder with whether the dataset is
// public
func Upload(ctx context.Context, s Sending) (string, sessions.Tone, error) {
	token, data, dataset, path := strings.TrimSpace(s.Token), s.Data, s.Dataset, s.Path
	if token == "" {
		return "", 0, errors.New("Nothing was uploaded because there is no Hugging Face token. Create a token with write access at " +
			"https://huggingface.co/settings/tokens (New token, type Write), and save it as " + TokenVariables[0] +
			" in the profile's keys file. Export in /storage can save it for you.")
	}
	if len(data) == 0 {
		return "There is nothing to upload.", sessions.ToneSaid, nil
	}
	hub := &hfClient{client: s.Client, endpoint: strings.TrimRight(cmp.Or(strings.TrimSpace(s.Endpoint), "https://huggingface.co"), "/"),
		token: token}
	var who struct {
		Name string `json:"name"`
	}
	if err := hub.call(ctx, "GET", "/api/whoami-v2", nil, &who); err != nil {
		return "", 0, errors.New("Hugging Face refused your token. Check that it may write and has not expired.")
	}
	if who.Name == "" {
		return "", 0, errors.New("Hugging Face did not say which user the token belongs to, so nothing was uploaded.")
	}
	repo := who.Name + "/" + dataset
	visibility := "private"
	if s.Public {
		visibility = "public"
	}
	if err := hub.createRepo(ctx, who.Name, dataset, visibility); err != nil {
		if hub.call(ctx, "GET", "/api/datasets/"+repo, nil, nil) != nil {
			return "", 0, fmt.Errorf("The dataset %s could not be made or opened: %s", repo, strings.TrimSuffix(err.Error(), ".")+".")
		}
	}
	skipped, err := hub.upload(ctx, repo, path, s.Summary, data)
	if err != nil {
		return "", 0, errors.New("The upload to Hugging Face failed: " + strings.TrimSuffix(err.Error(), ".") + ".")
	}
	if s.Folder != "" {
		// Whether the dataset is public as Hugging Face says, since one made before keeps what it was made as
		var info struct {
			Private bool `json:"private"`
		}
		public := s.Public
		if hub.call(ctx, "GET", "/api/datasets/"+repo, nil, &info) == nil {
			public = !info.Private
		}
		if err := remember(s.Folder, Uploaded{Repo: repo, Path: path, Public: public, At: time.Now(), Endpoint: hub.endpoint}); err != nil {
			log.Warn().Err(err).Msg("An upload to Hugging Face could not be remembered in the exports folder")
		}
	}
	if skipped {
		return "The file on Hugging Face is the same as this one already, so nothing was uploaded.", sessions.ToneSaid, nil
	}
	said := fmt.Sprintf("Uploaded it to %s/datasets/%s/blob/main/%s.", hub.endpoint, repo, path)
	if dataset == TraceDataset {
		said += fmt.Sprintf("\nSee it in the trace viewer at %s/datasets/%s.", hub.endpoint, repo)
	}
	return said, sessions.ToneGood, nil
}

// Calls of the Hugging Face API with the token, through a client that reaches only addresses the web settings of the profile allow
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

// Makes the dataset of the account, a dataset already there being fine. A create racing another is tried again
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

// Uploads the file to the dataset in one commit, through large file storage when the hub asks. Skipped when the hub already holds it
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
		return false, errors.New("the hub did not confirm the commit")
	}
	return false, nil
}

// Uploads the file's content to large file storage before the commit names it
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
			return fmt.Errorf("large file upload answered HTTP %d", response.StatusCode)
		}
	}
	if verify, ok := object.Actions["verify"]; ok {
		// The verify request carries the token, so it goes only to the endpoint's origin
		href := h.onHub(verify.Href)
		if !httpx.SameBaseOrigin(h.endpoint, href) {
			return fmt.Errorf("Hugging Face answered with a verify address on %s, outside %s, so icebath did not send the token there.",
				shownOrigin(href), h.endpoint)
		}
		body, _ := json.Marshal(map[string]any{"oid": oid, "size": len(data)})
		return h.raw(ctx, "POST", href, bytes.NewReader(body), "application/vnd.git-lfs+json", nil)
	}
	return nil
}

// Addresses of Hugging Face's own hub and its staging hub, which its answers name even to a client of another endpoint, such as a proxy
var defaultHubs = []string{"https://huggingface.co", "https://hub-ci.huggingface.co"}

// onHub returns an address from a Hugging Face answer with each default hub address in it replaced by the endpoint when the endpoint is
// another hub, as huggingface_hub's fix_hf_endpoint_in_url does
func (h *hfClient) onHub(address string) string {
	if slices.Contains(defaultHubs, h.endpoint) {
		return address
	}
	for _, hub := range defaultHubs {
		address = strings.ReplaceAll(address, hub, h.endpoint)
	}
	return address
}

// shownOrigin returns the scheme and host of an address for an error text, without its user, path and query, which may carry a signature
func shownOrigin(address string) string {
	if parsed, err := url.Parse(address); err == nil && parsed.Host != "" {
		return parsed.Scheme + "://" + parsed.Host
	}
	return "an address without a host"
}
