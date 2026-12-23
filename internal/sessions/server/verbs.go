package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions/export"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/rpcerr"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Verbs runs /storage and /search with the work the SessionService handlers do and answers with the lines their streams send, so a
// chat app, a client and a program in another language all get the same result.
type Verbs struct {
	s *service
}

// verbsOf returns the verbs that run on s.
func verbsOf(s *service) *Verbs {
	return &Verbs{s: s}
}

// Service returns the SessionService handler the verbs run on, which the agent creates, branches and deletes sessions through.
func (v *Verbs) Service() sessionsv1connect.SessionServiceHandler {
	return v.s
}

// Asker says who asked for a /storage or /search command and where.
type Asker struct {
	// Config is the profile the command is about.
	Config *config.Config
	// Folder is the working folder of the session the command was typed in, which relative folders are read against.
	Folder string
	// Platform is the surface the command came from. A command from a chat app names no file or folder of the server's computer.
	Platform string
}

// StorageUsage is the usage of /storage.
const StorageUsage = "[stats|delete|archive|export|restore|import|optimize|rebuild|check|repair|rescue|journal|refresh|prompts|markers|" +
	"retitle|empty|help] ..."

// Limits of what /storage and /search list: the sessions a preview names, the matches a search lists, and the importable conversations
// an import lists.
const (
	previewShown = 15
	searchShown  = 10
	importShown  = 20
)

// The options every filter of /storage takes, one per condition ParseFilter reads, and the switches of a delete and an archive.
const (
	conditionValues = "idle title source folder recent after before model provider branch ended user chat kind messages tokens calls cost zone"
	conditionFlags  = "archived pinned running"
)

// storageGuide is the /storage help text.
const storageGuide = "**/storage**: look after the sessions of a profile and the store that holds them.\n" +
	"\n" +
	"  `stats`                          Counts, size, place and health of the store\n" +
	"  `delete [conditions] [apply]`     Preview the sessions a filter matches, and delete them with apply\n" +
	"  `archive [conditions] [apply]`    Preview, and archive with apply. Needs a condition besides --idle\n" +
	"  `export [<session>] [options]`    Save sessions as md, jsonl, html, qmd, trace or trajectory, or upload one\n" +
	"  `restore <file>`                  Import the sessions of a JSONL backup that the profile lacks\n" +
	"  `import [<agent> [<number>]]`     List other agents, their conversations, and import one\n" +
	"  `optimize`                        Compact the search index and the database file\n" +
	"  `rebuild [keep] [apply]`          Rebuild the search index in less space, compacting unless keep\n" +
	"  `check`                           Check that the database opens cleanly, changing nothing\n" +
	"  `repair [nobackup]`               Repair a damaged database, backing it up first unless nobackup\n" +
	"  `rescue <file> [<output>]`        Copy readable sessions of a damaged file into a new database\n" +
	"  `journal wal|delete [<file>]`     Switch the journal mode of the database\n" +
	"  `refresh [<session>]`             Make sessions rebuild their system prompt on their next message\n" +
	"  `prompts [<session>] [apply]`     Find stored system prompts that lack tool guidance, and clear them with apply\n" +
	"  `markers [apply] [nobackup]`      Find replies saved as bare tool markers, and clear them with apply\n" +
	"  `retitle [apply]`                 Find sessions titled after their opening skill, and retitle them with apply\n" +
	"  `empty [apply]`                   Find old empty sessions, and delete them with apply\n" +
	"\n" +
	"Conditions: --idle, --recent, --after and --before take a date or a span such as 30 for 30 days, 5h or 2w. --messages, --tokens " +
	"and --calls take a count or a range such as 10-200, 10+ or -200, and --cost an amount or a range. --title, --source, --model, " +
	"--provider, --branch, --ended, --user, --chat and --kind take text, --folder a folder, and --zone the time zone of dates. " +
	"--archived and --pinned include those sessions in a delete, and --running includes running sessions in an archive. A task that " +
	"another icebath process blocks runs anyway with force. Use /storage help <command> for its usage."

// storageVerb is one /storage command.
type storageVerb struct {
	name, usage string
	// flags and values name the options the command takes without and with a value.
	flags, values string
	// paths marks a command that names files or folders of the server's computer, which a chat app may not do.
	paths bool
	run   func(c *storageCall) (string, error)
}

// storageCall is one run of a /storage command.
type storageCall struct {
	ctx   context.Context
	asker Asker
	slash.Given
}

