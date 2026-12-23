package gateway

import (
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
)

// Identity rechecks: a message naming other bots but not this one refreshes the bot's handle at most once per recheckEvery.
const recheckEvery = time.Minute

// expectsKept caps the reply expectations remembered for incoming messages.
const expectsKept = 1024

// separators may stand between the handles of a leading run ("@BotA @BotB: do this").
const separators = " \t\n\r,:;"

// address is one "@handle" address of the bot at byte i of s: where the handle ends, where the , : - marks after it end, and where the
// blanks after those end. ok is false when no address of the bot starts at i.
type address struct {
	handleEnd, marksEnd, end int
	ok                       bool
}

// addressAt matches one address of the bot at byte i of s. The handle compares case-insensitively and must not run on into a word
// character.
func addressAt(s, handle string, i int) address {
	if handle == "" || i >= len(s) || s[i] != '@' || len(s)-i-1 < len(handle) || !strings.EqualFold(s[i+1:i+1+len(handle)], handle) {
		return address{}
	}
	found := address{handleEnd: i + 1 + len(handle), ok: true}
	if r, _ := runeAt(s, found.handleEnd); wordRune(r) {
		return address{}
	}
	found.marksEnd = found.handleEnd
	for found.marksEnd < len(s) && strings.IndexByte(",:-", s[found.marksEnd]) >= 0 {
		found.marksEnd++
	}
	found.end = skipSpace(s, found.marksEnd)
	return found
}

// addressRun returns the end of the run of "@handle" addresses, each followed by , : - and blanks, starting at byte i of s, or i when none
// starts there.
func addressRun(s, handle string, i int) int {
	for {
		found := addressAt(s, handle, i)
		if !found.ok {
			return i
		}
		i = found.end
	}
}

// guardedAt reports whether the address at byte i of s is part of something else: it follows a word character, a dot, an @, or a slash,
// as in foo@bot.example or /cmd@bot.
func guardedAt(s string, i int) bool {
	if i == 0 {
		return false
	}
	c := s[i-1]
	return isASCIILetter(c) || isASCIIDigit(c) || c == '_' || c == '.' || c == '@' || c == '/'
}

// dropAddresses removes every address of the bot from prose with the marks and blanks after it, leaving addresses that are part of an
// email, a domain, or a command intact.
func dropAddresses(text, handle string) string {
	var out strings.Builder
	last := 0
	for i := strings.IndexByte(text, '@'); i >= 0 && i < len(text); {
		if found := addressAt(text, handle, i); found.ok && !guardedAt(text, i) {
			out.WriteString(text[last:i])
			last, i = found.end, found.end
		} else {
			i++
		}
		if next := strings.IndexByte(text[i:], '@'); next >= 0 {
			i += next
		} else {
			break
		}
	}
	out.WriteString(text[last:])
	return out.String()
}

// closingAddresses returns where a run of addresses of the bot starting at byte i of s ends when nothing but the end of the text, or a
// dash run joined to a word ("@bot -- summarize"), follows it; such a run closes a command's arguments and goes. The run may stop short
// of its last address's marks, so "@bot-x" keeps "-x". It returns i when the run does not close the text.
func closingAddresses(s, handle string, i int) int {
	var run []address
	for at := i; ; {
		found := addressAt(s, handle, at)
		if !found.ok {
			break
		}
		run = append(run, found)
		at = found.end
	}
	for n := len(run) - 1; n >= 0; n-- {
		if run[n].end == len(s) || dashedWord(s, run[n].end) {
			return run[n].end
		}
		for cut := run[n].marksEnd - 1; cut >= run[n].handleEnd; cut-- {
			if dashedWord(s, cut) {
				return cut
			}
		}
	}
	return i
}

// skipSpace returns the index of the first non-whitespace rune at or after i in s.
func skipSpace(s string, i int) int {
	for i < len(s) {
		r, size := runeAt(s, i)
		if !unicode.IsSpace(r) {
			break
		}
		i += size
	}
	return i
}

