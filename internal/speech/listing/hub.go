package listing

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// File is one downloadable file that a Hugging Face repository or a GitHub release lists, with what checks it.
type File struct {
	// Name is the file's path in the repository, or the asset's name.
	Name string `json:"name"`
	Size int64  `json:"size,omitempty"`
	// SHA256 is the file's digest as the listing states it, in lower case hex. Empty when the listing states none.
	SHA256 string `json:"sha256,omitempty"`
	// URL downloads the file at the revision listed.
	URL string `json:"url"`
	// Repo and Revision are the repository and the commit or tag the file was listed at.
	Repo     string    `json:"repo,omitempty"`
	Revision string    `json:"revision,omitempty"`
	Updated  time.Time `json:"updated,omitzero"`
}

// Repo is one model repository that a Hugging Face search lists.
type Repo struct {
	ID        string    `json:"id"`
	Tags      []string  `json:"tags,omitempty"`
	Pipeline  string    `json:"pipeline,omitempty"`
	Library   string    `json:"library,omitempty"`
	Gated     bool      `json:"gated,omitempty"`
	Downloads int       `json:"downloads,omitempty"`
	Created   time.Time `json:"created,omitzero"`
	Updated   time.Time `json:"updated,omitzero"`
}

// hubBase returns the Hugging Face address of the environment: HF_ENDPOINT when it is set, otherwise huggingface.co.
func hubBase(env httpx.Env) string {
	if env != nil {
		if base := strings.TrimSpace(env("HF_ENDPOINT")); base != "" {
			return strings.TrimRight(base, "/")
		}
	}
	return "https://huggingface.co"
}

func hubHeaders(env httpx.Env) map[string]string {
	headers := map[string]string{"Accept": "application/json"}
	if env != nil {
		if token := cmp.Or(strings.TrimSpace(env("HF_TOKEN")), strings.TrimSpace(env("HUGGING_FACE_HUB_TOKEN"))); token != "" {
			headers["Authorization"] = "Bearer " + token
		}
	}
	return headers
}

// get reads a JSON reply through the environment's proxy and certificate authorities.
func get(ctx context.Context, env httpx.Env, address string, headers map[string]string) (any, http.Header, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, nil, err
	}
	request.Header.Set("User-Agent", "icebath")
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	if env == nil {
		env = func(string) string { return "" }
	}
	response, err := httpx.Client(env, 30*time.Second).Do(request)
	if err != nil {
		return nil, nil, err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 64<<20))
	if err != nil {
		return nil, nil, err
	}
	if response.StatusCode >= 400 {
		return nil, nil, fmt.Errorf("%s answered HTTP %d: %s", address, response.StatusCode, strings.TrimSpace(string(raw)))
	}
	var reply any
	if err := json.Unmarshal(raw, &reply); err != nil {
		return nil, nil, fmt.Errorf("%s did not answer JSON: %w", address, err)
	}
	return reply, response.Header, nil
}

// HubFiles returns the files of a Hugging Face model repository at its newest commit, each with its size, its sha256 when the file is
// stored with one, and the address that downloads it at that commit.
func HubFiles(ctx context.Context, env httpx.Env, repo string) ([]File, error) {
	base := hubBase(env)
	address := base + "/api/models/" + repo + "?blobs=true"
	reply, _, err := get(ctx, env, address, hubHeaders(env))
	if err != nil {
		return nil, err
	}
	object, _ := reply.(map[string]any)
	siblings, ok := object["siblings"].([]any)
	if !ok {
		return nil, Unexpected("Hugging Face", address, reply)
	}
	revision := cmp.Or(text(object["sha"]), "main")
	updated := moment(object["lastModified"])
	files := make([]File, 0, len(siblings))
	for _, raw := range siblings {
		sibling, _ := raw.(map[string]any)
		name := text(sibling["rfilename"])
		if name == "" {
			continue
		}
		file := File{Name: name, Size: whole(sibling["size"]), Repo: repo, Revision: revision, Updated: updated,
			URL: base + "/" + repo + "/resolve/" + revision + "/" + pathEscape(name)}
		if lfs, ok := sibling["lfs"].(map[string]any); ok {
			file.SHA256 = strings.ToLower(cmp.Or(text(lfs["sha256"]), text(lfs["oid"])))
			file.Size = cmp.Or(whole(lfs["size"]), file.Size)
		}
		files = append(files, file)
	}
	return files, nil
}

// HubRepos returns the model repositories that a Hugging Face search finds, in the order the Hub gives them. search holds the Hub's own
// query fields, such as author, search, library, pipeline_tag and sort.
func HubRepos(ctx context.Context, env httpx.Env, search url.Values) ([]Repo, error) {
	query := url.Values{}
	for name, values := range search {
		query[name] = values
	}
	query.Set("full", "true")
	if query.Get("limit") == "" {
		query.Set("limit", "200")
	}
	address := hubBase(env) + "/api/models?" + query.Encode()
	reply, _, err := get(ctx, env, address, hubHeaders(env))
	if err != nil {
		return nil, err
	}
	items, ok := reply.([]any)
	if !ok {
		return nil, Unexpected("Hugging Face", address, reply)
	}
	repos := make([]Repo, 0, len(items))
	for _, raw := range items {
		item, _ := raw.(map[string]any)
		id := cmp.Or(text(item["id"]), text(item["modelId"]))
		if id == "" {
			continue
		}
		repo := Repo{ID: id, Pipeline: text(item["pipeline_tag"]), Library: text(item["library_name"]), Downloads: int(whole(item["downloads"])),
			Created: moment(item["createdAt"]), Updated: moment(item["lastModified"])}
		for _, tag := range anyList(item["tags"]) {
			if tag := text(tag); tag != "" {
				repo.Tags = append(repo.Tags, tag)
			}
		}
		switch gated := item["gated"].(type) {
		case bool:
			repo.Gated = gated
		case string:
			repo.Gated = gated != "" && gated != "false"
		}
		repos = append(repos, repo)
	}
	return repos, nil
}