// catalog returns the /storage commands in help order.
func (v *Verbs) catalog() []storageVerb {
	return []storageVerb{
		{name: "stats", usage: "stats", run: v.stats},
		{name: "delete", usage: "delete [conditions] [--archived] [--pinned] [apply] [force]", flags: conditionFlags,
			values: conditionValues, run: v.deleted},
		{name: "archive", usage: "archive [conditions] [--running] [apply]", flags: conditionFlags, values: conditionValues,
			run: v.archived},
		{name: "export", usage: "export [<session>] [--format md|jsonl|html|qmd|trace|trajectory] [--output <path>] [conditions] " +
			"[--prompts] [--lineage] [--raw] [--force] [--delete] [--upload] [--public] [--token <token>] [--keep] [--preview]",
			flags: conditionFlags + " prompts lineage raw force delete upload public keep preview", values: conditionValues + " format output token",
			run: v.exported},
		{name: "restore", usage: "restore <file>", paths: true, run: v.restored},
		{name: "import", usage: "import [<agent> [<number>]]", run: v.imported},
		{name: "optimize", usage: "optimize [force]", run: v.optimized},
		{name: "rebuild", usage: "rebuild [keep] [apply] [force]", run: v.rebuilt},
		{name: "check", usage: "check", run: v.checked},
		{name: "repair", usage: "repair [nobackup] [force]", run: v.repaired},
		{name: "rescue", usage: "rescue <file> [<output>] [partial] [--report <file>] [--scratch <folder>] [--batch <rows>]",
			values: "report scratch batch", paths: true, run: v.rescued},
		{name: "journal", usage: "journal wal|delete [<file>] [force]", run: v.journaled},
		{name: "refresh", usage: "refresh [<session>]", run: v.refreshed},
		{name: "prompts", usage: "prompts [<session>] [apply]", run: v.prompted},
		{name: "markers", usage: "markers [apply] [nobackup]", run: v.marked},
		{name: "retitle", usage: "retitle [apply]", run: v.retitled},
		{name: "empty", usage: "empty [apply]", run: v.emptied},
	}
}

// Storage runs the words of a /storage command for the asker's profile and answers with text. No words answer with the store's stats.
func (v *Verbs) Storage(ctx context.Context, asker Asker, line string) (string, error) {
	words, err := strs.Chat(line)
	if err != nil {
		return slash.Answered("", slash.Wrong("storage", StorageUsage, err.Error()))
	}
	if len(words) > 0 && slash.Helping(words[0].Text) {
		if len(words) == 1 {
			return storageGuide, nil
		}
		found, ok := v.find(words[1].Text)
		if !ok {
			return slash.Answered("", v.unknown(words[1].Text))
		}
		return "/storage " + found.usage, nil
	}
	name, rest := "stats", words
	if len(words) > 0 && !strings.HasPrefix(words[0].Text, "-") {
		name, rest = strings.ToLower(words[0].Text), words[1:]
	}
	found, ok := v.find(name)
	if !ok {
		return slash.Answered("", v.unknown(name))
	}
	if slash.Asked(rest, 0) {
		return "/storage " + found.usage, nil
	}
	if found.paths && !surface.IsDirect(asker.Platform) {
		return "", errors.New("/storage " + found.name + " names files of the server's computer, so it runs only in an icebath client, " +
			"not in a chat app.")
	}
	given, err := slash.Parse("storage", found.name, found.usage, slash.Options{Flags: found.flags, Values: found.values}, line, rest)
	if err != nil {
		return slash.Answered("", err)
	}
	return slash.Answered(found.run(&storageCall{ctx: ctx, asker: asker, Given: given}))
}

// unknown returns the usage error for a /storage command that does not exist.
func (v *Verbs) unknown(word string) error {
	return slash.Wrong("storage", StorageUsage, "/storage has no command "+strs.Typed(word)+". Run /storage help for the list.")
}

// find looks a /storage command up by name.
func (v *Verbs) find(word string) (storageVerb, bool) {
	word = strings.ToLower(word)
	for _, found := range v.catalog() {
		if found.name == word {
			return found, true
		}
	}
	return storageVerb{}, false
}

// profile returns the profile the call is about.
func (c *storageCall) profile() string {
	return c.asker.Config.Profile()
}

// said reports whether the call was given word, such as apply or force, as a positional word.
func (c *storageCall) said(word string) bool {
	return slices.ContainsFunc(c.Words, func(given string) bool { return strings.EqualFold(given, word) })
}

// others returns the positional words of the call that are none of the keywords it takes.
func (c *storageCall) others(keywords ...string) []string {
	return slices.DeleteFunc(slices.Clone(c.Words), func(given string) bool {
		return slices.ContainsFunc(keywords, func(keyword string) bool { return strings.EqualFold(given, keyword) })
	})
}

// only refuses the call when it was given positional words other than keywords.
func (c *storageCall) only(keywords ...string) error {
	if extra := c.others(keywords...); len(extra) > 0 {
		takes := "takes no other words"
		if len(keywords) > 0 {
			takes = "takes only " + strs.Or(keywords)
		}
		return c.Wrong("This command " + takes + ", not " + strs.Typed(strings.Join(extra, " ")) + ".")
	}
	return nil
}