// lead is an opening command found after any addresses to the bot: text[start:name] is the command, end is past its @target.
type lead struct {
	start, name, end int
	target           string
}

// commandWord reports whether c may appear in a command name.
func commandWord(c byte) bool { return isASCIILetter(c) || isASCIIDigit(c) || c == '_' || c == '-' }

// openingCommand finds a command that opens text, optionally after addresses to the bot. With entities the command ends at anything but
// a slash or backslash; without them it must end the text or meet whitespace or , : ; -.
func openingCommand(text, handle string, entities bool) (lead, bool) {
	ends := func(at int) bool {
		if at >= len(text) {
			return true
		}
		if entities {
			return text[at] != '/' && text[at] != '\\'
		}
		r, _ := runeAt(text, at)
		return unicode.IsSpace(r) || strings.ContainsRune(",:;-", r)
	}
	i := addressRun(text, handle, skipSpace(text, 0))
	if i >= len(text) || text[i] != '/' {
		return lead{}, false
	}
	j := i + 1
	for j < len(text) && commandWord(text[j]) {
		j++
	}
	if j == i+1 {
		return lead{}, false
	}
	found := lead{start: i, name: j, end: j}
	if j < len(text) && text[j] == '@' {
		k := j + 1
		for k < len(text) && k-j-1 < 32 && (isASCIILetter(text[k]) || isASCIIDigit(text[k]) || text[k] == '_') {
			k++
		}
		if k > j+1 && ends(k) {
			found.end, found.target = k, text[j+1:k]
			return found, true
		}
	}
	if !ends(j) {
		return lead{}, false
	}
	return found, true
}

// foreignCommand returns the bot an opening command explicitly targets when it is not this one ("/status@OtherBot"), which overrides a
// later mention of this bot.
func foreignCommand(text string, entities []entity, units []uint16, handle string) string {
	if handle == "" {
		return ""
	}
	found, ok := openingCommand(text, handle, len(entities) > 0)
	if !ok || found.target == "" || strings.EqualFold(found.target, handle) {
		return ""
	}
	if len(entities) == 0 {
		return strings.ToLower(found.target)
	}
	offset := len(utf16.Encode([]rune(text[:found.start])))
	command := text[found.start:found.name]
	for _, e := range entities {
		if e.Type != "bot_command" || e.Offset != offset {
			continue
		}
		if e.Length == len(utf16.Encode([]rune(text[found.start:found.end]))) || e.Length < len(command) && command[e.Length] == '-' {
			return strings.ToLower(found.target)
		}
	}
	return ""
}

// leadingHandle matches an @handle, or /cmd@handle, at the head of an entity-less text.
var leadingHandle = lazyRegexp(`^(?:/[A-Za-z0-9_]+)?@([A-Za-z0-9_]{2,31})`)

// leadingHandles returns the handles at the head of text, separated by whitespace or , : ;. With entities a handle counts only where a
// mention or bot_command entity starts, so a handle inside code addresses no one; without them @handle and /cmd@handle are read from the
// text.
func leadingHandles(text string, entities []entity, units []uint16) []string {
	var out []string
	if len(entities) == 0 {
		heads := leadingHandle()
		for at := skipSpace(text, 0); at < len(text); {
			found := heads.FindStringSubmatchIndex(text[at:])
			if found == nil {
				return out
			}
			end := at + found[1]
			if r, _ := runeAt(text, end); wordRune(r) {
				return out
			}
			out = append(out, strings.ToLower(text[at+found[2]:at+found[3]]))
			for at = end; at < len(text) && strings.IndexByte(separators, text[at]) >= 0; at++ {
			}
		}
		return out
	}
	type start struct {
		end    int
		handle string
		ok     bool
	}
	starts := map[int]start{}
	for _, e := range entities {
		if e.Type != "mention" && e.Type != "bot_command" || e.Offset < 0 || e.Length <= 0 || e.Offset+e.Length > len(units) {
			continue
		}
		if _, seen := starts[e.Offset]; seen {
			continue
		}
		said := strings.TrimSpace(e.of(units))
		found := start{end: e.Offset + e.Length}
		if e.Type == "mention" {
			found.handle, found.ok = strings.ToLower(strings.TrimLeft(said, "@")), true
		} else if at := strings.IndexByte(said, '@'); at >= 0 {
			found.handle, found.ok = strings.ToLower(strings.TrimSpace(said[at+1:])), true
		}
		starts[e.Offset] = found
	}
	pos := 0
	for pos < len(units) && unicode.IsSpace(rune(units[pos])) {
		pos++
	}
	for pos < len(units) {
		found, ok := starts[pos]
		if !ok || !found.ok {
			return out
		}
		out = append(out, found.handle)
		for pos = found.end; pos < len(units) && units[pos] < 128 && strings.IndexByte(separators, byte(units[pos])) >= 0; pos++ {
		}
	}
	return out
}

