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
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/projects"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Default is the built-in board slug that cannot be removed.
const Default = "default"

// Home returns the root directory for local boards.
func Home(cfg *config.Config) string {
	return cfg.GetPath(kanbanconfig.Folder)
}

// Board represents board metadata persisted in board.json.
type Board struct {
	Slug        string `json:"slug"`
	Name        string `json:"name"`
	Description string `json:"description"`
	// Default git repository path for worktree tasks without an explicit path.
	Workdir string `json:"default_workdir,omitempty"`
	// Default project ID linked to new tasks, or empty.
	Project  string `json:"project_id,omitempty"`
	Created  int64  `json:"created_at"`
	Archived bool   `json:"archived"`
	// Default writable directories granted to task workers when unspecified.
	Writable []string `json:"writable,omitempty"`
}

// BoardSpec specifies fields to update on a board. A nil field is left unchanged.
type BoardSpec struct {
	Name, Description, Workdir *string
	// Project ID, slug, or name. Empty, "none", or "-" clears the binding.
	Project *string
	// Replaces the board's default writable folders.
	Writable *[]string
}

// Boards manages local kanban board directories, open SQLite stores, and shared runtime services.
type Boards struct {
	// Shared configuration across all profiles.
	config *config.Config
	points *hooks.Hooks
	host   *runner.Runner
	trees  *worktrees.Worktrees
	// Project registry for board and task associations.
	projects *projects.Projects
	// Root boards directory, resolved once since it stays fixed for the process lifetime.
	once sync.Once
	home string
	// Guards board mutations, store open/close, and store/error state below.
	mu sync.Mutex
	// Open board stores keyed by slug.
	stores map[string]*Store
	// Set on shutdown to reject further Open calls.
	closed bool
	// Database paths already warned for falling back from WAL mode.
	warned map[string]bool
	// Corrupt database files keyed by path to skip re-checking while unchanged.
	refused map[string]damaged
	// Guards cached board.json metadata and profile listings independently of mu.
	files sync.Mutex
	// Cached board.json reads keyed by file path.
	boardFiles map[string]readFile
	// Cached local profile names and their directory version stamp.
	profiles     []string
	profilesSeen stamp
	// Closed and replaced whenever a board store opens.
	born chan struct{}
	// Registers watchedFolders once and tracks active Await callers.
	watchOnce sync.Once
	awaiting  atomic.Int32
	// Registers DataFiles with the runner's database watch once.
	dataOnce sync.Once
	// Board list followers, which have the runner watch every board folder.
	watching atomic.Int32
	// Closed and replaced on store write commits, guarded by stirMu because writes may hold mu.
	stirMu  sync.Mutex
	stirred chan struct{}
	// Closed and replaced when this process saves a board's metadata, changes the active board, or deletes a board, guarded by stirMu.
	shelved chan struct{}
}

func New(cfg *config.Config, points *hooks.Hooks, host *runner.Runner, trees *worktrees.Worktrees, places *projects.Projects) *Boards {
	return &Boards{config: cfg, points: points, host: host, trees: trees, projects: places, stores: map[string]*Store{},
		warned: map[string]bool{}, refused: map[string]damaged{}, boardFiles: map[string]readFile{}, born: make(chan struct{}),
		stirred: make(chan struct{}), shelved: make(chan struct{})}
}

// Shelved returns a channel that closes when this process next saves a board's metadata, changes the active board, or deletes a board.
func (b *Boards) Shelved() <-chan struct{} {
	b.stirMu.Lock()
	defer b.stirMu.Unlock()
	return b.shelved
}

// shelve closes the channel from Shelved once a board's metadata or the active board changed.
func (b *Boards) shelve() {
	b.stirMu.Lock()
	defer b.stirMu.Unlock()
	close(b.shelved)
	b.shelved = make(chan struct{})
}