// filter reads the condition options of the call into a filter for use, starting idle at the profile's retention for a delete that
// names no condition. It returns the filter and its summary, or the problems of the text as one error.
func (c *storageCall) filter(use sessionsv1.FilterUse) (*sessionsv1.Filter, string, error) {
	values := map[string]string{}
	for _, key := range strings.Fields(conditionValues) {
		if key != "zone" && c.Has(key) {
			values[key] = c.Value(key)
		}
	}
	for _, key := range strings.Fields(conditionFlags) {
		if c.Has(key) {
			values[key] = "true"
		}
	}
	if use == sessionsv1.FilterUse_FILTER_USE_DELETE && len(values) == 0 {
		values[condIdle] = strconv.Itoa(keptFor(c.asker.Config))
	}
	parsed := parseFilter(c.asker.Config, &sessionsv1.ParseFilterRequest{Values: values, Use: use, Base: c.asker.Folder,
		Zone: c.Value("zone")}, time.Now())
	if problems := parsed.GetProblems(); len(problems) > 0 {
		lines := make([]string, 0, len(problems))
		for _, problem := range problems {
			if key := problem.GetKey(); key != "" {
				lines = append(lines, "--"+key+": "+problem.GetError())
				continue
			}
			lines = append(lines, problem.GetError())
		}
		return nil, "", errors.New(strings.Join(lines, "\n"))
	}
	return parsed.GetFilter(), parsed.GetSummary(), nil
}

// sessionLine writes a session of a preview on one line: its ID, when it was last used, where it came from and its title.
func sessionLine(session *sessionsv1.Session) string {
	at := session.GetUpdated()
	if at == nil {
		at = session.GetCreated()
	}
	when := ""
	if at != nil {
		when = at.AsTime().Local().Format(shownTime) + ", "
	}
	title := strs.Line(safetext.CleanText(session.GetTitle()))
	if title == "" {
		title = strs.Line(safetext.CleanText(session.GetPreview()))
	}
	return fmt.Sprintf("- %s (%s%s, %s): %s", session.GetId(), when, cmp.Or(session.GetSource(), "unknown source"),
		strs.Count(int(session.GetMessages()), "message"), cmp.Or(title, "untitled"))
}

// previewed writes the sessions a filter matched, at most previewShown of them and the count of the rest.
func previewed(sessions []*sessionsv1.Session) []string {
	lines := make([]string, 0, min(len(sessions), previewShown)+1)
	for _, session := range sessions[:min(len(sessions), previewShown)] {
		lines = append(lines, sessionLine(session))
	}
	if left := len(sessions) - previewShown; left > 0 {
		lines = append(lines, "And "+strs.Count(left, "more session")+".")
	}
	return lines
}

// contended reports whether err says another icebath process holds the session store, which force overrides.
func contended(err error) bool {
	_, refused := fault.Refused(err)
	return err != nil && !refused && connect.CodeOf(err) == connect.CodeAborted
}

// forceText tells how to run a task anyway that another icebath process blocked.
const forceText = "Run the same command with force to run it anyway. Another icebath process writing to the session store may pause until " +
	"it finishes."

// stats answers /storage stats: the profile's counts, where its sessions come from, and the size, place, mode and health of the store.
func (v *Verbs) stats(c *storageCall) (string, error) {
	if err := c.only(); err != nil {
		return "", err
	}
	stats, err := v.s.Stats(c.ctx, &sessionsv1.StatsRequest{Profile: c.profile()})
	if err != nil {
		return "", err
	}
	lines := []string{fmt.Sprintf("Profile %s holds %s with %s.", stats.GetProfile(), strs.Count(int(stats.GetSessions()), "session"),
		strs.Count(int(stats.GetMessages()), "message"))}
	for _, source := range stats.GetSources() {
		if source.GetSessions() > 0 {
			lines = append(lines, fmt.Sprintf("- %s: %s", cmp.Or(source.GetSource(), "unknown source"),
				strs.Count(int(source.GetSessions()), "session")))
		}
	}
	if path := stats.GetPath(); path != "" {
		mode := strings.ToLower(cmp.Or(stats.GetJournalMode(), "delete")) + " journal mode"
		if strings.EqualFold(stats.GetJournalMode(), "wal") {
			mode = "write-ahead log"
		}
		lines = append(lines, fmt.Sprintf("The store takes %s at %s, in %s.", strs.Size(float64(stats.GetBytes())), path, mode))
	}
	if health := stats.GetHealth(); health.GetStatus() != "" && health.GetStatus() != "ok" {
		lines = append(lines, "The store is "+health.GetStatus()+": "+strs.Sentence(cmp.Or(health.GetDetail(), "it could not be read"))+
			" Run /storage check, then /storage repair.")
	}
	if indexing := stats.GetIndexing(); indexing != nil {
		lines = append(lines, fmt.Sprintf("The search index is being rebuilt, %d%% done.", indexing.GetPercent()))
	} else if stats.GetRebuild().GetPending() || stats.GetSearchTeardownPending() {
		lines = append(lines, "A rebuild of the search index is unfinished. Run /storage rebuild to finish it.")
	}
	if exports := stats.GetExports(); exports != "" {
		lines = append(lines, "Exports go to "+exports+" unless an export names another place.")
	}
	return strings.Join(lines, "\n"), nil
}

