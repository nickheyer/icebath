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
	slugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	idPattern   = regexp.MustCompile(`^p_[0-9a-f]{8}$`)
	// Runs of what is neither a lower case letter nor a digit, which slugs and the words of branches turn into dashes
	titleWords = regexp.MustCompile(`[^a-z0-9]+`)
)

// Whether the file systems of this system fold case as they come, so two names that differ in case alone name one file: those of Windows
// and macOS
const folding = runtime.GOOS == "windows" || runtime.GOOS == "darwin"

// Slug of a project as typed, made lower case and checked: an error the user reads when it can't be one
func Slug(text string) (string, error) {
	text = strings.TrimSpace(text)
	slug := strings.ToLower(text)
	switch {
	case slug == "":
		return "", errors.New("Give a project slug, such as payments.")
	case !slugPattern.MatchString(slug):
		return "", fmt.Errorf("%s is not a valid project slug. A slug has up to 64 lower case letters, digits, dashes and underscores, and "+
			"starts with a letter or a digit.", strconv.Quote(text))
	}
	if err := reserved(slug); err != nil {
		return "", err
	}
	return slug, nil
}

// Why a slug of the right form still can't be one of a project: it stands for no project, reads like an id, or would start branches icebath
// keeps for its own. nil when it can
func reserved(slug string) error {
	switch {
	case slug == "none":
		return errors.New("none is reserved and can't be a project slug. Choose another.")
	case idPattern.MatchString(slug):
		return fmt.Errorf("%s can't be a project slug because it looks like a project id. Choose another.", slug)
	case worktrees.Claimed(slug + "/"):
		return fmt.Errorf("%s can't be a project slug: its task branches would start with %s/, a prefix that icebath reserves for its own "+
			"branches. Choose another.", slug, slug)
	}
	return nil
}

// Slug made of the name: lower case letters and digits, each run of anything else a dash, 64 at most. Project when nothing is left, and
// project- before one that can't be a slug of its own
func slugify(name string) string {
	slug := strings.Trim(titleWords.ReplaceAllString(strings.ToLower(strings.TrimSpace(name)), "-"), "-_")
	if slug = strings.Trim(slug[:min(len(slug), 64)], "-_"); slug == "" {
		slug = "project"
	}
	if reserved(slug) != nil {
		slug = "project-" + slug
		slug = strings.Trim(slug[:min(len(slug), 64)], "-_")
	}
	return slug
}

// Slug made from the base that no project holds, that can be one and that names no branch of the repository the project's tasks branch in:
// the base, otherwise the base numbered from 2 on, cut so the whole fits 64
func unique(projects []Project, base string, heads map[string]bool) string {
	slug := base
	for n := 2; slugged(projects, slug) >= 0 || reserved(slug) != nil || heads[folded(slug)]; n++ {
		suffix := "-" + strconv.Itoa(n)
		slug = strings.TrimRight(base[:min(len(base), 64-len(suffix))], "-_") + suffix
	}
	return slug
}

// Place of the project holding the slug, archived ones too, -1 for none
func slugged(projects []Project, slug string) int {
	return slices.IndexFunc(projects, func(project Project) bool { return project.Slug == slug })
}

// Local branches of the repository the folder is in, each as this system compares the names of files, none outside one. A slug that names
// one can't start the branches of tasks, as git makes no branch inside the name of another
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

