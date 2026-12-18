package projects

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/internal/git"
	"github.com/nickheyer/icebath/v2/internal/worktrees"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

var (
	slugPattern = lazyRegexp(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	idPattern   = lazyRegexp(`^p_[0-9a-f]{8}$`)
	// Character runs outside lowercase letters and digits, converted to dashes in slugs and branch names.
	titleWords = lazyRegexp(`[^a-z0-9]+`)
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// folding is true on case-insensitive filesystems (Windows and macOS).
const folding = runtime.GOOS == "windows" || runtime.GOOS == "darwin"

// Slug normalizes and validates a project slug.
func Slug(text string) (string, error) {
	text = strings.TrimSpace(text)
	slug := strings.ToLower(text)
	switch {
	case slug == "":
		return "", errors.New("Specify a project slug, such as payments.")
	case !slugPattern().MatchString(slug):
		return "", fmt.Errorf("%s is not a valid project slug. Use up to 64 lowercase letters, digits, dashes, or underscores, starting with a "+
			"letter or digit.", strconv.Quote(text))
	}
	if err := reserved(slug); err != nil {
		return "", err
	}
	return slug, nil
}

// reserved rejects slugs reserved by icebath or matching project ID syntax.
func reserved(slug string) error {
	switch {
	case slug == "none":
		return errors.New("none is reserved and cannot be used as a project slug. Choose another.")
	case idPattern().MatchString(slug):
		return fmt.Errorf("%s cannot be a project slug because it matches the project ID format. Choose another.", slug)
	case worktrees.Claimed(slug + "/"):
		return fmt.Errorf("%s cannot be used as a project slug because %s/ is reserved for icebath worktree branches. "+
			"Choose another.", slug, slug)
	}
	return nil
}

// slugify converts a project name into a valid, non-reserved slug.
func slugify(name string) string {
	slug := strings.Trim(titleWords().ReplaceAllString(strings.ToLower(strings.TrimSpace(name)), "-"), "-_")
	if slug = strings.Trim(slug[:min(len(slug), 64)], "-_"); slug == "" {
		slug = "project"
	}
	if reserved(slug) != nil {
		slug = "project-" + slug
		slug = strings.Trim(slug[:min(len(slug), 64)], "-_")
	}
	return slug
}

// unique appends a numeric suffix if base collides with existing projects, reserved slugs, or git branches.
func unique(projects []Project, base string, heads map[string]bool) string {
	slug := base
	for n := 2; slugged(projects, slug) >= 0 || reserved(slug) != nil || heads[folded(slug)]; n++ {
		suffix := "-" + strconv.Itoa(n)
		slug = strings.TrimRight(base[:min(len(base), 64-len(suffix))], "-_") + suffix
	}
	return slug
}

// slugged returns the index of the project with slug, or -1 if missing.
func slugged(projects []Project, slug string) int {
	return slices.IndexFunc(projects, func(project Project) bool { return project.Slug == slug })
}

// branches returns local git branch names in folder, normalized for filesystem case folding.
func branches(ctx context.Context, folder string) map[string]bool {
	listed, ok := git.Output(ctx, folder, nil, 5*time.Second, "for-each-ref", "--format=%(refname)", "refs/heads/")
	if !ok {
		return nil
	}
	heads := map[string]bool{}
	for _, ref := range git.Lines(listed) {
		heads[folded(strings.TrimPrefix(ref, "refs/heads/"))] = true
	}
	return heads
}

// Branch builds a git branch name from the project slug, task ID, and sanitized title.
func Branch(slug, task, title string) string {
	branch := slug + "/" + task
	words := strings.Trim(titleWords().ReplaceAllString(strings.ToLower(title), "-"), "-")
	if words = strings.Trim(words[:min(len(words), 40)], "-"); words != "" {
		branch += "-" + words
	}
	return branch
}

// projectID mints a new project id: p_ and eight random hex digits
func projectID() string {
	var drawn [4]byte
	rand.Read(drawn[:])
	return "p_" + hex.EncodeToString(drawn[:])
}

// Unknown is returned when a project reference does not match any existing project.
type Unknown struct {
	Ref   string
	Slugs []string
}

func (e *Unknown) Error() string {
	if len(e.Slugs) == 0 {
		return fmt.Sprintf("Project %s does not exist. No projects are configured yet.", e.Ref)
	}
	return fmt.Sprintf("Project %s does not exist. Available projects: %s.", e.Ref, strs.And(e.Slugs))
}

// Taken is returned when a folder already belongs to a project.
type Taken struct {
	Folder  string
	Project Project
}

func (e *Taken) Error() string {
	if e.Project.Archived {
		return fmt.Sprintf("Folder %s belongs to archived project %s. Delete or restore that project first.",
			filepath.Clean(e.Folder), e.Project.Title())
	}
	return fmt.Sprintf("Folder %s already belongs to project %s.", filepath.Clean(e.Folder), e.Project.Title())
}

// slugs returns project slugs in slice order.
func slugs(projects []Project) []string {
	out := make([]string, 0, len(projects))
	for _, project := range projects {
		out = append(out, project.Slug)
	}
	return out
}

// index finds a project by ID case-insensitively, or returns Unknown.
func index(projects []Project, id string) (int, error) {
	if id = strings.TrimSpace(id); id == "" {
		return -1, errors.New("Specify the project name, slug, or ID.")
	}
	if at := slices.IndexFunc(projects, func(project Project) bool { return strings.EqualFold(project.ID, id) }); at >= 0 {
		return at, nil
	}
	return -1, &Unknown{Ref: id, Slugs: slugs(projects)}
}

// named normalizes and validates a project name.
func named(text string) (string, error) {
	name := strings.Join(strings.Fields(text), " ")
	switch {
	case name == "":
		return "", errors.New("A project requires a name.")
	case utf8.RuneCountInString(name) > 80:
		return "", errors.New("Project name exceeds the 80-character limit.")
	case controls(name, false):
		return "", errors.New("Project name cannot contain control characters.")
	}
	return name, nil
}

// about normalizes and validates a project description.
func about(text string) (string, error) {
	text = strings.TrimSpace(strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(text))
	switch {
	case utf8.RuneCountInString(text) > 1000:
		return "", errors.New("Project description exceeds the 1000-character limit.")
	case controls(text, true):
		return "", errors.New("Project description cannot contain control characters.")
	}
	return text, nil
}

// mark normalizes and validates a project icon of up to 4 grapheme clusters.
func mark(text string) (string, error) {
	text = strings.TrimSpace(text)
	switch {
	case characters(text) > 4 || utf8.RuneCountInString(text) > 64:
		return "", errors.New("Project icon must be at most 4 characters, such as an emoji.")
	case controls(text, false):
		return "", errors.New("Project icon cannot contain control characters.")
	}
	return text, nil
}

// colorOf normalizes and validates a project accent color, such as #4f8cff or teal.
func colorOf(text string) (string, error) {
	text = strings.TrimSpace(text)
	switch {
	case utf8.RuneCountInString(text) > 32:
		return "", errors.New("Project color must be at most 32 characters, such as #4f8cff.")
	case controls(text, false):
		return "", errors.New("Project color cannot contain control characters.")
	}
	return text, nil
}

// labelOf normalizes and validates a folder label.
func labelOf(text string) (string, error) {
	label := strings.Join(strings.Fields(text), " ")
	switch {
	case utf8.RuneCountInString(label) > 40:
		return "", errors.New("Folder label must be at most 40 characters.")
	case controls(label, false):
		return "", errors.New("Folder label cannot contain control characters.")
	}
	return label, nil
}

// controls reports whether text contains disallowed control characters.
func controls(text string, breaks bool) bool {
	return strings.ContainsFunc(text, func(r rune) bool { return unicode.IsControl(r) && !(breaks && (r == '\n' || r == '\t')) })
}

// characters counts user-perceived grapheme clusters in text.
func characters(text string) int {
	count := 0
	for rest := text; rest != ""; count++ {
		cluster, _ := ansi.FirstGraphemeCluster(rest, ansi.GraphemeWidth)
		if cluster == "" {
			break
		}
		rest = rest[len(cluster):]
	}
	return count
}

// expanded expands leading ~ or ~user paths using the OS user database.
func expanded(text string) string {
	if !strings.HasPrefix(text, "~") || text == "~" || strings.HasPrefix(text, "~/") || strings.HasPrefix(text, `~\`) {
		return fsx.ExpandHome(text)
	}
	name, rest := text[1:], ""
	if at := strings.IndexFunc(name, func(r rune) bool { return r == '/' || r == filepath.Separator }); at >= 0 {
		name, rest = name[:at], name[at:]
	}
	if account, err := user.Lookup(name); err == nil && account.HomeDir != "" {
		return account.HomeDir + rest
	}
	return text
}

// folderOf validates and resolves a project folder path, rejecting files, disk roots, and home directories.
func folderOf(text string) (string, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", errors.New("Provide the folder as an absolute path, such as ~/code/site.")
	}
	path := expanded(text)
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%s is not an absolute path. Provide an absolute path, such as ~/code/site.", text)
	}
	path = filepath.Clean(path)
	folder, err := fsx.Real(path)
	if err == nil {
		var info os.FileInfo
		if info, err = os.Stat(folder); err == nil && !info.IsDir() {
			return "", fmt.Errorf("%s is a file, not a folder.", filepath.Clean(path))
		}
	}
	switch {
	case errors.Is(err, fs.ErrPermission):
		return "", fmt.Errorf("Cannot open folder %s due to missing read permission.", filepath.Clean(path))
	case err != nil:
		return "", fmt.Errorf("Folder %s does not exist on this computer.", filepath.Clean(path))
	case filepath.Dir(folder) == folder:
		return "", fmt.Errorf("%s is a filesystem root and cannot be a project folder. Choose a subdirectory.", folder)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		home = fsx.Resolved(home)
		switch {
		case key(home) == key(folder):
			return "", errors.New("Your home directory cannot be a project folder because all subdirectories would match. Choose a " +
				"specific project directory.")
		case holds(folder, home):
			return "", fmt.Errorf("%s contains your home directory, so all your directories would match. Choose a specific project "+
				"directory.", folder)
		}
	}
	return folder, nil
}

// key normalizes a path for case-aware comparison.
func key(path string) string {
	return folded(filepath.Clean(path))
}

// folded lowercases text on case-folding filesystems.
func folded(text string) string {
	if folding {
		return strings.ToLower(text)
	}
	return text
}

// holds reports whether folder equals path or is an ancestor of path.
func holds(folder, path string) bool {
	folder, path = key(folder), key(path)
	return path == folder || strings.HasPrefix(path, strings.TrimSuffix(folder, string(filepath.Separator))+string(filepath.Separator))
}