// HubFile reads one file of a Hugging Face repository at the revision, such as the config.json that names a model's voices.
func HubFile(ctx context.Context, env httpx.Env, repo, revision, name string) ([]byte, error) {
	address := hubBase(env) + "/" + repo + "/resolve/" + cmp.Or(revision, "main") + "/" + pathEscape(name)
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", "icebath")
	for name, value := range hubHeaders(env) {
		request.Header.Set(name, value)
	}
	if env == nil {
		env = func(string) string { return "" }
	}
	response, err := httpx.Client(env, 60*time.Second).Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	if response.StatusCode >= 400 {
		return nil, fmt.Errorf("%s answered HTTP %d", address, response.StatusCode)
	}
	return raw, nil
}

func githubHeaders(env httpx.Env) map[string]string {
	headers := map[string]string{"Accept": "application/vnd.github+json", "X-GitHub-Api-Version": "2022-11-28"}
	if env != nil {
		if token := cmp.Or(strings.TrimSpace(env("GITHUB_TOKEN")), strings.TrimSpace(env("GH_TOKEN"))); token != "" {
			headers["Authorization"] = "Bearer " + token
		}
	}
	return headers
}

// ReleaseAssets returns every asset of a GitHub repository's release with the tag, each with its size, the sha256 digest GitHub states for
// it, and its download address. An asset GitHub states no digest for has an empty SHA256.
func ReleaseAssets(ctx context.Context, env httpx.Env, repo, tag string) ([]File, error) {
	address := "https://api.github.com/repos/" + repo + "/releases/tags/" + url.PathEscape(tag)
	reply, _, err := get(ctx, env, address, githubHeaders(env))
	if err != nil {
		return nil, err
	}
	release, _ := reply.(map[string]any)
	id := whole(release["id"])
	if id == 0 {
		return nil, Unexpected("GitHub", address, reply)
	}
	var files []File
	for page := 1; ; page++ {
		pageAddress := "https://api.github.com/repos/" + repo + "/releases/" + strconv.FormatInt(id, 10) + "/assets?per_page=100&page=" + strconv.Itoa(page)
		reply, _, err := get(ctx, env, pageAddress, githubHeaders(env))
		if err != nil {
			return nil, err
		}
		assets, ok := reply.([]any)
		if !ok {
			return nil, Unexpected("GitHub", pageAddress, reply)
		}
		for _, raw := range assets {
			asset, _ := raw.(map[string]any)
			name := text(asset["name"])
			if name == "" {
				continue
			}
			file := File{Name: name, Size: whole(asset["size"]), URL: text(asset["browser_download_url"]), Repo: repo, Revision: tag,
				Updated: moment(asset["updated_at"])}
			if digest := text(asset["digest"]); strings.HasPrefix(strings.ToLower(digest), "sha256:") {
				file.SHA256 = strings.ToLower(digest[len("sha256:"):])
			}
			files = append(files, file)
		}
		if len(assets) < 100 {
			return files, nil
		}
	}
}

// Releases returns the tags of a GitHub repository's releases, newest first, drafts left out.
func Releases(ctx context.Context, env httpx.Env, repo string) ([]string, error) {
	address := "https://api.github.com/repos/" + repo + "/releases?per_page=100"
	reply, _, err := get(ctx, env, address, githubHeaders(env))
	if err != nil {
		return nil, err
	}
	items, ok := reply.([]any)
	if !ok {
		return nil, Unexpected("GitHub", address, reply)
	}
	var tags []string
	for _, raw := range items {
		release, _ := raw.(map[string]any)
		if draft, _ := release["draft"].(bool); draft {
			continue
		}
		if tag := text(release["tag_name"]); tag != "" {
			tags = append(tags, tag)
		}
	}
	return tags, nil
}

func pathEscape(name string) string {
	parts := strings.Split(name, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

func text(value any) string {
	if s, ok := value.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

func whole(value any) int64 {
	switch v := value.(type) {
	case float64:
		return int64(v)
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		return n
	}
	return 0
}

func anyList(value any) []any {
	list, _ := value.([]any)
	return list
}

func moment(value any) time.Time {
	if s, ok := value.(string); ok {
		if at, err := time.Parse(time.RFC3339, strings.TrimSpace(s)); err == nil {
			return at
		}
	}
	return time.Time{}
}

// Text returns a JSON value's text, trimmed, empty for anything that is not text.
func Text(value any) string { return text(value) }

// Whole returns a JSON value's whole number, from a number or a text of digits, 0 for anything else.
func Whole(value any) int64 { return whole(value) }

// Texts returns the texts of a JSON list, empty entries left out.
func Texts(value any) []string {
	var out []string
	for _, item := range anyList(value) {
		if s := text(item); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// Get reads a JSON reply with a GET through the environment's proxy and certificate authorities, with the headers.
func Get(ctx context.Context, env httpx.Env, address string, headers map[string]string) (any, error) {
	reply, _, err := get(ctx, env, address, headers)
	return reply, err
}