// Branch of a task of the project of the slug, valid for git by its making: the slug, a slash and the task's id, then a dash and the words
// of the title in lower case letters and digits joined by dashes, 40 characters of them at most, when it has any
func Branch(slug, task, title string) string {
	branch := slug + "/" + task
	words := strings.Trim(titleWords.ReplaceAllString(strings.ToLower(title), "-"), "-")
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

// No project the text names: the text, and the slugs of the projects there are
type Unknown struct {
	Ref   string
	Slugs []string
}

func (e *Unknown) Error() string {
	if len(e.Slugs) == 0 {
		return fmt.Sprintf("There is no project %s. No projects exist yet.", e.Ref)
	}
	return fmt.Sprintf("There is no project %s. The projects are %s.", e.Ref, strs.And(e.Slugs))
}

// A folder a project holds already: the folder, and the project that holds it
type Taken struct {
	Folder  string
	Project Project
}

func (e *Taken) Error() string {
	if e.Project.Archived {
		return fmt.Sprintf("The folder %s belongs to the archived project %s. Delete that project, or restore it to work in it.",
			filepath.Clean(e.Folder), e.Project.Title())
	}
	return fmt.Sprintf("The folder %s already belongs to the project %s.", filepath.Clean(e.Folder), e.Project.Title())
}

// Slugs of the projects, in their order
func slugs(projects []Project) []string {
	out := make([]string, 0, len(projects))
	for _, project := range projects {
		out = append(out, project.Slug)
	}
	return out
}

// Place of the project of the id among the projects, archived ones too, the id in any case: an *Unknown when none has it
func index(projects []Project, id string) (int, error) {
	if id = strings.TrimSpace(id); id == "" {
		return -1, errors.New("Give the project's name, slug or id.")
	}
	if at := slices.IndexFunc(projects, func(project Project) bool { return strings.EqualFold(project.ID, id) }); at >= 0 {
		return at, nil
	}
	return -1, &Unknown{Ref: id, Slugs: slugs(projects)}
}

// Name of a project as typed, its spaces made single
func named(text string) (string, error) {
	name := strings.Join(strings.Fields(text), " ")
	switch {
	case name == "":
		return "", errors.New("A project needs a name.")
	case utf8.RuneCountInString(name) > 80:
		return "", errors.New("The name is over the 80 character limit for project names.")
	case controls(name, false):
		return "", errors.New("A project name can't contain control characters.")
	}
	return name, nil
}

// about returns the project's purpose as typed, trimmed, with its line breaks kept. It is empty when no purpose is given
func about(text string) (string, error) {
	text = strings.TrimSpace(strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(text))
	switch {
	case utf8.RuneCountInString(text) > 1000:
		return "", errors.New("The purpose is over the 1000 character limit for project purposes.")
	case controls(text, true):
		return "", errors.New("A project purpose can't contain control characters.")
	}
	return text, nil
}

// Mark of a project as typed, trimmed, empty for none: up to 4 characters as a user counts them, an emoji of several code points one
func mark(text string) (string, error) {
	text = strings.TrimSpace(text)
	switch {
	case characters(text) > 4 || utf8.RuneCountInString(text) > 64:
		return "", errors.New("A project mark is at most 4 characters, such as an emoji.")
	case controls(text, false):
		return "", errors.New("A project mark can't contain control characters.")
	}
	return text, nil
}

// Label of a folder as typed, its spaces made single, empty for none
func labelOf(text string) (string, error) {
	label := strings.Join(strings.Fields(text), " ")
	switch {
	case utf8.RuneCountInString(label) > 40:
		return "", errors.New("A folder label is at most 40 characters.")
	case controls(label, false):
		return "", errors.New("A folder label can't contain control characters.")
	}
	return label, nil
}

// Whether the text holds a control character, such as an escape a terminal acts on rather than shows. Line breaks and tabs aside where they
// are kept
func controls(text string, breaks bool) bool {
	return strings.ContainsFunc(text, func(r rune) bool { return unicode.IsControl(r) && !(breaks && (r == '\n' || r == '\t')) })
}

// How many characters the text has as a user counts them, an emoji made of several code points one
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

// Path as typed with a leading ~ written out: the home folder for ~ alone or before a separator, the home folder of the user of the name
// for ~name. Left as it is when there is no such home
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

// folderOf returns the typed folder for a project: an absolute path, or one starting with ~ for a home folder, cleaned and with its links
// resolved. It must be a folder on this computer, and not a disk's top folder, the home folder or a folder that contains it.
func folderOf(text string) (string, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", errors.New("Give the folder as an absolute path, such as ~/code/site.")
	}
	path := expanded(text)
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%s is not an absolute path. Give the folder as an absolute path, such as ~/code/site.", text)
	}
	path = filepath.Clean(path)
	folder, err := filepath.EvalSymlinks(path)
	if err == nil {
		var info os.FileInfo
		if info, err = os.Stat(folder); err == nil && !info.IsDir() {
			return "", fmt.Errorf("%s is a file, not a folder.", filepath.Clean(path))
		}
	}
	switch {
	case errors.Is(err, fs.ErrPermission):
		return "", fmt.Errorf("The folder %s can't be opened because you have no read access. Give a folder you can open.", filepath.Clean(path))
	case err != nil:
		return "", fmt.Errorf("There is no folder %s on this computer.", filepath.Clean(path))
	case filepath.Dir(folder) == folder:
		return "", fmt.Errorf("%s is a disk root, which can't be a project folder. Give the actual work folder.", folder)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		home = fsx.Resolved(home)
		switch {
		case key(home) == key(folder):
			return "", errors.New("Your home folder can't be a project folder because every folder under it would be in the project. Give the " +
				"actual work folder.")
		case holds(folder, home):
			return "", fmt.Errorf("%s contains your home folder, so all your folders would be in the project. Give the actual work "+
				"folder.", folder)
		}
	}
	return folder, nil
}

// Path as every comparison of paths here reads it: cleaned, and in lower case where the file systems fold case
func key(path string) string {
	return folded(filepath.Clean(path))
}

// Text as this system's file systems compare names: in lower case where they fold case
func folded(text string) string {
	if folding {
		return strings.ToLower(text)
	}
	return text
}

// Whether the folder is the path or holds it
func holds(folder, path string) bool {
	folder, path = key(folder), key(path)
	return path == folder || strings.HasPrefix(path, strings.TrimSuffix(folder, string(filepath.Separator))+string(filepath.Separator))
}