// deleted answers /storage delete: the sessions the filter matches, and with apply the deletion of exactly those sessions.
func (v *Verbs) deleted(c *storageCall) (string, error) {
	if err := c.only("apply", "force"); err != nil {
		return "", err
	}
	filter, summary, err := c.filter(sessionsv1.FilterUse_FILTER_USE_DELETE)
	if err != nil {
		return "", err
	}
	preview, err := v.s.Prune(c.ctx, &sessionsv1.PruneRequest{Filter: filter, DryRun: true})
	if err != nil {
		return "", err
	}
	matches := preview.GetSessions()
	lines := []string{"Filter: " + summary + "."}
	if len(matches) == 0 {
		lines = append(lines, "No session matches, so nothing was deleted.")
	} else {
		lines = append(lines, strs.Agreeing(len(matches), "session", "matches", "match")+":")
		lines = append(lines, previewed(matches)...)
	}
	if pinned := int(preview.GetPinned()); pinned > 0 && !filter.GetIncludePinned() {
		lines = append(lines, strs.Agreeing(pinned, "pinned session", "matches", "match")+" too and stays, because it is pinned. "+
			"Add --pinned to delete pinned sessions.")
	}
	if owned := int(preview.GetOwned()); owned > 0 {
		lines = append(lines, strs.Agreeing(owned, "running session", "matches", "match")+" too and stays while it runs.")
	}
	if len(matches) == 0 {
		return strings.Join(lines, "\n"), nil
	}
	if !c.said("apply") {
		lines = append(lines, "Nothing was deleted. Run the same command with apply to delete these sessions. Their history cannot be "+
			"recovered.")
		return strings.Join(lines, "\n"), nil
	}
	chosen := proto.Clone(filter).(*sessionsv1.Filter)
	chosen.Ids = make([]string, len(matches))
	for i, session := range matches {
		chosen.Ids[i] = session.GetId()
	}
	done, err := v.s.Prune(c.ctx, &sessionsv1.PruneRequest{Filter: chosen, Force: c.said("force")})
	if contended(err) && !c.said("force") {
		return "", errors.New(strs.Sentence(rpcerr.Reason(c.ctx, err)) + " " + forceText)
	}
	if err != nil {
		return "", err
	}
	said := "Deleted " + strs.Count(int(done.GetDeleted()), "session") + "."
	if pinned := int(done.GetPinned()); pinned > 0 {
		said += " Kept " + strs.Count(pinned, "conversation") + " pinned since the preview."
	}
	if skipped := len(done.GetSkipped()); skipped > 0 {
		said += " Skipped " + strs.Count(skipped, "conversation") + " held by a running turn, queued work or another window."
	}
	if done.GetStoppedEarly() {
		said += " Another writer kept the session store busy, so the delete stopped early. Run it again for the rest."
	}
	return said, nil
}

// archived answers /storage archive: the sessions the filter matches, and with apply their archiving.
func (v *Verbs) archived(c *storageCall) (string, error) {
	if err := c.only("apply"); err != nil {
		return "", err
	}
	filter, summary, err := c.filter(sessionsv1.FilterUse_FILTER_USE_ARCHIVE)
	if err != nil {
		return "", err
	}
	preview, err := v.s.Archive(c.ctx, &sessionsv1.ArchiveRequest{Filter: filter, DryRun: true})
	if err != nil {
		return "", err
	}
	matches := preview.GetSessions()
	lines := []string{"Filter: " + summary + "."}
	if len(matches) == 0 {
		lines = append(lines, "No session matches, so nothing was archived.")
	} else {
		lines = append(lines, strs.Agreeing(len(matches), "session", "matches", "match")+":")
		lines = append(lines, previewed(matches)...)
	}
	if pinned := int(preview.GetPinned()); pinned > 0 {
		lines = append(lines, strs.Agreeing(pinned, "pinned session", "matches", "match")+" too and stays, because it is pinned.")
	}
	if owned := int(preview.GetOwned()); owned > 0 {
		lines = append(lines, strs.Agreeing(owned, "running session", "matches", "match")+" too and stays while it runs. Add --running "+
			"to archive running sessions.")
	}
	if len(matches) == 0 {
		return strings.Join(lines, "\n"), nil
	}
	if !c.said("apply") {
		lines = append(lines, "Nothing was archived. Run the same command with apply to archive these sessions. Archived sessions keep "+
			"their history and can be restored.")
		return strings.Join(lines, "\n"), nil
	}
	done, err := v.s.Archive(c.ctx, &sessionsv1.ArchiveRequest{Filter: filter})
	if err != nil {
		return "", err
	}
	said := "Archived " + strs.Count(int(done.GetArchived()), "session") + ". They are left out of session lists and can be restored."
	if owned := int(done.GetOwned()); owned > 0 {
		said += " Skipped " + strs.Count(owned, "session") + " running now."
	}
	return said, nil
}