// Watching has the runner watch the boards home and every board folder until release runs, so a board another icebath process makes,
// changes, archives or removes, and a change of the active board, closes the runner's Shifted channel.
func (b *Boards) Watching() (release func()) {
	b.watchOnce.Do(func() { b.host.Watch(b.watchedFolders) })
	b.watching.Add(1)
	return sync.OnceFunc(func() { b.watching.Add(-1) })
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

// Watched has the runner watch every made board's database files by name, once for the life of the process, so a write another icebath
// process makes on a board closes the runner's Shifted channel. Followers of board events and the notification service call it before
// they wait.
func (b *Boards) Watched() {
	b.dataOnce.Do(func() { b.host.WatchDatabases(b.DataFiles) })
}

// DataFiles returns the database file of each made board and its write-ahead log, which a write by another icebath process changes.
func (b *Boards) DataFiles() []string {
	boards := filepath.Join(b.root(), "boards")
	entries, _ := os.ReadDir(boards)
	var files []string
	for _, entry := range entries {
		if entry.IsDir() && validSlug(entry.Name()) && b.Made(entry.Name()) {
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
		// Snapshot channels before checking Any so concurrent creation still wakes Await.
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

// watchedFolders returns the boards folder and the default board's folder, and while a service awaits a board or a client follows the
// boards, every board's folder. Followers of the boards also watch the boards home, which holds the file naming the active board.
func (b *Boards) watchedFolders() []string {
	boards := filepath.Join(b.root(), "boards")
	folders := []string{boards, b.Folder(Default)}
	if b.watching.Load() > 0 {
		folders = append(folders, b.root())
	}
	if b.awaiting.Load() == 0 && b.watching.Load() == 0 {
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
		if slug := entry.Name(); entry.IsDir() && validSlug(slug) && b.Made(slug) && b.live(slug) {
			return true
		}
	}
	return false
}

var (
	ErrNoBoard = errors.New("Board not found. Run /kanban boards to list boards.")
	ErrNoTask  = errors.New("Task not found. Run /kanban list to view tasks.")
)

// slugLimit is the longest board slug, in bytes.
const slugLimit = 64

// validSlug reports whether slug is a valid board slug: 1-64 lowercase ASCII letters, digits, dashes, or underscores, starting with a
// letter or digit.
func validSlug(slug string) bool {
	if slug == "" || len(slug) > slugLimit {
		return false
	}
	for i := range len(slug) {
		switch c := slug[i]; {
		case 'a' <= c && c <= 'z', '0' <= c && c <= '9':
		case (c == '_' || c == '-') && i > 0:
		default:
			return false
		}
	}
	return true
}

// Slug normalizes and validates a board slug.
func Slug(text string) (string, error) {
	slug := strings.ToLower(strings.TrimSpace(text))
	switch {
	case slug == "":
		return "", errors.New("Board slug is required. Run /kanban boards to list boards.")
	case !validSlug(slug):
		return "", fmt.Errorf("%s is not a valid board slug. Use 1-64 lowercase letters, digits, dashes, or underscores, "+
			"starting with a letter or digit.", strconv.Quote(strings.TrimSpace(text)))
	}
	return slug, nil
}

// root returns the cached boards home directory.
func (b *Boards) root() string {
	b.once.Do(func() { b.home = Home(b.config) })
	return b.home
}

// pick validates slug or falls back to the active default board when empty.
func (b *Boards) pick(slug string) (string, error) {
	if strings.TrimSpace(slug) == "" {
		return b.Current(), nil
	}
	return Slug(slug)
}

// named derives a title-cased display name from a board slug.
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

// unmarked strips a leading UTF-8 BOM from data.
func unmarked(data []byte) string {
	return strings.TrimPrefix(string(data), string(rune(0xfeff)))
}

// readBoard parses a board.json file, deriving Name from Slug if omitted.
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

// stamp records a settled filesystem version for cache invalidation.
type stamp struct {
	version string
}

// same reports whether the settled version matches the cached stamp.
func (s stamp) same(version string, settled bool) bool {
	return settled && s.version != "" && s.version == version
}

// Maximum cached board.json entries before clearing the cache.
const keptBoards = 256

// readFile pairs a cached Board with its filesystem version stamp.
type readFile struct {
	stamp stamp
	board Board
}

// boardFile returns cached board.json metadata, reloading only when the file changes.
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

// forgetFile invalidates the cached board.json entry at path.
func (b *Boards) forgetFile(path string) {
	b.files.Lock()
	defer b.files.Unlock()
	delete(b.boardFiles, path)
}

// meta loads board metadata for slug, always synthesizing Default if missing on disk.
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
	log.Debug().Str("board", slug).Str("path", path).Err(err).Msg("Failed to read board.json, falling back to slug display name")
	return Board{Slug: slug, Name: named(slug)}, true
}

// live reports whether slug exists and is not archived.
func (b *Boards) live(slug string) bool {
	board, ok := b.meta(slug)
	return ok && !board.Archived
}

// Made reports whether the board directory contains board.json or kanban.db.
func (b *Boards) Made(slug string) bool {
	folder := b.Folder(slug)
	return fsx.Exists(filepath.Join(folder, "board.json")) || fsx.Exists(filepath.Join(folder, "kanban.db"))
}

// save writes board.json atomically and sets Created if unset.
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
	if err := fsx.Replace(path, append(data, '\n'), 0o600); err != nil {
		return err
	}
	b.shelve()
	return nil
}

// workdirOf validates and normalizes a board's default repository path.
func workdirOf(text string) (string, error) {
	path := strings.TrimSpace(text)
	if path == "" {
		return "", nil
	}
	path = filepath.Clean(fsx.ExpandHome(path))
	switch {
	case !filepath.IsAbs(path):
		return "", fmt.Errorf("Board worktree repository must be an absolute path such as ~/code/project, got %s.",
			strings.TrimSpace(text))
	case !fsx.IsDir(path):
		return "", fmt.Errorf("Directory %s does not exist.", path)
	}
	return path, nil
}

// apply validates and copies non-nil fields from spec onto board.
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
		folders, err := toolsconfig.JobFolders(*spec.Writable)
		if err != nil {
			return err
		}
		board.Writable = folders
	}
	for _, field := range []struct {
		to   *string
		from *string
	}{{&board.Description, spec.Description}} {
		if field.from != nil {
			*field.to = strings.TrimSpace(*field.from)
		}
	}
	return nil
}