// dashedWord reports whether s at byte i holds a run of dashes followed by a word character.
func dashedWord(s string, i int) bool {
	j := i
	for j < len(s) {
		r, size := runeAt(s, j)
		if r != '-' && r != '–' && r != '—' {
			break
		}
		j += size
	}
	r, _ := runeAt(s, j)
	return j > i && wordRune(r)
}

// cleanTrigger drops the bot's own handle from a message. A leading "/cmd@bot args" keeps one space before its arguments
// ("/reasoning@Bot medium" becomes "/reasoning medium"), and addresses of the bot right after the command or closing the text go; any
// other opening "/cmd@bot" keeps the command and drops the handle; prose keeps the guarded cleanup that leaves addresses intact.
func cleanTrigger(text, handle string) string {
	if found, ok := openingCommand(text, handle, false); ok && (found.target == "" || strings.EqualFold(found.target, handle)) {
		rest := text[found.end:]
		if found.target != "" {
			rest = " " + strings.TrimLeftFunc(strings.TrimLeft(rest, ",:-"), unicode.IsSpace)
		}
		if spaces := skipSpace(rest, 0); addressRun(rest, handle, spaces) > spaces {
			rest = rest[:spaces] + rest[addressRun(rest, handle, spaces):]
		}
		var kept strings.Builder
		for i := 0; i < len(rest); {
			if end := closingAddresses(rest, handle, i); end > i {
				i = end
				continue
			}
			r, size := runeAt(rest, i)
			kept.WriteRune(r)
			i += size
		}
		return strings.TrimSpace(text[found.start:found.name] + kept.String())
	}
	if name, after, ok := commandAt(text, handle); ok {
		if rest := strings.TrimSpace(dropAddresses(text[after:], handle)); rest != "" {
			return name + " " + rest
		}
		return name
	}
	if rest := strings.TrimSpace(dropAddresses(text, handle)); rest != "" {
		return rest
	}
	return text
}

// commandAt matches an opening "/cmd@bot" that openingCommand does not take, such as one running on into a path or a dot, and returns the
// command and where the address with its marks and blanks ends.
func commandAt(text, handle string) (string, int, bool) {
	i := skipSpace(text, 0)
	if i >= len(text) || text[i] != '/' {
		return "", 0, false
	}
	j := i + 1
	for j < len(text) && (isASCIILetter(text[j]) || isASCIIDigit(text[j]) || text[j] == '_') {
		j++
	}
	if j == i+1 {
		return "", 0, false
	}
	found := addressAt(text, handle, j)
	if !found.ok {
		return "", 0, false
	}
	return text[i:j], found.end, true
}

// recheck refreshes the bot's identity out of band, at most once per recheckEvery.
func (b *bot) recheck() {
	b.mu.Lock()
	due := time.Since(b.checked) >= recheckEvery
	if due {
		b.checked = time.Now()
	}
	b.mu.Unlock()
	if !due {
		return
	}
	go func() {
		if _, err := b.who(b.link.Context()); err != nil && b.link.Context().Err() == nil {
			b.link.Log().Debug().Err(err).Msg("Failed to recheck the bot profile")
		}
	}()
}