// exported answers /storage export by running the export Save runs and answering with its lines.
func (v *Verbs) exported(c *storageCall) (string, error) {
	if len(c.Words) > 1 {
		return "", c.Wrong("Name at most one session, by its ID, a unique start of it, or its title in quotes.")
	}
	output := c.Value("output")
	if output == "-" {
		return "", errors.New("A slash command cannot hand files over. Leave --output out to save in the profile's exports folder, or " +
			"name a place on the server's computer.")
	}
	if (output != "" || c.Has("token")) && !surface.IsDirect(c.asker.Platform) {
		return "", errors.New("A chat app may not name a place on the server's computer or a token, which would stay in the chat. Run " +
			"this export in an icebath client, or save the token as " + export.TokenVariables[0] + " in the profile's keys file.")
	}
	request := &sessionsv1.SaveRequest{Format: c.Value("format"), Session: strs.First(c.Words), Profile: c.profile(), Output: output,
		Prompts: c.Has("prompts"), Lineage: c.Has("lineage"), Raw: c.Has("raw"), Redact: !c.Has("raw"), Force: c.Has("force"),
		DeleteAfter: c.Has("delete"), Upload: c.Has("upload"), Public: c.Has("public"), Token: c.Value("token"), KeepToken: c.Has("keep"),
		DryRun: c.Has("preview"), Base: c.asker.Folder}
	filtered := slices.ContainsFunc(append(strings.Fields(conditionValues), strings.Fields(conditionFlags)...), func(key string) bool {
		return key != "zone" && c.Has(key)
	})
	if filtered {
		filter, _, err := c.filter(sessionsv1.FilterUse_FILTER_USE_EXPORT)
		if err != nil {
			return "", err
		}
		request.Filter = filter
	}
	var lines []string
	var failure string
	err := v.s.save(c.ctx, request, func(response *sessionsv1.SaveResponse) error {
		line := strs.Line(safetext.CleanText(response.GetLine()))
		switch {
		case response.GetFailed():
			failure = line
		case len(response.GetMatches()) > 0:
			matches := response.GetMatches()
			lines = append(lines, strs.Count(len(matches), "session")+" would be saved:")
			lines = append(lines, previewed(matches)...)
		case line != "":
			lines = append(lines, line)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if failure != "" {
		return "", errors.New(strings.Join(append(lines, failure), "\n"))
	}
	return strings.Join(lines, "\n"), nil
}

// restored answers /storage restore by importing the sessions of a JSONL backup and answering with the lines Restore sends.
func (v *Verbs) restored(c *storageCall) (string, error) {
	path, err := c.One("Name the JSONL backup file to restore.")
	if err != nil {
		return "", err
	}
	var lines []string
	var failure string
	err = v.s.restore(c.ctx, &sessionsv1.RestoreRequest{Path: c.placed(path), Profile: c.profile()}, func(response *sessionsv1.RestoreResponse) error {
		line := strs.Line(safetext.CleanText(response.GetLine()))
		switch {
		case response.GetFailed():
			failure = line
		case line != "":
			lines = append(lines, line)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if failure != "" {
		return "", errors.New(strings.Join(append(lines, failure), "\n"))
	}
	return strings.Join(lines, "\n"), nil
}

// imported answers /storage import: the other agents whose conversations the server can import, the conversations of one, newest
// first and numbered, and the import of the one a number picks from that same listing.
func (v *Verbs) imported(c *storageCall) (string, error) {
	if len(c.Words) > 2 {
		return "", c.Wrong("Name an agent, and the number of a conversation of its listing.")
	}
	if len(c.Words) == 0 {
		found, err := v.s.Importers(c.ctx, &sessionsv1.ImportersRequest{Profile: c.profile()})
		if err != nil {
			return "", err
		}
		if len(found.GetImporters()) == 0 {
			return "No other agent with importable conversations is set up on the server's computer.", nil
		}
		lines := []string{"Agents whose conversations can be imported:"}
		for _, importer := range found.GetImporters() {
			lines = append(lines, fmt.Sprintf("- %s (%s), in %s", importer.GetName(), importer.GetTitle(), importer.GetFolder()))
		}
		return strings.Join(append(lines, "Run /storage import <agent> to list its conversations."), "\n"), nil
	}
	agent := c.Words[0]
	listed, err := v.s.Importable(c.ctx, &sessionsv1.ImportableRequest{Importer: agent, Limit: importShown, Profile: c.profile()})
	if err != nil {
		return "", err
	}
	conversations := listed.GetSessions()
	if len(c.Words) == 1 {
		if len(conversations) == 0 {
			return "No conversation of " + agent + " was found in " + listed.GetFolder() + ".", nil
		}
		lines := []string{fmt.Sprintf("Conversations of %s in %s, newest first:", agent, listed.GetFolder())}
		for i, found := range conversations {
			title := cmp.Or(strs.Line(safetext.CleanText(found.GetTitle())), strs.Line(safetext.CleanText(found.GetExcerpt())), "untitled")
			lines = append(lines, fmt.Sprintf("%d. %s (%s, %s, %s)", i+1, title, found.GetModified().AsTime().Local().Format(shownTime),
				strs.Count(int(found.GetMessages()), "message"), found.GetDirectory()))
		}
		return strings.Join(append(lines, "Run /storage import "+agent+" <number> to import one. icebath only reads these files."), "\n"), nil
	}
	n, err := strconv.Atoi(c.Words[1])
	if err != nil || n < 1 || n > len(conversations) {
		return "", c.Wrong(fmt.Sprintf("Pick a number from 1 to %d of /storage import %s.", len(conversations), agent))
	}
	adopted, err := v.s.Adopt(c.ctx, &sessionsv1.AdoptRequest{Handle: conversations[n-1].GetHandle(), Importer: agent, Profile: c.profile()})
	if err != nil {
		return "", err
	}
	if adopted.GetBefore() {
		return "This conversation was imported before, as session " + adopted.GetSessionId() + ".", nil
	}
	return "Imported the conversation of " + cmp.Or(adopted.GetTitle(), agent) + " as session " + adopted.GetSessionId() + ".", nil
}

// task runs a store maintenance task and answers with its lines. A task another icebath process blocked says how to run it anyway.
func (v *Verbs) task(c *storageCall, request *sessionsv1.MaintainRequest) (string, bool, error) {
	request.Profile = c.profile()
	var lines []string
	var last *sessionsv1.MaintainResponse
	err := v.s.maintain(c.ctx, request, func(response *sessionsv1.MaintainResponse) error {
		if line := strs.Line(safetext.CleanText(response.GetLine())); line != "" {
			lines = append(lines, line)
		}
		if response.GetDone() {
			last = response
		}
		return nil
	})
	if err != nil {
		return "", false, err
	}
	said := strings.Join(lines, "\n")
	switch {
	case last.GetFailed() && last.GetHeld() && !request.GetForce():
		return "", false, errors.New(said + "\n" + forceText)
	case last.GetFailed():
		return "", false, errors.New(cmp.Or(said, "The task failed."))
	}
	return said, last.GetUnneeded(), nil
}

// optimized answers /storage optimize: the search index merged and the database file compacted.
func (v *Verbs) optimized(c *storageCall) (string, error) {
	if err := c.only("force"); err != nil {
		return "", err
	}
	said, _, err := v.task(c, &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_OPTIMIZE, Force: c.said("force")})
	return said, err
}

// rebuilt answers /storage rebuild: the plan of a search index rebuild, and with apply the rebuild, compacting the file unless keep.
func (v *Verbs) rebuilt(c *storageCall) (string, error) {
	if err := c.only("keep", "apply", "force"); err != nil {
		return "", err
	}
	request := &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_OPTIMIZE_STORAGE, NoVacuum: c.said("keep"), Force: c.said("force"),
		DryRun: !c.said("apply")}
	said, unneeded, err := v.task(c, request)
	if err != nil || unneeded || c.said("apply") {
		return said, err
	}
	return said + "\nNothing was changed. Run the same command with apply to rebuild the index.", nil
}

// checked answers /storage check: whether the database opens cleanly, with nothing changed.
func (v *Verbs) checked(c *storageCall) (string, error) {
	if err := c.only(); err != nil {
		return "", err
	}
	said, _, err := v.task(c, &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_REPAIR, CheckOnly: true})
	return said, err
}

// repaired answers /storage repair: a damaged database repaired, every session kept, after a backup unless nobackup.
func (v *Verbs) repaired(c *storageCall) (string, error) {
	if err := c.only("nobackup", "force"); err != nil {
		return "", err
	}
	said, _, err := v.task(c, &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_REPAIR, Backup: !c.said("nobackup"),
		Force: c.said("force")})
	return said, err
}

// rescued answers /storage rescue: the readable sessions of a damaged file copied into a new database, or only checked without an
// output. The damaged file is never changed.
func (v *Verbs) rescued(c *storageCall) (string, error) {
	files := c.others("partial")
	if len(files) == 0 || len(files) > 2 {
		return "", c.Wrong("Name the damaged database file, and the new file to copy its sessions into.")
	}
	batch := 0
	if text := c.Value("batch"); text != "" {
		n, err := strconv.Atoi(text)
		if err != nil || n <= 0 {
			return "", c.Wrong("--batch takes a whole number of rows greater than 0.")
		}
		batch = n
	}
	request := &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_RECOVER, Path: c.placed(files[0]), CheckOnly: len(files) == 1,
		Report: c.placed(c.Value("report")), WorkDir: c.placed(c.Value("scratch")), ChunkSize: int32(cmp.Or(batch, rescueBatch))}
	if len(files) == 2 {
		request.Output, request.AllowPartial = c.placed(files[1]), c.said("partial")
	}
	said, _, err := v.task(c, request)
	return said, err
}

// rescueBatch is the number of rows a rescue copies per transaction unless --batch names another.
const rescueBatch = 1000

// journaled answers /storage journal: the database, or another icebath SQLite file, switched to the wal or delete journal mode.
func (v *Verbs) journaled(c *storageCall) (string, error) {
	words := c.others("force")
	if len(words) == 0 || len(words) > 2 {
		return "", c.Wrong("Name the journal mode, wal or delete, and optionally another icebath SQLite file.")
	}
	mode := strings.ToLower(words[0])
	if mode != "wal" && mode != "delete" {
		return "", c.Wrong("The journal mode is wal or delete, not " + strs.Typed(words[0]) + ".")
	}
	request := &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_JOURNAL_MODE, Mode: mode, Force: c.said("force")}
	if len(words) == 2 {
		if !surface.IsDirect(c.asker.Platform) {
			return "", errors.New("A chat app may not name a file of the server's computer. Run this in an icebath client.")
		}
		request.Path = c.placed(words[1])
	}
	said, _, err := v.task(c, request)
	return said, err
}