// List returns all boards (Default first, then sorted by name), optionally including archived boards.
func (b *Boards) List(archived bool) ([]Board, error) {
	first, _ := b.meta(Default)
	entries, err := os.ReadDir(filepath.Join(b.root(), "boards"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var rest []Board
	for _, entry := range entries {
		slug := entry.Name()
		if !entry.IsDir() || slug == Default || !validSlug(slug) {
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

// Board returns metadata for slug (or the active board if empty), or ErrNoBoard if missing.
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

// Exists refuses creating a board over an active board with the same slug, which would rewrite that board.
type Exists struct {
	Slug string
}

func (e *Exists) Error() string {
	return fmt.Sprintf("Board %s already exists. Select it from the list or choose another short name.", e.Slug)
}

// Create creates a new board or restores an archived board with the same slug, returning whether it was newly created (false means
// restored). An active board with the slug is left untouched and refused with *Exists.
func (b *Boards) Create(slug string, spec BoardSpec) (Board, bool, error) {
	slug, err := Slug(slug)
	if err != nil {
		return Board{}, false, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	found, exists := b.meta(slug)
	if exists && !found.Archived {
		return Board{}, false, &Exists{Slug: slug}
	}
	board := found
	if err := spec.apply(&board); err != nil {
		return Board{}, false, err
	}
	// Validate project binding before unarchiving so a bad project leaves the archived board untouched.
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
	// Re-verify project binding after save to catch concurrent archival or deletion.
	if spec.Project != nil || restored {
		if err := b.unbound(&board, was, spec.Project != nil); err != nil {
			return Board{}, false, err
		}
	}
	return board, !exists, nil
}

// archives returns archived directory paths for slug sorted newest first.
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
		// Confirm exact slug ownership via board.json because another slug may share a prefix.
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

// restore moves the newest archived directory back into place over its tombstone. The caller holds b.mu.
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
				Msg("Failed to restore board tombstone after unarchive failure")
		}
	}
	if err := os.Remove(filepath.Join(folder, "board.json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return Board{}, err
	}
	if err := os.Remove(folder); err != nil && !errors.Is(err, fs.ErrNotExist) {
		putBack()
		return Board{}, fmt.Errorf("Directory %s contains extra files besides board.json, so the board was not restored. "+
			"Move the extra files elsewhere and run /kanban boards create %s.", folder, slug)
	}
	if err := os.Rename(archives[0], folder); err != nil {
		putBack()
		return Board{}, err
	}
	board, _ = b.meta(slug)
	if err := spec.apply(&board); err != nil {
		return Board{}, err
	}
	log.Info().Str("board", slug).Str("from", archives[0]).Msg("Restored archived board")
	return board, nil
}

// Change updates an active board's metadata fields.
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

// Remove archives a board under boards/_archived or permanently deletes it.
func (b *Boards) Remove(slug string, archive bool) (string, error) {
	slug, err := Slug(slug)
	if err != nil {
		return "", err
	}
	if slug == Default {
		return "", errors.New("The default board cannot be removed.")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	board, ok := b.meta(slug)
	switch {
	case !ok:
		return "", ErrNoBoard
	case board.Archived && archive:
		return "", fmt.Errorf("Board %s is already archived. Run /kanban boards remove %s --delete to delete it permanently.", slug, slug)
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
		// Permanent deletion also removes the snapshots an earlier archive left.
		for _, path := range b.archives(slug) {
			if err := os.RemoveAll(path); err != nil {
				return "", err
			}
		}
		b.shelve()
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

// idle closes the board store if no live worker is running a task on it. The caller holds b.mu.
func (b *Boards) idle(slug string) error {
	s, err := b.opened(slug)
	if err != nil {
		// Unreadable databases have no active tasks.
		return nil
	}
	held, err := s.Held(context.Background())
	if err != nil {
		return err
	}
	for _, task := range held {
		if s.Alive(task.ID) {
			return fmt.Errorf("Task %s on board %s has an active worker. Wait for it to finish or run /kanban --board %s "+
				"reclaim %s before removing the board.", task.ID, slug, slug, task.ID)
		}
	}
	delete(b.stores, slug)
	return s.close()
}

// Current returns the active default board slug, falling back to Default if unset or unavailable.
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

// Use sets slug as the active default board.
func (b *Boards) Use(slug string) error {
	slug, err := Slug(slug)
	if err != nil {
		return err
	}
	if !b.live(slug) {
		return ErrNoBoard
	}
	if err := fsx.Write(filepath.Join(b.root(), "current"), []byte(slug+"\n"), 0o600); err != nil {
		return err
	}
	b.shelve()
	return nil
}

// Open returns the Store for slug (or the current board if empty), opening it if needed.
func (b *Boards) Open(slug string) (*Store, error) {
	slug, err := b.pick(slug)
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.opened(slug)
}

// opened returns or opens the Store for an active board, reloading if replaced on disk. The caller holds b.mu.
func (b *Boards) opened(slug string) (*Store, error) {
	if b.closed {
		return nil, errors.New("Boards are closed during shutdown.")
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

// Folder returns the directory path for board slug (or the current board if empty).
func (b *Boards) Folder(slug string) string {
	if slug == "" {
		slug = b.Current()
	}
	return filepath.Join(b.root(), "boards", slug)
}

// Fire dispatches a board hook event using the profile's configuration with the task ID in context.
func (b *Boards) Fire(ctx context.Context, profile, task string, event hooks.Event) {
	b.points.Fire(hooks.WithBoardTask(ctx, task), b.Settings(profile), event)
}

// known reports whether name is a configured local profile (or Default).
func (b *Boards) known(name string) bool {
	return name == profile.Default || b.config.Exists(name)
}

// Settings returns the Config for profile, or the shared Config if empty or unknown.
func (b *Boards) Settings(profile string) *config.Config {
	if profile == "" || !b.known(profile) {
		return b.config
	}
	return b.config.In(profile)
}

// Host returns the runner used to execute board tasks and commands.
func (b *Boards) Host() *runner.Runner {
	return b.host
}

// Running counts running tasks per profile and in total across all active boards, skipping unreadable boards.
func (b *Boards) Running(ctx context.Context) (map[string]int, int, error) {
	boards, err := b.List(false)
	if err != nil {
		return nil, 0, err
	}
	counts, total := map[string]int{}, 0
	for _, board := range boards {
		s, err := b.Open(board.Slug)
		if err != nil {
			log.Debug().Str("board", board.Slug).Err(err).Msg("Skipped board in running task count: failed to open")
			continue
		}
		// Accumulate counts into the totals only after the board query succeeds.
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
			log.Warn().Str("board", board.Slug).Err(err).Msg("Skipped board in running task count: query failed")
			continue
		}
		for assignee, n := range each {
			counts[assignee] += n
		}
		total += sum
	}
	return counts, total, nil
}

// Profiles returns local profile names with Default first.
func (b *Boards) Profiles() []string {
	names, err := b.profileNames()
	if err != nil {
		log.Warn().Err(err).Msg("Failed to list local profiles for board")
		return []string{profile.Default}
	}
	// A profile a plugin runs elsewhere is served by another host, so this board neither lists nor assigns it.
	return slices.DeleteFunc(slices.Clone(names), func(name string) bool { return profile.AwayAt(b.config.ProfileDir(name)) != nil })
}

// profileNames returns cached profile names, refreshing when the profile directory changes.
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

// Close closes all open board stores and rejects subsequent Open calls.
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