// expect records whether an incoming message needs a reply: true for direct chats and for group messages addressed to the bot, false for
// group chatter (a reply to another member, or a message opening by naming someone else), and unknown otherwise, where a question mark
// or a voice note may still be meant for the bot.
func (b *bot) expect(out gateway.Message, m *message, text string, entities []entity, units []uint16, handle string) {
	known, expected := true, false
	switch {
	case out.Chat.Kind == gateway.Direct:
		expected = true
	case out.Chat.Kind != gateway.Group:
		known = false
	case strings.HasPrefix(strings.TrimSpace(text), "/") || out.Mentioned || out.Reply != nil && out.Reply.Own:
		expected = true
	case handle == "":
		known = false
	case m.Reply != nil && m.Reply.TopicCreated == nil:
		// A reply to an unknown author, or to a post signed by a chat, may still be meant for the bot.
		known = m.Reply.From != nil && m.Reply.SenderChat == nil
	case b.opensWithOther(text, entities, units, handle):
	case strings.Contains(text, "?") || text == "" && (m.Voice != nil || m.VideoNote != nil || m.Audio != nil):
		known = false
	}
	if out.ID == "" {
		return
	}
	key := out.Chat.ID + "\x00" + out.ID
	b.mu.Lock()
	defer b.mu.Unlock()
	b.setExpect(key, expected, known)
}

// setExpect records the reply expectation under key, forgetting it when unknown and evicting the oldest past expectsKept. Caller must
// hold b.mu.
func (b *bot) setExpect(key string, expected, known bool) {
	if !known {
		if _, seen := b.expects[key]; seen {
			delete(b.expects, key)
			b.expecting = slices.DeleteFunc(b.expecting, func(each string) bool { return each == key })
		}
		return
	}
	if b.expects == nil {
		b.expects = map[string]bool{}
	}
	if _, seen := b.expects[key]; !seen {
		b.expecting = append(b.expecting, key)
	}
	b.expects[key] = expected
	for len(b.expecting) > expectsKept {
		delete(b.expects, b.expecting[0])
		b.expecting = b.expecting[1:]
	}
}

// mergeExpect makes the reply expectation of the message head answer for the message part merged into it: one reply now answers both, so
// an addressed message wins, then an unknown one, and only two pieces of chatter stay chatter. Caller must hold b.mu.
func (b *bot) mergeExpect(chat, head, part string) {
	into := chat + "\x00" + head
	mine, mineKnown := b.expects[into]
	theirs, theirsKnown := b.expects[chat+"\x00"+part]
	if mineKnown && mine || theirsKnown && !theirs {
		return
	}
	b.setExpect(into, theirs, theirsKnown)
}

// opensWithOther reports whether text opens by naming a participant other than this bot.
func (b *bot) opensWithOther(text string, entities []entity, units []uint16, handle string) bool {
	lead := 0
	for lead < len(units) && unicode.IsSpace(rune(units[lead])) {
		lead++
	}
	for _, e := range entities {
		if e.Offset != lead {
			continue
		}
		switch e.Type {
		case "text_mention":
			if e.User != nil && e.User.ID != b.id {
				return true
			}
		case "mention":
			if called := strings.ToLower(strings.TrimLeft(strings.TrimSpace(e.of(units)), "@")); called != "" && called != handle {
				return true
			}
		}
	}
	return false
}

// ReplyExpected reports whether the incoming message id in chat needs a reply, and whether that is known: a known false lets the agent
// stay silent, while unknown keeps the visible fallback for a silent reply.
func (b *bot) ReplyExpected(chat gateway.Chat, id string) (bool, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	expected, known := b.expects[chat.ID+"\x00"+id]
	return expected, known
}

// Introduce returns the session-stable identity line for a group chat, so the model can tell retained @mentions of itself from mentions
// of other bots.
func (b *bot) Introduce(chat gateway.Chat) string {
	handle := b.handle()
	if chat.Kind != gateway.Group || handle == "" {
		return ""
	}
	return "Your Telegram bot username in this group: @" + handle + ". Mentions of other bots are not requests for you to relay the message."
}