// refreshed answers /storage refresh: one session, or every session of the profile, rebuilds its system prompt on its next message.
func (v *Verbs) refreshed(c *storageCall) (string, error) {
	if len(c.Words) > 1 {
		return "", c.Wrong("Name at most one session.")
	}
	named := strs.First(c.Words)
	done, err := v.s.RefreshPrompts(c.ctx, &sessionsv1.RefreshPromptsRequest{SessionId: named, Profile: c.profile()})
	if err != nil {
		return "", err
	}
	n := int(done.GetSessions())
	switch {
	case named != "" && n == 0:
		return "That session has no saved system prompt. One is built on its next message.", nil
	case named != "":
		return "The session rebuilds its system prompt on its next message.", nil
	case n == 1:
		return "1 session rebuilds its system prompt on its next message.", nil
	}
	return strs.Count(n, "session") + " rebuild their system prompts on their next message.", nil
}

// prompted answers /storage prompts: the stored system prompts that lack tool guidance, and with apply their clearing, naming the
// sessions a running process held back and how to reach them.
func (v *Verbs) prompted(c *storageCall) (string, error) {
	named := c.others("apply")
	if len(named) > 1 {
		return "", c.Wrong("Name at most one session.")
	}
	request := &sessionsv1.RepairPromptsRequest{SessionId: strs.First(named), Profile: c.profile()}
	found, err := v.s.RepairPrompts(c.ctx, request)
	if err != nil {
		return "", err
	}
	findings := found.GetFindings()
	switch {
	case found.GetEmpty():
		return "No saved system prompt to clear.", nil
	case len(findings) == 0:
		said := "Every saved system prompt holds the tool guidance it needs."
		if n := len(found.GetUnverifiable()); n > 0 {
			said += " " + strs.Agreeing(n, "prompt", "has", "have") + " too little tool information to check."
		}
		return said, nil
	}
	lines := []string{strs.Agreeing(len(findings), "session", "has a system prompt", "have system prompts") + " missing tool guidance:"}
	for _, finding := range findings {
		lines = append(lines, "- "+finding.GetId()+": "+strs.Sentence(strs.Line(safetext.CleanText(finding.GetReason()))))
	}
	if !c.said("apply") {
		lines = append(lines, "Nothing was cleared. Run the same command with apply to clear them. Each one is rebuilt on its next "+
			"message, missing the prompt cache once.")
		return strings.Join(lines, "\n"), nil
	}
	request.SessionId, request.Apply = found.GetSessionId(), true
	cleared, err := v.s.RepairPrompts(c.ctx, request)
	if err != nil {
		return "", err
	}
	lines = []string{"Cleared " + strs.Count(len(cleared.GetCleared()), "system prompt") + ". Each cleared session rebuilds its " +
		"prompt on its next message."}
	if held := cleared.GetHeld(); len(held) > 0 {
		lines = append(lines, "Skipped "+strs.Count(len(held), "session")+" running in another window, another process or the server:")
		for _, finding := range held {
			lines = append(lines, "- "+finding.GetId()+": "+strs.Sentence(strs.Line(safetext.CleanText(finding.GetReason()))))
		}
		lines = append(lines, "These sessions keep their prompts. Run /storage refresh to make every session of the profile rebuild its "+
			"prompt on its next message, or run this again once they stop.")
	}
	return strings.Join(lines, "\n"), nil
}

