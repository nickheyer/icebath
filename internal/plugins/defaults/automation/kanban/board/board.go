package board

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	filesconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/files/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/projects"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/worktrees"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Board every folder of boards has, which can't be removed
const Default = "default"

// Home returns the absolute folder the boards of this computer are kept in.
func Home(cfg *config.Config) string {
	return cfg.GetPath(kanbanconfig.Folder)
}

// What a board is, as its board.json keeps it
type Board struct {
	Slug        string `json:"slug"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Icon        string `json:"icon"`
	Color       string `json:"color"`
	// Repository a worktree task with no folder of its own is made in
	Workdir string `json:"default_workdir,omitempty"`
	// Project the board's new tasks are linked to, by its id, empty for none
	Project  string `json:"project_id,omitempty"`
	Created  int64  `json:"created_at"`
	Archived bool   `json:"archived"`
	// Writable lists the folders its workers change without asking when a task names none.
	Writable []string `json:"writable,omitempty"`
}

// Fields of a board to set, nil keeping what it holds
type BoardSpec struct {
	Name, Description, Icon, Color, Workdir *string
	// Project by its id, slug or name; empty, none or - for none
	Project *string
	// Writable replaces the board's default Writable folders.
	Writable *[]string
}

// The boards of this computer: their folders, their open stores, and the hosts the board works through
type Boards struct {
	// Settings every profile shares, which hold those of the boards
	config *config.Config
	points *hooks.Hooks
	host   *runner.Runner
	trees  *worktrees.Worktrees
	// Projects tasks and boards are linked to
	projects *projects.Projects
	// Folder of the boards, read from the settings the first time it is needed, once they are read, as it can't change while icebath runs
	once sync.Once
	home string
	// Held while a board is made, changed, removed, imported or repaired and a store opened or closed, and over the fields below
	mu sync.Mutex
	// Stores opened so far, by slug
	stores map[string]*Store
	// Every store was closed as icebath stops, and none opens again
	closed bool
	// Files whose journal could not be a write-ahead log, warned of once
	warned map[string]bool
	// Damaged files an open refused, by path, refused again with no check while they stay as they were
	refused map[string]damaged
	// Held over what was read of the files below and nothing else, so a read never waits on a change of the boards
	files sync.Mutex
	// Each board.json as last read, by path
	boardFiles map[string]readFile
	// Profiles of this computer as last listed, and the folder of profiles as it was then
	profiles     []string
	profilesSeen stamp
	// born closes when a board store opens, and is then replaced.
	born chan struct{}
	// watchOnce adds watchedFolders to the runner's watch, and awaiting counts the services in Await.
	watchOnce sync.Once
	awaiting  atomic.Int32
	// stirred closes when a store here commits a write, and is then replaced. stirMu alone guards it, because a write may run under mu.
	stirMu  sync.Mutex
	stirred chan struct{}
}

func New(cfg *config.Config, points *hooks.Hooks, host *runner.Runner, trees *worktrees.Worktrees, places *projects.Projects) *Boards {
	return &Boards{config: cfg, points: points, host: host, trees: trees, projects: places, stores: map[string]*Store{},
		warned: map[string]bool{}, refused: map[string]damaged{}, boardFiles: map[string]readFile{}, born: make(chan struct{}),
		stirred: make(chan struct{})}
}

// Stirred returns a channel that closes when a store here next commits a write.
func (b *Boards) Stirred() <-chan struct{} {
	b.stirMu.Lock()
	defer b.stirMu.Unlock()
	return b.stirred
}

// stir closes the channel from Stirred once a write commits.
func (b *Boards) stir() {
	b.stirMu.Lock()
	defer b.stirMu.Unlock()
	close(b.stirred)
	b.stirred = make(chan struct{})
}

// DataFiles returns each made board's database and log file, which another icebath's write changes.
func (b *Boards) DataFiles() []string {
	boards := filepath.Join(b.root(), "boards")
	entries, _ := os.ReadDir(boards)
	var files []string
	for _, entry := range entries {
		if entry.IsDir() && slugPattern.MatchString(entry.Name()) && b.Made(entry.Name()) {
			db := filepath.Join(boards, entry.Name(), "kanban.db")
			files = append(files, db, db+"-wal")
		}
	}
	return files
}

// Born returns a channel that closes when this process next opens or makes a board.
func (b *Boards) Born() <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.born
}

// Await returns true once a live board exists, and false when the context ends first.
// A board this process opens wakes it through Born, and one another icebath makes through the runner's watch.
func (b *Boards) Await(ctx context.Context) bool {
	b.watchOnce.Do(func() { b.host.Watch(b.watchedFolders) })
	b.awaiting.Add(1)
	defer b.awaiting.Add(-1)
	for {
		// Both channels are taken before the look, so a board made between the two still wakes the wait
		born, shifted := b.Born(), b.host.Shifted()
		if b.Any() {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-born:
		case <-shifted:
		}
	}
}

// watchedFolders returns the boards folder and the default board's folder, and while a service awaits a board, every board's folder.
func (b *Boards) watchedFolders() []string {
	boards := filepath.Join(b.root(), "boards")
	folders := []string{boards, b.Folder(Default)}
	if b.awaiting.Load() == 0 {
		return folders
	}
	entries, _ := os.ReadDir(boards)
	for _, entry := range entries {
		if entry.IsDir() && entry.Name() != Default {
			folders = append(folders, filepath.Join(boards, entry.Name()))
		}
	}
	return folders
}

// Any reports whether a live board has its file or database in the boards folder.
func (b *Boards) Any() bool {
	if b.Made(Default) && b.live(Default) {
		return true
	}
	entries, _ := os.ReadDir(filepath.Join(b.root(), "boards"))
	for _, entry := range entries {
		if slug := entry.Name(); entry.IsDir() && slugPattern.MatchString(slug) && b.Made(slug) && b.live(slug) {
			return true
		}
	}
	return false
}

var (
	ErrNoBoard = errors.New("There is no such board. /kanban boards lists the boards.")
	ErrNoTask  = errors.New("There is no such task on the board. /kanban list shows its tasks.")
)

// What a slug may be: lower case letters, digits, dashes and underscores, up to 64, starting with a letter or a digit
var slugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// Slug of a board as typed, made lower case and checked: an error the person reads when it can't be one
func Slug(text string) (string, error) {
	slug := strings.ToLower(strings.TrimSpace(text))
	switch {
	case slug == "":
		return "", errors.New("Name the board by its slug. /kanban boards lists the boards.")
	case !slugPattern.MatchString(slug):
		return "", fmt.Errorf("%s can't be the slug of a board. A slug has up to 64 lower case letters, digits, dashes and underscores, "+
			"and starts with a letter or a digit.", strconv.Quote(strings.TrimSpace(text)))
	}
	return slug, nil
}

// Folder of the boards
func (b *Boards) root() string {
	b.once.Do(func() { b.home = Home(b.config) })
	return b.home
}

// Slug as typed, checked, or the board in use for none
func (b *Boards) pick(slug string) (string, error) {
	if strings.TrimSpace(slug) == "" {
		return b.Current(), nil
	}
	return Slug(slug)
}

// Name of a board whose board.json names none: the words of its slug, each with a capital
func named(slug string) string {
	var words []string
	for _, word := range strings.FieldsFunc(slug, func(r rune) bool { return r == '-' || r == '_' }) {
		words = append(words, strs.Capital(word))
	}
	if len(words) == 0 {
		return slug
	}
	return strings.Join(words, " ")
}

// Text of a file without the byte order mark some editors put at its start
func unmarked(data []byte) string {
	return strings.TrimPrefix(string(data), string(rune(0xfeff)))
}

// Board a board.json holds, its name the slug's words where it names none
func readBoard(path string) (Board, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Board{}, err
	}
	var board Board
	if err := json.Unmarshal([]byte(unmarked(data)), &board); err != nil {
		return Board{}, err
	}
	board.Name = cmp.Or(strings.TrimSpace(board.Name), named(board.Slug))
	return board, nil
}

// What tells whether a file or a folder changed since it was read: its version just before it was read (fsx.Settled), kept only from one
// settled then, as one changed a moment ago may change again without its version moving
type stamp struct {
	version string
}

// Whether the one at the path is the one read and unchanged since: the version taken now, settled, is the one kept
func (s stamp) same(version string, settled bool) bool {
	return settled && s.version != "" && s.version == version
}

// Most board.json files kept as read at once, past which they are all let go
const keptBoards = 256

// A board.json as read, kept while it stays as it was
type readFile struct {
	stamp stamp
	board Board
}

// Board a board.json holds as readBoard reads it, read again only once the file changed
func (b *Boards) boardFile(path string) (Board, error) {
	version, settled := fsx.Settled(path)
	b.files.Lock()
	kept, ok := b.boardFiles[path]
	if version == "" {
		delete(b.boardFiles, path)
	}
	b.files.Unlock()
	if ok && kept.stamp.same(version, settled) {
		return kept.board, nil
	}
	board, err := readBoard(path)
	b.files.Lock()
	defer b.files.Unlock()
	if err != nil || version == "" || !settled {
		delete(b.boardFiles, path)
		return board, err
	}
	if len(b.boardFiles) >= keptBoards {
		clear(b.boardFiles)
	}
	b.boardFiles[path] = readFile{stamp: stamp{version: version}, board: board}
	return board, nil
}

// Lets go of what was read of the board.json at the path, as it is written
func (b *Boards) forgetFile(path string) {
	b.files.Lock()
	defer b.files.Unlock()
	delete(b.boardFiles, path)
}

// What board.json of the slug holds, the slug's words as its name where a file of it does not read; false when the board is not there,
// the default board always being there
func (b *Boards) meta(slug string) (Board, bool) {
	path := filepath.Join(b.Folder(slug), "board.json")
	board, err := b.boardFile(path)
	switch {
	case err == nil:
		board.Slug = slug
		board.Name = cmp.Or(strings.TrimSpace(board.Name), named(slug))
		return board, true
	case errors.Is(err, fs.ErrNotExist):
		return Board{Slug: slug, Name: named(slug)}, slug == Default
	}
	log.Debug().Str("board", slug).Str("path", path).Err(err).Msg("A board's board.json does not read, so the board is shown by its slug")
	return Board{Slug: slug, Name: named(slug)}, true
}

// Whether the board of the slug is there and not archived
func (b *Boards) live(slug string) bool {
	board, ok := b.meta(slug)
	return ok && !board.Archived
}

// Made reports whether the board's folder holds its board file or its database.
func (b *Boards) Made(slug string) bool {
	folder := b.Folder(slug)
	return fsx.Exists(filepath.Join(folder, "board.json")) || fsx.Exists(filepath.Join(folder, "kanban.db"))
}

// Writes board.json of the board, its time of making set the first time
func (b *Boards) save(board *Board) error {
	if board.Created == 0 {
		board.Created = time.Now().Unix()
	}
	data, err := json.MarshalIndent(board, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(b.Folder(board.Slug), "board.json")
	defer b.forgetFile(path)
	return fsx.Replace(path, append(data, '\n'), 0o600)
}

// Folder a board's worktrees are made in as typed: a whole path to a folder of this computer, empty for none
func workdirOf(text string) (string, error) {
	path := strings.TrimSpace(text)
	if path == "" {
		return "", nil
	}
	path = filepath.Clean(fsx.ExpandHome(path))
	switch {
	case !filepath.IsAbs(path):
		return "", fmt.Errorf("The repository of a board's worktrees is a whole path, such as ~/code/project, and %s is not one.",
			strings.TrimSpace(text))
	case !fsx.IsDir(path):
		return "", fmt.Errorf("There is no folder %s on this computer.", path)
	}
	return path, nil
}

// Sets on the board the fields the spec sets, the workdir checked first
func (spec BoardSpec) apply(board *Board) error {
	if spec.Workdir != nil {
		workdir, err := workdirOf(*spec.Workdir)
		if err != nil {
			return err
		}
		board.Workdir = workdir
	}
	if spec.Name != nil {
		board.Name = cmp.Or(strings.TrimSpace(*spec.Name), named(board.Slug))
	}
	if spec.Writable != nil {
		folders, err := filesconfig.JobFolders(*spec.Writable)
		if err != nil {
			return err
		}
		board.Writable = folders
	}
	for _, field := range []struct {
		to   *string
		from *string
	}{{&board.Description, spec.Description}, {&board.Icon, spec.Icon}, {&board.Color, spec.Color}} {
		if field.from != nil {
			*field.to = strings.TrimSpace(*field.from)
		}
	}
	return nil
}

// Boards, the default first, then by name; archived ones too when asked
func (b *Boards) List(archived bool) ([]Board, error) {
	first, _ := b.meta(Default)
	entries, err := os.ReadDir(filepath.Join(b.root(), "boards"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var rest []Board
	for _, entry := range entries {
		slug := entry.Name()
		if !entry.IsDir() || slug == Default || !slugPattern.MatchString(slug) {
			continue
		}
		board, ok := b.meta(slug)
		if !ok || board.Archived && !archived {
			continue
		}
		rest = append(rest, board)
	}
	slices.SortFunc(rest, func(x, y Board) int {
		return cmp.Or(cmp.Compare(strings.ToLower(x.Name), strings.ToLower(y.Name)), cmp.Compare(x.Slug, y.Slug))
	})
	return append([]Board{first}, rest...), nil
}

// Board of the slug, the board in use for none; ErrNoBoard when there is none
func (b *Boards) Board(slug string) (Board, error) {
	slug, err := b.pick(slug)
	if err != nil {
		return Board{}, err
	}
	board, ok := b.meta(slug)
	if !ok {
		return Board{}, ErrNoBoard
	}
	return board, nil
}

// Makes the board, or brings back one archived under the slug; the board, and whether it was made now
func (b *Boards) Create(slug string, spec BoardSpec) (Board, bool, error) {
	slug, err := Slug(slug)
	if err != nil {
		return Board{}, false, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	found, exists := b.meta(slug)
	board := found
	if err := spec.apply(&board); err != nil {
		return Board{}, false, err
	}
	// The project is found before an archived board comes back, so a project that can't be bound leaves the board as it was
	project := ""
	if spec.Project != nil {
		if project, err = b.projectOf(*spec.Project); err != nil {
			return Board{}, false, err
		}
	}
	restored := exists && found.Archived
	if restored {
		if board, err = b.restore(slug, found, spec); err != nil {
			return Board{}, false, err
		}
	}
	was := board.Project
	if spec.Project != nil {
		board.Project = project
	}
	board.Archived = false
	if err := b.save(&board); err != nil {
		return Board{}, false, err
	}
	if _, err := b.opened(slug); err != nil {
		return Board{}, false, err
	}
	// The project asked is read again after the write, and so is the one a board brought back from its archive is bound to, which was
	// archived or deleted while the board was, as archiving a project lets go only of the boards that are not archived
	if spec.Project != nil || restored {
		if err := b.unbound(&board, was, spec.Project != nil); err != nil {
			return Board{}, false, err
		}
	}
	return board, !exists, nil
}

// Folders the board of the slug was archived to, the newest first, each holding the board.json of that slug
func (b *Boards) archives(slug string) []string {
	folder := filepath.Join(b.root(), "boards", "_archived")
	entries, err := os.ReadDir(folder)
	if err != nil {
		return nil
	}
	type archived struct {
		path      string
		at, count int64
	}
	var found []archived
	for _, entry := range entries {
		rest, ok := strings.CutPrefix(entry.Name(), slug+"-")
		if !entry.IsDir() || !ok {
			continue
		}
		stamp, count, _ := strings.Cut(rest, "-")
		at, err := strconv.ParseInt(stamp, 10, 64)
		if err != nil {
			continue
		}
		n, _ := strconv.ParseInt(count, 10, 64)
		path := filepath.Join(folder, entry.Name())
		// The slug of another board may start with this one's and a dash, so the board.json inside says whose it is
		if held, err := readBoard(filepath.Join(path, "board.json")); err == nil && held.Slug == slug {
			found = append(found, archived{path: path, at: at, count: n})
		}
	}
	slices.SortFunc(found, func(x, y archived) int { return cmp.Or(cmp.Compare(y.at, x.at), cmp.Compare(y.count, x.count)) })
	out := make([]string, len(found))
	for i, a := range found {
		out[i] = a.path
	}
	return out
}

// Brings back the newest folder the board of the slug was archived to in place of its tombstone, the fields of the spec set over what it
// held; the tombstone with the fields of the spec when no archived folder of it is left. The tombstone is left as it was when the folder
// can't come back. Called holding the lock of the boards
func (b *Boards) restore(slug string, tomb Board, spec BoardSpec) (Board, error) {
	archives := b.archives(slug)
	board := tomb
	if len(archives) == 0 {
		if err := spec.apply(&board); err != nil {
			return Board{}, err
		}
		return board, nil
	}
	folder := b.Folder(slug)
	putBack := func() {
		if err := b.save(&tomb); err != nil {
			log.Warn().Str("board", slug).Err(err).
				Msg("The record of an archived board could not be put back after the board failed to come back")
		}
	}
	if err := os.Remove(filepath.Join(folder, "board.json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return Board{}, err
	}
	if err := os.Remove(folder); err != nil && !errors.Is(err, fs.ErrNotExist) {
		putBack()
		return Board{}, fmt.Errorf("The folder %s holds more than the record of the archived board, so the board was not brought back. "+
			"Move what it holds elsewhere, then bring the board back with /kanban boards create %s.", folder, slug)
	}
	if err := os.Rename(archives[0], folder); err != nil {
		putBack()
		return Board{}, err
	}
	board, _ = b.meta(slug)
	if err := spec.apply(&board); err != nil {
		return Board{}, err
	}
	log.Info().Str("board", slug).Str("from", archives[0]).Msg("Brought an archived board back")
	return board, nil
}

// Changes the fields of the board the spec sets
func (b *Boards) Change(slug string, spec BoardSpec) (Board, error) {
	slug, err := b.pick(slug)
	if err != nil {
		return Board{}, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	board, ok := b.meta(slug)
	if !ok || board.Archived {
		return Board{}, ErrNoBoard
	}
	if err := spec.apply(&board); err != nil {
		return Board{}, err
	}
	was := board.Project
	if spec.Project != nil {
		if board.Project, err = b.projectOf(*spec.Project); err != nil {
			return Board{}, err
		}
	}
	if err := b.save(&board); err != nil {
		return Board{}, err
	}
	if spec.Project != nil {
		if err := b.unbound(&board, was, true); err != nil {
			return Board{}, err
		}
	}
	return board, nil
}

// Archives the board to a folder of its own under boards/_archived, or deletes it for good: the folder it moved to, empty for a delete
func (b *Boards) Remove(slug string, archive bool) (string, error) {
	slug, err := Slug(slug)
	if err != nil {
		return "", err
	}
	if slug == Default {
		return "", errors.New("The default board can't be removed.")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	board, ok := b.meta(slug)
	switch {
	case !ok:
		return "", ErrNoBoard
	case board.Archived && archive:
		return "", fmt.Errorf("The board %s is archived already. /kanban boards remove %s --delete deletes it for good.", slug, slug)
	}
	if !board.Archived {
		if err := b.idle(slug); err != nil {
			return "", err
		}
	}
	if current, err := os.ReadFile(filepath.Join(b.root(), "current")); err == nil {
		if used, err := Slug(unmarked(current)); err == nil && used == slug {
			os.Remove(filepath.Join(b.root(), "current"))
		}
	}
	folder := b.Folder(slug)
	if !archive {
		if err := os.RemoveAll(folder); err != nil {
			return "", err
		}
		// A board deleted for good takes the folders it was archived to with it
		for _, path := range b.archives(slug) {
			if err := os.RemoveAll(path); err != nil {
				return "", err
			}
		}
		return "", nil
	}
	parent := filepath.Join(b.root(), "boards", "_archived")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", err
	}
	stamp := time.Now().Unix()
	target := filepath.Join(parent, fmt.Sprintf("%s-%d", slug, stamp))
	for n := 1; fsx.Lexists(target); n++ {
		target = filepath.Join(parent, fmt.Sprintf("%s-%d-%d", slug, stamp, n))
	}
	if err := os.Rename(folder, target); err != nil {
		return "", err
	}
	board.Archived = true
	if err := b.save(&board); err != nil {
		return target, err
	}
	return target, nil
}

// Closes the store of a board about to go, refused while a worker of this icebath or another runs one of its tasks. Called holding the
// lock of the boards
func (b *Boards) idle(slug string) error {
	s, err := b.opened(slug)
	if err != nil {
		// A file that can't be opened runs no task
		return nil
	}
	held, err := s.Held(context.Background())
	if err != nil {
		return err
	}
	for _, task := range held {
		if s.Alive(task.ID) {
			return fmt.Errorf("A worker runs the task %s of the board %s now. Wait for it to end, or stop it with /kanban --board %s "+
				"reclaim %s, then remove the board.", task.ID, slug, slug, task.ID)
		}
	}
	delete(b.stores, slug)
	return s.close()
}

// Slug of the board in use, the default when none is set or the one set is gone or archived
func (b *Boards) Current() string {
	data, err := os.ReadFile(filepath.Join(b.root(), "current"))
	if err != nil {
		return Default
	}
	slug, err := Slug(unmarked(data))
	if err != nil || !b.live(slug) {
		return Default
	}
	return slug
}

// Makes the board the one in use
func (b *Boards) Use(slug string) error {
	slug, err := Slug(slug)
	if err != nil {
		return err
	}
	if !b.live(slug) {
		return ErrNoBoard
	}
	return fsx.Write(filepath.Join(b.root(), "current"), []byte(slug+"\n"), 0o600)
}

// Store of the board, the board in use for no slug, opened the first time; ErrNoBoard for a board that is not there or is archived
func (b *Boards) Open(slug string) (*Store, error) {
	slug, err := b.pick(slug)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.opened(slug)
}

// Store of a board that is there and not archived, opened the first time; one another icebath archived meanwhile is closed, and one whose
// file another program replaced or removed opens the file now there. Called holding the lock of the boards
func (b *Boards) opened(slug string) (*Store, error) {
	if b.closed {
		return nil, errors.New("The boards are closed, as icebath is stopping.")
	}
	board, ok := b.meta(slug)
	s, open := b.stores[slug]
	if !ok || board.Archived {
		if open {
			delete(b.stores, slug)
			s.close()
		}
		return nil, ErrNoBoard
	}
	if open {
		if !s.unchanged() {
			if err := s.reopen(context.Background()); err != nil {
				return nil, err
			}
		}
		return s, nil
	}
	if slug == Default && !fsx.Exists(filepath.Join(b.Folder(slug), "board.json")) {
		if err := b.save(&board); err != nil {
			return nil, err
		}
	}
	s, err := b.openStore(context.Background(), slug, b.Folder(slug))
	if err != nil {
		return nil, err
	}
	b.stores[slug] = s
	close(b.born)
	b.born = make(chan struct{})
	return s, nil
}

// Folder of the board
func (b *Boards) Folder(slug string) string {
	if slug == "" {
		slug = b.Current()
	}
	return filepath.Join(b.root(), "boards", slug)
}

// Runs the hooks of the event under the settings of the profile, the shared settings when it is no profile of this computer, the task
// the event is about on the context
func (b *Boards) Fire(ctx context.Context, profile, task string, event hooks.Event) {
	b.points.Fire(hooks.WithBoardTask(ctx, task), b.Settings(profile), event)
}

// Whether the profile is one of this computer, the default always
func (b *Boards) known(name string) bool {
	return name == profile.Default || b.config.Exists(name)
}

// Settings of the profile, the shared settings for none or one that is not there
func (b *Boards) Settings(profile string) *config.Config {
	if profile == "" || !b.known(profile) {
		return b.config
	}
	return b.config.In(profile)
}

// Host runs go through
func (b *Boards) Host() *runner.Runner {
	return b.host
}

// Running tasks of every board by profile, and in all. A board that can't be opened or read is left out, so one damaged or busy board
// does not hold back the count of the others
func (b *Boards) Running(ctx context.Context) (map[string]int, int, error) {
	boards, err := b.List(false)
	if err != nil {
		return nil, 0, err
	}
	counts, total := map[string]int{}, 0
	for _, board := range boards {
		s, err := b.Open(board.Slug)
		if err != nil {
			log.Debug().Str("board", board.Slug).Err(err).Msg("A board was left out of the count of running tasks, as it can't be opened")
			continue
		}
		// The board's counts are added only once its read went through whole
		each, sum := map[string]int{}, 0
		err = s.read(ctx, func(q sqlitex.Querier) error {
			clear(each)
			sum = 0
			rows, err := q.QueryContext(ctx, `SELECT assignee, COUNT(*) FROM tasks WHERE status = ? GROUP BY assignee`, Running)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var assignee string
				var n int
				if err := rows.Scan(&assignee, &n); err != nil {
					return err
				}
				each[assignee] += n
				sum += n
			}
			return rows.Err()
		})
		if err != nil {
			log.Warn().Str("board", board.Slug).Err(err).Msg("A board was left out of the count of running tasks, as it can't be read")
			continue
		}
		for assignee, n := range each {
			counts[assignee] += n
		}
		total += sum
	}
	return counts, total, nil
}

// Profiles of this computer, the default first
func (b *Boards) Profiles() []string {
	names, err := b.profileNames()
	if err != nil {
		log.Warn().Err(err).Msg("The profiles of this computer could not be listed for the board")
		return []string{profile.Default}
	}
	return names
}

// Profiles of this computer as profile.Names lists them, listed again only once their folder changed: a profile made, removed or renamed
// adds or takes away an entry of the folder, which moves the folder's version; listed on each call while it changed a moment ago
func (b *Boards) profileNames() ([]string, error) {
	version, settled := fsx.Settled(filepath.Dir(b.config.ProfileDir(profile.Default)))
	b.files.Lock()
	names, seen := b.profiles, b.profilesSeen
	b.files.Unlock()
	if seen.same(version, settled) {
		return slices.Clone(names), nil
	}
	names, err := profile.Names(b.config)
	if err != nil || version == "" || !settled {
		return names, err
	}
	b.files.Lock()
	b.profiles, b.profilesSeen = slices.Clone(names), stamp{version: version}
	b.files.Unlock()
	return names, nil
}

// Closes every store; Open fails after it
func (b *Boards) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	var errs []error
	for slug, s := range b.stores {
		errs = append(errs, s.close())
		delete(b.stores, slug)
	}
	return errors.Join(errs...)
}