// marked answers /storage markers: the replies some models saved as bare tool markers, and with apply their clearing after a backup
// unless nobackup.
func (v *Verbs) marked(c *storageCall) (string, error) {
	if err := c.only("apply", "nobackup"); err != nil {
		return "", err
	}
	return v.previewTask(c, &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_BARE_MARKERS, Backup: !c.said("nobackup")}, "clear them")
}

// retitled answers /storage retitle: the sessions titled after the skill they opened with, and with apply their titles derived again
// from their first message, keeping the titles a person chose.
func (v *Verbs) retitled(c *storageCall) (string, error) {
	if err := c.only("apply"); err != nil {
		return "", err
	}
	return v.previewTask(c, &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_RETITLE_SKILLS}, "retitle them")
}

// emptied answers /storage empty: the old empty sessions, and with apply their deletion.
func (v *Verbs) emptied(c *storageCall) (string, error) {
	if err := c.only("apply"); err != nil {
		return "", err
	}
	return v.previewTask(c, &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_SWEEP_EMPTY}, "delete them")
}

// previewTask runs a task as a dry run unless the call says apply, and says how to apply it after a dry run that found work.
func (v *Verbs) previewTask(c *storageCall, request *sessionsv1.MaintainRequest, act string) (string, error) {
	request.DryRun = !c.said("apply")
	said, unneeded, err := v.task(c, request)
	if err != nil || unneeded || !request.GetDryRun() {
		return said, err
	}
	return said + "\nNothing was changed. Run the same command with apply to " + act + ".", nil
}

// placed returns path as the server reads it: absolute, starting with ~ for the home folder of the server's user, or relative to the
// folder of the session the command was typed in. An empty path stays empty.
func (c *storageCall) placed(path string) string {
	if path == "" {
		return ""
	}
	path = fsx.ExpandHome(path)
	if filepath.IsAbs(path) || c.asker.Folder == "" {
		return path
	}
	return filepath.Join(c.asker.Folder, path)
}

// Search answers /search: the newest messages of the asker's profile's own sessions that match words, each with its session, who
// wrote it and whether the session runs elsewhere.
func (v *Verbs) Search(ctx context.Context, asker Asker, words string) (string, error) {
	words = strings.TrimSpace(words)
	if words == "" {
		return "Name what to search for, such as /search deploy script.", nil
	}
	found, err := v.s.Search(ctx, &sessionsv1.SearchRequest{Query: words, Limit: searchShown, Sort: "newest", Profile: asker.Config.Profile(),
		ExcludeSources: surface.Inner()})
	if err != nil {
		return "", err
	}
	hits := found.GetHits()
	if len(hits) == 0 {
		return "No message in the sessions of " + found.GetProfile() + " matches " + strs.Typed(words) + ".", nil
	}
	lines := []string{fmt.Sprintf("The newest %s for %s:", strs.Count(len(hits), "match"), strs.Typed(words))}
	for _, hit := range hits {
		title := cmp.Or(strs.Line(safetext.CleanText(hit.GetTitle())), hit.GetSessionId())
		line := fmt.Sprintf("- %s, %s (%s), %s: %s", title, hit.GetTime().AsTime().Local().Format(shownTime), hit.GetSessionId(), author(hit),
			strs.Line(safetext.CleanText(hit.GetSnippet())))
		if runs := elsewhere(hit.GetOwner()); runs != "" {
			line += " " + runs
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n"), nil
}

// author names who wrote the message of hit: the person, the model, or the tool whose result it is.
func author(hit *sessionsv1.Hit) string {
	switch hit.GetRole() {
	case sessionsv1.Role_ROLE_ASSISTANT:
		return "the model"
	case sessionsv1.Role_ROLE_TOOL:
		tool := cmp.Or(strs.Line(safetext.CleanText(hit.GetToolTitle())), strs.Line(safetext.CleanText(hit.GetToolName())))
		if tool == "" {
			return "a tool"
		}
		return "a result of " + tool
	}
	return "the person"
}

// elsewhere says that the session of a hit runs in another process, which a person can only view or clone, or "" when no other process
// runs it.
func elsewhere(owner *sessionsv1.Owner) string {
	if owner == nil || owner.GetProcess() == "" || owner.GetHere() {
		return ""
	}
	where := "another icebath process"
	if owner.GetHost() != "" {
		where += " on " + owner.GetHost()
	}
	return "(running in " + where + ", so it can be viewed or cloned but not continued here)"
}
