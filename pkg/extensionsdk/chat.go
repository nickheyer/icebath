package extensionsdk

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// What a chat app and icebath tell each other of: where people write, who they are, what they wrote and what icebath posts, the marks
// people set, the chats they open, the sessions they may take up, the commands of a menu, the tasks of a reply, what the app posts over
// HTTP with icebath's answer, and the app's sign-in at its provider
type (
	ChatPlace     = protocolv1.ChatPlace
	ChatPerson    = protocolv1.ChatPerson
	ChatFile      = protocolv1.ChatFile
	ChatMessage   = protocolv1.ChatMessage
	ChatPress     = protocolv1.ChatPress
	ChatReaction  = protocolv1.ChatReaction
	ChatMention   = protocolv1.ChatMention
	ChatOutgoing  = protocolv1.ChatOutgoing
	ChatSent      = protocolv1.ChatSent
	ChatFormat    = protocolv1.ChatFormat
	ChatCount     = protocolv1.ChatCount
	ChatRoom      = protocolv1.ChatRoom
	ChatWork      = protocolv1.ChatWork
	ChatOpened    = protocolv1.ChatOpened
	ChatResumable = protocolv1.ChatResumable
	ChatMenuItem  = protocolv1.ChatMenuItem
	ChatTask      = protocolv1.ChatTask
	ChatPost      = protocolv1.ChatPost
	ChatPosted    = protocolv1.ChatPosted
	ChatSignIn    = protocolv1.ChatSignIn
)

// How a button looks where the app colours its buttons: an answer that lets something go ahead, one that goes further than the others,
// and one that refuses or ends something; a button of none of them is plain
const (
	ChatButtonGo   = "go"
	ChatButtonMain = "main"
	ChatButtonStop = "stop"
)

// How a task of a card of tasks stands
const (
	ChatTaskRunning = "running"
	ChatTaskDone    = "done"
	ChatTaskFailed  = "failed"
)

// What the chats of an app are shown of the tools a reply runs: nothing, a line each time the agent goes on to another tool, a line for
// every call, each call with its arguments, or nothing in the chat and every call in the log of the profile
const (
	ChatProgressOff     = "off"
	ChatProgressNew     = "new"
	ChatProgressAll     = "all"
	ChatProgressVerbose = "verbose"
	ChatProgressLog     = "log"
)

// Tiers of the defaults of how the chats of an app show the work on a reply, from the most shown to the least
const (
	ChatTierHigh    = "high"
	ChatTierMedium  = "medium"
	ChatTierLow     = "low"
	ChatTierMinimal = "minimal"
)

// Settings of how the chats of an app show the work on a reply, by the leaf of each key, which the Display of a ChatApp gives defaults
// of: what shows of the tools at work (one of the ChatProgress values), whether their lines build up in one message (accumulate) or go
// apart (separate), whether they are taken away once the reply ended, the most characters of what a tool works on that show (a whole
// number), whether replies show live, whether what the agent writes on the way to its answer shows, the notice that a long reply runs
// (on, generic or off), what the answer to a message sent meanwhile says of the work, whether a message that steers the reply is
// answered, whether the model's thinking shows above an answer and how (code, blockquote or subtext), whether its thinking shows among
// the lines of the tools, whether tools are named by their titles, the line that says what the bot does (full, verb or off), whether
// warnings stay out of the chat, the line under each answer with its fields (model, served_model, context_pct, latency and cwd),
// whether the chat is shown the agent writes, and the words an app with Words shows while the agent thinks
const (
	ChatDisplayProgress       = "tool_progress"
	ChatDisplayGrouping       = "tool_progress_grouping"
	ChatDisplayCleanup        = "cleanup_progress"
	ChatDisplayPreview        = "tool_preview_length"
	ChatDisplayStreaming      = "streaming"
	ChatDisplayInterim        = "interim_assistant_messages"
	ChatDisplayLongRunning    = "long_running_notifications"
	ChatDisplayBusyDetail     = "busy_ack_detail"
	ChatDisplaySteerAck       = "busy_steer_ack_enabled"
	ChatDisplayReasoning      = "show_reasoning"
	ChatDisplayReasoningStyle = "reasoning_style"
	ChatDisplayThinking       = "thinking_progress"
	ChatDisplayFriendly       = "friendly_tool_labels"
	ChatDisplayLiveStatus     = "live_status"
	ChatDisplayQuietWarnings  = "suppress_warning_notifications"
	ChatDisplayFooter         = "runtime_footer"
	ChatDisplayFooterFields   = "runtime_footer_fields"
	ChatDisplayTyping         = "typing_indicator"
	ChatDisplayTypingText     = "typing_status_text"
)

// What a message icebath posts is of the session's doing, as the Role of a ChatOutgoing says: the agent's answer, from the first post
// of a reply that grows, what it wrote on the way to one, the lines of the tools at work and a card of tasks shown as text, and something
// told beside the reply when empty
const (
	ChatRoleAnswer   = "answer"
	ChatRoleInterim  = "interim"
	ChatRoleProgress = "progress"
)

// What the Write of a ChatTalk returns once someone talked over the reply, so icebath reads the rest of it aloud no more
var ErrChatTalkCut = errors.New("Someone talked over the reply, so the rest of it was not read aloud.")

// What Tasks returns for a chat it has no place for a card of tasks in, such as a chat outside a thread
var ErrChatNoCard = errors.New("This chat has no place for a card of tasks.")

// A failure of a chat app that no try mends for a while, such as an account the app banned for some hours: Connect returns it for a
// connection the app refused, and Poll for one that fell, and icebath tries again once the wait is over
type ChatLater struct {
	Err  error
	Wait time.Duration
}

func (l *ChatLater) Error() string { return l.Err.Error() }

func (l *ChatLater) Unwrap() error { return l.Err }

// How far the work on a reply a chat hears got: the bot began it, it takes more than writing, or it ended
const (
	ChatWorkBegan = protocolv1.ChatWork_CHAT_WORK_UNSPECIFIED
	ChatWorkLong  = protocolv1.ChatWork_CHAT_WORK_LONG
	ChatWorkEnded = protocolv1.ChatWork_CHAT_WORK_ENDED
)

// What plays the speech of one reply aloud to a chat: each clip begins with its format, pcm at a rate for 16 bit mono samples or the
// kind of a whole file such as mp3, then its bytes
type ChatTalk interface {
	Clip(format string, rate int) error
	Write(data []byte) error
	// Ends the speech once it played, or at once when cut
	Close(cut bool) error
}

// How a chat app shows text: Markdown as it is written, text without marks, the marks of a page, stars for bold with underscores for
// italic, Markdown with its tables set in blocks of code, Slack's marks, or Markdown as Discord shows it, with a line of small type
// after -#
const (
	ChatMarkdown  = protocolv1.ChatFormat_CHAT_FORMAT_UNSPECIFIED
	ChatPlain     = protocolv1.ChatFormat_CHAT_FORMAT_PLAIN
	ChatHTML      = protocolv1.ChatFormat_CHAT_FORMAT_HTML
	ChatStars     = protocolv1.ChatFormat_CHAT_FORMAT_STARS
	ChatTableless = protocolv1.ChatFormat_CHAT_FORMAT_TABLELESS
	ChatSlack     = protocolv1.ChatFormat_CHAT_FORMAT_SLACK
	ChatDiscord   = protocolv1.ChatFormat_CHAT_FORMAT_DISCORD
)

// How a chat app counts the characters of a message toward its limit: each as one, in UTF-16 units as Telegram does, or in bytes
const (
	ChatCountCharacters = protocolv1.ChatCount_CHAT_COUNT_UNSPECIFIED
	ChatCountUTF16      = protocolv1.ChatCount_CHAT_COUNT_UTF16
	ChatCountBytes      = protocolv1.ChatCount_CHAT_COUNT_BYTES
)

// What arrived on a chat app since icebath last asked
type ChatEvents struct {
	Messages []*ChatMessage
	// How long icebath waits before it asks again, none for at once, as after an ask that itself waited for something to arrive
	Wait time.Duration
	// The connection fell and does not come back on its own: why, and how long no try mends it, icebath's usual wait when zero
	Lost  string
	Retry time.Duration
	// What the connection needs of the person, such as a code to type on their phone; a space alone for nothing more
	Tell string
	// Chats whose room closed by itself since the last ask, such as after nobody spoke there for long
	Hung []*ChatPlace
	// Chats a person opened without writing, such as a thread of the app's own they started with the bot, whose session icebath readies
	// for what they write next
	Opened []*ChatOpened
}

// What a chat app asks of icebath while it is connected: whether the profile lets a person in a chat, and the sessions a person may
// take up in a chat as /resume would list them there. A ChatApp with Asks set takes each question with the answer to icebath's next ask
// of what arrived, ending a Poll that waits for something early for it, and hands the answer over with the ask after. Ask from any
// goroutine while the app is connected
type ChatAsks struct {
	mu     sync.Mutex
	next   int
	queued []*protocolv1.ChatQuery
	// Who waits for the answer to each question asked, by its id
	waiting map[string]chan *protocolv1.ChatAnswer
	// Says a question was queued, which ends the wait of the Poll under way
	nudge chan struct{}
}

// Whether the profile lets the person talk to the agent in the chat, as icebath weighs a message of theirs there, with nothing kept,
// counted or said: what an app asks before it does something for a person outside a message, such as taking up an invitation
func (q *ChatAsks) Lets(ctx context.Context, chat *ChatPlace, person *ChatPerson) (bool, error) {
	answer, err := q.ask(ctx, &protocolv1.ChatQuery{Chat: chat, Person: person})
	if err != nil {
		return false, err
	}
	return answer.GetLets(), nil
}

// The sessions the person may take up in the chat, the one written in last first, as /resume would list them there, for an app that
// lists them its own way
func (q *ChatAsks) Resumable(ctx context.Context, chat *ChatPlace, person *ChatPerson) ([]*ChatResumable, error) {
	answer, err := q.ask(ctx, &protocolv1.ChatQuery{Chat: chat, Person: person, Resumable: true})
	if err != nil {
		return nil, err
	}
	return answer.GetSessions(), nil
}

// Readies the questions and the way a Poll hears of one, the first time
func (q *ChatAsks) ready() {
	if q.waiting == nil {
		q.waiting, q.nudge = map[string]chan *protocolv1.ChatAnswer{}, make(chan struct{}, 1)
	}
}

// Queues the question for icebath and waits for its answer
func (q *ChatAsks) ask(ctx context.Context, query *protocolv1.ChatQuery) (*protocolv1.ChatAnswer, error) {
	got := make(chan *protocolv1.ChatAnswer, 1)
	q.mu.Lock()
	q.ready()
	q.next++
	query.Id = strconv.Itoa(q.next)
	q.queued = append(q.queued, query)
	q.waiting[query.Id] = got
	nudge := q.nudge
	q.mu.Unlock()
	select {
	case nudge <- struct{}{}:
	default:
	}
	select {
	case answer := <-got:
		if failed := answer.GetError(); failed != "" {
			return nil, errors.New(failed)
		}
		return answer, nil
	case <-ctx.Done():
		q.mu.Lock()
		delete(q.waiting, query.Id)
		q.queued = slices.DeleteFunc(q.queued, func(one *protocolv1.ChatQuery) bool { return one == query })
		q.mu.Unlock()
		return nil, ctx.Err()
	}
}

// Hands each answer of icebath's to whoever waits for it, and gives the questions that wait to be asked with what the way a Poll hears
// of a new one, none for an app that asks nothing
func (q *ChatAsks) settle(answers []*protocolv1.ChatAnswer) ([]*protocolv1.ChatQuery, chan struct{}) {
	if q == nil {
		return nil, nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.ready()
	for _, answer := range answers {
		if got := q.waiting[answer.GetId()]; got != nil {
			got <- answer
			delete(q.waiting, answer.GetId())
		}
	}
	queued := q.queued
	q.queued = nil
	// What said those were queued is spent
	if len(queued) > 0 {
		select {
		case <-q.nudge:
		default:
		}
	}
	return queued, q.nudge
}

// The questions queued while a Poll ran, taken out of the queue
func (q *ChatAsks) taken() []*protocolv1.ChatQuery {
	if q == nil {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	queued := q.queued
	q.queued = nil
	return queued
}

// Chat app people write to the agent on, for an app icebath has no adapter of its own for. icebath connects it once for each profile
// that turns it on, asks it over and over what arrived, and has it post what the agent answers. A chat app reads every reply the agent
// writes there and says who wrote each message, which decides who the agent answers, so the manifest grants the kind chats, which the
// person agrees to as the extension installs:
//
//	grants:
//	  kinds: [chats]
//	  net: [api.pigeonpost.example]
//	needs: [PIGEON_TOKEN]
//
// A connection that fails, or whose extension stops, is made again after a wait, by a new process of the extension where the old one
// ended. A whole extension, which waits for what arrives for up to a minute at a time and posts the agent's answers:
//
//	func init() {
//		extensionsdk.Register(func(host extensionsdk.Host) error {
//			token := func(ctx context.Context) string {
//				value, _, _ := host.Env(ctx, "PIGEON_TOKEN")
//				return value
//			}
//			call := func(ctx context.Context, method, path string, body any, out any) error {
//				data, err := json.Marshal(body)
//				if err != nil {
//					return err
//				}
//				response, err := host.Fetch(ctx, extensionsdk.Request{Method: method, URL: "https://api.pigeonpost.example" + path,
//					Headers: map[string]string{"Authorization": "Bearer " + token(ctx)}, Body: data, Timeout: 90 * time.Second})
//				if err != nil {
//					return err
//				}
//				if response.Status >= 300 {
//					return fmt.Errorf("Pigeon Post answered %d: %s", response.Status, response.Body)
//				}
//				return json.Unmarshal(response.Body, out)
//			}
//			_, err := host.Register(extensionsdk.ChatApp{
//				Name: "pigeonpost", Title: "Pigeon Post", About: "Letters carried by pigeons", Limit: 4000, Groups: true,
//				Needs: []string{"PIGEON_TOKEN"},
//				Connect: func(ctx context.Context) (*extensionsdk.ChatPerson, error) {
//					var me struct{ ID, Name string }
//					if err := call(ctx, "GET", "/me", nil, &me); err != nil {
//						return nil, err
//					}
//					return &extensionsdk.ChatPerson{Id: me.ID, Name: me.Name}, nil
//				},
//				Poll: func(ctx context.Context) (extensionsdk.ChatEvents, error) {
//					var letters []struct{ ID, Chat, From, Name, Text string }
//					if err := call(ctx, "GET", "/letters?wait=60", nil, &letters); err != nil {
//						return extensionsdk.ChatEvents{}, err
//					}
//					var out extensionsdk.ChatEvents
//					for _, l := range letters {
//						out.Messages = append(out.Messages, &extensionsdk.ChatMessage{Id: l.ID, Text: l.Text,
//							Chat: &extensionsdk.ChatPlace{Id: l.Chat, Kind: "dm"}, From: &extensionsdk.ChatPerson{Id: l.From, Name: l.Name}})
//					}
//					return out, nil
//				},
//				Send: func(ctx context.Context, chat *extensionsdk.ChatPlace, message *extensionsdk.ChatOutgoing) (*extensionsdk.ChatSent, error) {
//					var sent struct{ ID string }
//					if err := call(ctx, "POST", "/letters", map[string]string{"chat": chat.GetId(), "text": message.GetText()}, &sent); err != nil {
//						return nil, err
//					}
//					return &extensionsdk.ChatSent{Ids: []string{sent.ID}}, nil
//				},
//			})
//			return err
//		})
//	}
//
//	func main() { extensionsdk.Main() }
type ChatApp struct {
	// Name its sessions record as their source and its settings sit under, in lower case, and what a person calls it
	Name  string
	Title string
	About string
	// Most a message holds, 0 for no limit, how the app counts the characters of a message toward it, and how the app shows text
	Limit  int
	Count  ChatCount
	Format ChatFormat
	// People can press choices under its messages
	Buttons bool
	// What the agent is told of writing there
	Hint string
	// Variables it needs set before it connects. An app that needs none stays off until the person turns it on, as turning it on is what
	// sets it up
	Needs []string
	// The ids of its chats hold colons, so an address names a chat whole, with no thread
	Colons bool
	// What of access it has: group chats, names people call the bot by, other bots, what an id of a person looks like, and that whoever
	// may write there at all is let in
	Groups   bool
	Mentions bool
	Bots     bool
	ID       string
	Trusted  bool
	// Connects the account and says who it is
	Connect func(ctx context.Context) (*ChatPerson, error)
	// What arrived since the last ask. It may wait for something to arrive where the extension can wait, and says how long icebath
	// waits before the next ask where it can't
	Poll func(ctx context.Context) (ChatEvents, error)
	// Posts a message and gives the ids of what was posted, and the thread the post started where it started one, such as the post of a
	// forum, which the rest of what is posted goes on in
	Send func(ctx context.Context, chat *ChatPlace, message *ChatOutgoing) (*ChatSent, error)
	// Changes a message it posted, and takes one back; nil for an app that can't
	Edit   func(ctx context.Context, chat *ChatPlace, target string, message *ChatOutgoing) error
	Delete func(ctx context.Context, chat *ChatPlace, target string) error
	// Shows that an answer is being written, with the words the profile set for an app with Words, its own when empty, and marks a
	// message with an emoji or takes the mark off; nil for an app without
	Typing func(ctx context.Context, chat *ChatPlace, words string) error
	React  func(ctx context.Context, chat *ChatPlace, target, emoji string, remove bool) error
	// Reads the bytes of a file a person sent that is named by an id; nil for an app whose files all have addresses or paths
	Fetch func(ctx context.Context, file *ChatFile) ([]byte, error)
	// Hears that the agent has nothing more to write in a chat; nil for an app that waits on no whole reply
	Finished func(ctx context.Context, chat *ChatPlace) error
	// A message there can be posted without a sound, as the silent of ChatOutgoing asks
	Silent bool
	// Starts a thread in a chat of several people, under the message of the id or on its own with none, and gives a thread another name,
	// From being the name icebath last gave it; nil for an app without threads. DirectThreads has a talk that begins in a chat of one
	// person go into a thread made for it too
	Thread        func(ctx context.Context, chat *ChatPlace, under, name string) (*ChatPlace, error)
	Rename        func(ctx context.Context, chat *ChatPlace, from, to string) error
	DirectThreads bool
	// The thread a name stands for in a chat, made when the chat has none of that name; nil for an app whose threads have no names
	Topic func(ctx context.Context, chat *ChatPlace, name string) (*ChatPlace, error)
	// What the app knows of the chat of an id, and the chats the account is in; nil for an app that tells neither
	Describe func(ctx context.Context, id string) (*ChatPlace, error)
	Chats    func(ctx context.Context) ([]*ChatPlace, error)
	// Messages written in a chat before, newest last, at most so many and only those before the message of the id, any when it is
	// empty; nil for an app that reads none
	History func(ctx context.Context, chat *ChatPlace, limit int, before string) ([]*ChatMessage, error)
	// Answers the press of a choice, the text shown to the one who pressed, empty for none; nil for an app that waits for no answer
	Acknowledge func(ctx context.Context, press *ChatPress, text string) error
	// Hears that a message that showed a reply took its last form; nil for an app that shows no message as still being written
	Settle func(ctx context.Context, chat *ChatPlace, target string) error
	// Answers a command of the app's own: what is posted in answer, and whether the command was the app's, which is then no message to
	// the agent; nil for an app without commands
	Command func(ctx context.Context, message *ChatMessage) (reply string, handled bool, err error)
	// Nobody hears a recording there, so no reply is read aloud into a file for it
	Soundless bool
	// How the name of a file the app plays as a voice message ends, ogg for Opus in Ogg, m4a or amr: icebath makes a voice message of
	// another kind into one of this kind before it is sent, where it is no longer than the longest the app plays, any length when
	// zero. Empty for an app that plays sound of any kind as a voice message, or has none
	VoiceFormat  string
	VoiceLongest time.Duration
	// Opens what plays the speech of one reply aloud to a chat, such as in a room people talk in; false while nothing plays speech for
	// the chat. Nil for an app that plays none
	Talk func(ctx context.Context, chat *ChatPlace) (ChatTalk, bool)
	// Rooms people talk in aloud, all three nil for an app without: joins the room the person is in, with what is said there arriving
	// as spoken messages of the chat, leaves the room of the chat and says whether the bot was in one, and tells of the room the bot is
	// in for the chat, nil for none
	Join  func(ctx context.Context, chat *ChatPlace, person *ChatPerson) (*ChatRoom, error)
	Leave func(ctx context.Context, chat *ChatPlace) (bool, error)
	Room  func(ctx context.Context, chat *ChatPlace) (*ChatRoom, error)
	// Hears how far the work on a reply the chat hears got, so the people listening can be let know; nil for an app that lets nobody know
	Working func(ctx context.Context, chat *ChatPlace, stage ChatWork) error
	// The marks of React are set unless the person turns them off, as the app's people are used to
	ReactionsOn bool
	// A message there can quote the message it answers, which a setting of the person's says for which messages of a reply
	Quotes bool
	// A message of a chat of several people can be shown to one person there alone: a private ChatOutgoing goes to the one its To names,
	// or as the answer to the private message its Reply names, and is posted in the chat where the app can't do either
	Private bool
	// Most buttons one message carries, no limit when zero. With Lists, more choices come as the List of a ChatOutgoing, a list a person
	// picks one of such as a select menu, whose pick comes back as a press
	MostButtons int
	Lists       bool
	// Most images one message carries, which the app shows together such as an album; every file goes alone when zero or one
	MostFiles int
	// In a chat of one person, the person's sessions are the chat's whatever thread of it, or none, they were written in
	SharedThreads bool
	// Variable of the profile that sets the most a message holds, which goes before Limit where the profile sets it
	LimitVariable string
	// Hears the commands a person may run in its chats, for its menu of commands, whenever they change; nil for an app without one. A
	// command picked there arrives as a message whose text is the command with its slash
	Menu func(ctx context.Context, commands []*ChatMenuItem) error
	// Shows the tool calls of the reply under way in a chat as a card of tasks, the whole card each time, and settles the card once the
	// reply ended; nil for an app without cards of tasks, which a person turns on in its settings
	Tasks     func(ctx context.Context, chat *ChatPlace, title string, tasks []*ChatTask) error
	TasksDone func(ctx context.Context, chat *ChatPlace) error
	// What the app asks of icebath while it is connected; nil for an app that asks nothing
	Asks *ChatAsks
	// The only emoji it takes as marks, such as the tapbacks of iMessage, which are all icebath sets and names under its prompts; any
	// emoji when none
	Marks []string
	// Tier of the defaults of how its chats show the work on a reply, one of the ChatTier values, the defaults every app has when empty;
	// and its own defaults over the tier's, each by the leaf of the setting's key, one of the ChatDisplay values, such as
	// ChatDisplayStreaming: false or ChatDisplayProgress: ChatProgressOff
	Tier    string
	Display map[string]any
	// Sets the line of a chat that says what the bot does, such as the status of a thread, as the profile's status line asks: empty text
	// takes it away; nil for an app without such a line
	Status func(ctx context.Context, chat *ChatPlace, text string) error
	// Variable of the profile that, set, lets people press the choices and pick from the lists there, such as the address the app posts
	// presses to; without it set they answer in words. Buttons and Lists for every profile when empty
	ChoicesVariable string
	// It shows words of its own while the agent thinks, such as the status of a thread: a person sets them in its settings, with a
	// default the Display gives under ChatDisplayTypingText, and Typing is handed them
	Words bool
	// Shows the person a draft of the reply being written, as it stands each time, which goes once the reply is posted; nil for an app
	// without drafts of its own
	Draft func(ctx context.Context, chat *ChatPlace, text string) error
	// Draws the Markdown of a whole reply itself where the app's markup would lose some of it, such as a table: posted, or in the place of
	// the message into, which showed the reply being written; message says what goes with it, such as the message it answers. Done and no
	// error: the app shows it. Done with an error: it may have, as when the answer to the post was lost, so nothing is shown in its place
	// now and the reply is posted whole later. Not done and no error: none of the app's to draw. Not done with an error: refused, nothing
	// shown. Nil for an app that draws no Markdown itself
	Rich func(ctx context.Context, chat *ChatPlace, into, markdown string, message *ChatOutgoing) (sent *ChatSent, done bool, err error)
	// Draws the Markdown of the reply being written in the chat's draft, whether it did; nil for an app whose drafts take text alone
	RichDraft func(ctx context.Context, chat *ChatPlace, markdown string) (bool, error)
	// Takes what the app posted over HTTP, as it arrived at the HTTP API of icebath (/api/platforms/<name>/events) or at the address of
	// Listen, and gives what icebath answers it with; nil for an app that posts nothing
	Posted func(ctx context.Context, post *ChatPost) (*ChatPosted, error)
	// Key of a setting of the extension holding an address icebath listens at for what the app posts, beside the HTTP API's own, such as
	// 0.0.0.0:8645; empty for none
	Listen string
	// The app's own sign-in at its provider, which another feature of the same organisation shares rather than keeping a second one, such
	// as the app registration of Microsoft that Microsoft Graph takes; its variables are read only when the manifest names them
	SignIn *ChatSignIn
	// Ends the connection; nil for one that holds nothing
	Close func(ctx context.Context) error
}

func (a ChatApp) bind() (*binding, error) {
	name, err := named("chat app", "a name", a.Name)
	if err != nil {
		return nil, err
	}
	if a.Connect == nil || a.Poll == nil || a.Send == nil {
		return nil, fmt.Errorf("chat app %s needs to connect, to say what arrived and to send", name)
	}
	if rooms := a.Join != nil; rooms != (a.Leave != nil) || rooms != (a.Room != nil) {
		return nil, fmt.Errorf("chat app %s with rooms needs to join one, to leave it and to tell of it", name)
	}
	if a.Thread == nil && (a.Rename != nil || a.DirectThreads) {
		return nil, fmt.Errorf("chat app %s with threads needs to start one", name)
	}
	if a.Tasks == nil && a.TasksDone != nil {
		return nil, fmt.Errorf("chat app %s that settles cards of tasks needs to show them", name)
	}
	if a.React == nil && (a.ReactionsOn || len(a.Marks) > 0) {
		return nil, fmt.Errorf("chat app %s with marks needs to set them", name)
	}
	if a.Typing == nil && a.Words {
		return nil, fmt.Errorf("chat app %s with words of its own needs to show that an answer is being written", name)
	}
	if a.Posted == nil && strings.TrimSpace(a.Listen) != "" {
		return nil, fmt.Errorf("chat app %s that listens for what its app posts needs to take the posts", name)
	}
	if a.SignIn != nil && (strings.TrimSpace(a.SignIn.GetProvider()) == "" || strings.TrimSpace(a.SignIn.GetClientVariable()) == "") {
		return nil, fmt.Errorf("chat app %s with a sign-in needs its provider and the variable of its client id", name)
	}
	spec := &protocolv1.ChatApp{Name: name, Title: a.Title, About: a.About, Limit: int32(a.Limit), Count: a.Count, Format: a.Format,
		Buttons: a.Buttons, Hint: a.Hint, Needs: variables(a.Needs), Colons: a.Colons, Groups: a.Groups, Mentions: a.Mentions, Bots: a.Bots,
		Id: a.ID, Trusted: a.Trusted, Edits: a.Edit != nil, Deletes: a.Delete != nil, Typing: a.Typing != nil, Reacts: a.React != nil,
		Fetches: a.Fetch != nil, Finishes: a.Finished != nil, Silent: a.Silent, Threads: a.Thread != nil, DirectThreads: a.DirectThreads,
		Topics: a.Topic != nil, Describes: a.Describe != nil, Lists: a.Chats != nil, History: a.History != nil, Settles: a.Settle != nil,
		Commands: a.Command != nil, Talks: a.Talk != nil, Rooms: a.Join != nil, Soundless: a.Soundless, VoiceFormat: a.VoiceFormat,
		ReactionsOn: a.ReactionsOn, Quotes: a.Quotes, Private: a.Private, Tasks: a.Tasks != nil, Menu: a.Menu != nil,
		MostButtons: int32(a.MostButtons), ChoiceLists: a.Lists, MostFiles: int32(a.MostFiles), SharedThreads: a.SharedThreads,
		LimitVariable: strings.TrimSpace(a.LimitVariable), Tier: strings.TrimSpace(a.Tier), Marks: a.Marks, Drafts: a.Draft != nil,
		StatusLine: a.Status != nil, ChoicesVariable: strings.TrimSpace(a.ChoicesVariable), Words: a.Words, Rich: a.Rich != nil,
		RichDrafts: a.RichDraft != nil, Webhook: a.Posted != nil, SignIn: a.SignIn, Listen: strings.TrimSpace(a.Listen)}
	if a.VoiceLongest > 0 {
		spec.VoiceLongest = durationpb.New(a.VoiceLongest)
	}
	if len(a.Display) > 0 {
		display, err := structOf(a.Display)
		if err != nil {
			return nil, fmt.Errorf("chat app %s has a display default that is no word, number, switch or list: %w", name, err)
		}
		spec.Display = display
	}
	// The speech of the replies being read aloud, by what icebath asks on each by
	var talking sync.Mutex
	talks, opened := map[string]ChatTalk{}, 0
	done := func(err error) (proto.Message, error) {
		if err != nil {
			return nil, err
		}
		return &protocolv1.ChatDone{}, nil
	}
	// A chat the app tells of, none for one it told nothing of
	told := func(chat *ChatPlace, err error) (proto.Message, error) {
		if err != nil {
			return nil, err
		}
		if chat == nil {
			chat = &ChatPlace{}
		}
		return chat, nil
	}
	return &binding{noun: "chat app", key: name, spec: spec, serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
		switch asked := request.(type) {
		case *protocolv1.ChatConnect:
			identity, err := a.Connect(ctx)
			// A connection the app refused for a while says so, and when to try again
			if later := (*ChatLater)(nil); errors.As(err, &later) {
				return &protocolv1.ChatConnected{Refused: later.Error(), Retry: durationpb.New(later.Wait)}, nil
			}
			if err != nil {
				return nil, err
			}
			return &protocolv1.ChatConnected{Identity: identity}, nil
		case *protocolv1.ChatPoll:
			queued, nudge := a.Asks.settle(asked.GetAnswers())
			// Questions that wait go at once, what arrived meanwhile going with the next ask
			if len(queued) > 0 {
				return &protocolv1.ChatEvents{Queries: queued}, nil
			}
			polling, cancel := context.WithCancel(ctx)
			defer cancel()
			if nudge != nil {
				go func() {
					select {
					case <-nudge:
						cancel()
					case <-polling.Done():
					}
				}()
			}
			events, err := a.Poll(polling)
			if later := (*ChatLater)(nil); errors.As(err, &later) {
				events, err = ChatEvents{Lost: later.Error(), Retry: later.Wait}, nil
			}
			// A Poll ended for a question queued meanwhile brought nothing more
			if err != nil && (ctx.Err() != nil || polling.Err() == nil) {
				return nil, err
			}
			out := &protocolv1.ChatEvents{Messages: events.Messages, Lost: events.Lost, Tell: events.Tell, Hung: events.Hung,
				Opened: events.Opened, Queries: a.Asks.taken()}
			if events.Wait > 0 {
				out.Wait = durationpb.New(events.Wait)
			}
			if events.Retry > 0 {
				out.Retry = durationpb.New(events.Retry)
			}
			return out, nil
		case *protocolv1.ChatSend:
			sent, err := a.Send(ctx, asked.GetChat(), asked.GetMessage())
			if err != nil {
				return nil, err
			}
			if sent == nil {
				sent = &ChatSent{}
			}
			return sent, nil
		case *protocolv1.ChatEdit:
			if a.Edit != nil {
				return done(a.Edit(ctx, asked.GetChat(), asked.GetTarget(), asked.GetMessage()))
			}
		case *protocolv1.ChatDelete:
			if a.Delete != nil {
				return done(a.Delete(ctx, asked.GetChat(), asked.GetTarget()))
			}
		case *protocolv1.ChatTyping:
			if a.Typing != nil {
				return done(a.Typing(ctx, asked.GetChat(), asked.GetWords()))
			}
		case *protocolv1.ChatReact:
			if a.React != nil {
				return done(a.React(ctx, asked.GetChat(), asked.GetTarget(), asked.GetEmoji(), asked.GetRemove()))
			}
		case *protocolv1.ChatFetch:
			if a.Fetch != nil {
				data, err := a.Fetch(ctx, asked.GetFile())
				if err != nil {
					return nil, err
				}
				return &protocolv1.ChatBytes{Data: data}, nil
			}
		case *protocolv1.ChatFinished:
			if a.Finished != nil {
				return done(a.Finished(ctx, asked.GetChat()))
			}
			return &protocolv1.ChatDone{}, nil
		case *protocolv1.ChatTalk:
			if a.Talk == nil {
				return &protocolv1.ChatTalking{}, nil
			}
			talk, playing := a.Talk(ctx, asked.GetChat())
			if !playing || talk == nil {
				return &protocolv1.ChatTalking{}, nil
			}
			talking.Lock()
			opened++
			id := "talk" + strconv.Itoa(opened)
			talks[id] = talk
			talking.Unlock()
			return &protocolv1.ChatTalking{Talk: id}, nil
		case *protocolv1.ChatSpeech:
			talking.Lock()
			talk := talks[asked.GetTalk()]
			if asked.GetEnd() {
				delete(talks, asked.GetTalk())
			}
			talking.Unlock()
			// Speech that ended already takes nothing more, which is no failure
			if talk == nil {
				return &protocolv1.ChatSpoken{}, nil
			}
			var err error
			if clip := asked.GetClip(); clip != "" {
				err = talk.Clip(clip, int(asked.GetRate()))
			}
			if data := asked.GetData(); err == nil && len(data) > 0 {
				err = talk.Write(data)
			}
			if asked.GetEnd() {
				if closing := talk.Close(asked.GetCut()); err == nil {
					err = closing
				}
			}
			// Someone talked over the reply, which is no failure: icebath reads the rest of it aloud no more
			if errors.Is(err, ErrChatTalkCut) {
				return &protocolv1.ChatSpoken{Cut: true}, nil
			}
			if err != nil {
				return nil, err
			}
			return &protocolv1.ChatSpoken{}, nil
		case *protocolv1.ChatJoin:
			if a.Join != nil {
				room, err := a.Join(ctx, asked.GetChat(), asked.GetPerson())
				if err != nil {
					return nil, err
				}
				if room == nil {
					room = &protocolv1.ChatRoom{}
				}
				return room, nil
			}
		case *protocolv1.ChatLeave:
			if a.Leave != nil {
				left, err := a.Leave(ctx, asked.GetChat())
				if err != nil {
					return nil, err
				}
				return &protocolv1.ChatLeft{Left: left}, nil
			}
		case *protocolv1.ChatRoomAsk:
			if a.Room != nil {
				room, err := a.Room(ctx, asked.GetChat())
				if err != nil {
					return nil, err
				}
				if room == nil {
					room = &protocolv1.ChatRoom{}
				}
				return room, nil
			}
		case *protocolv1.ChatWorking:
			if a.Working != nil {
				return done(a.Working(ctx, asked.GetChat(), asked.GetStage()))
			}
			return &protocolv1.ChatDone{}, nil
		case *protocolv1.ChatThread:
			if a.Thread != nil {
				return told(a.Thread(ctx, asked.GetChat(), asked.GetUnder(), asked.GetName()))
			}
		case *protocolv1.ChatRename:
			// A thread the app gives no other name keeps the one it has, which is no failure
			if a.Rename != nil {
				return done(a.Rename(ctx, asked.GetChat(), asked.GetFrom(), asked.GetTo()))
			}
			return &protocolv1.ChatDone{}, nil
		case *protocolv1.ChatTopic:
			if a.Topic != nil {
				return told(a.Topic(ctx, asked.GetChat(), asked.GetName()))
			}
		case *protocolv1.ChatDescribe:
			if a.Describe != nil {
				return told(a.Describe(ctx, asked.GetId()))
			}
		case *protocolv1.ChatList:
			if a.Chats != nil {
				chats, err := a.Chats(ctx)
				if err != nil {
					return nil, err
				}
				return &protocolv1.ChatPlaces{Chats: chats}, nil
			}
		case *protocolv1.ChatHistory:
			if a.History != nil {
				messages, err := a.History(ctx, asked.GetChat(), int(asked.GetLimit()), asked.GetBefore())
				if err != nil {
					return nil, err
				}
				return &protocolv1.ChatWritten{Messages: messages}, nil
			}
		case *protocolv1.ChatAcknowledge:
			// A press the app waits for no answer to needs none
			if a.Acknowledge != nil {
				return done(a.Acknowledge(ctx, asked.GetPress(), asked.GetText()))
			}
			return &protocolv1.ChatDone{}, nil
		case *protocolv1.ChatSettle:
			if a.Settle != nil {
				return done(a.Settle(ctx, asked.GetChat(), asked.GetTarget()))
			}
			return &protocolv1.ChatDone{}, nil
		case *protocolv1.ChatCommand:
			// An app without commands of its own leaves every one to the agent
			if a.Command == nil {
				return &protocolv1.ChatCommanded{}, nil
			}
			reply, handled, err := a.Command(ctx, asked.GetMessage())
			if err != nil {
				return nil, err
			}
			return &protocolv1.ChatCommanded{Reply: reply, Handled: handled}, nil
		case *protocolv1.ChatMenu:
			// An app without a menu of commands lists none, which is no failure
			if a.Menu != nil {
				return done(a.Menu(ctx, asked.GetCommands()))
			}
			return &protocolv1.ChatDone{}, nil
		case *protocolv1.ChatTasks:
			if a.Tasks != nil {
				err := a.Tasks(ctx, asked.GetChat(), asked.GetTitle(), asked.GetTasks())
				// A chat with no place for a card is no failure: icebath shows the card as text there where the profile asks for it
				if errors.Is(err, ErrChatNoCard) {
					return &protocolv1.ChatTasksShown{Nowhere: true}, nil
				}
				if err != nil {
					return nil, err
				}
				return &protocolv1.ChatTasksShown{}, nil
			}
		case *protocolv1.ChatTasksDone:
			if a.TasksDone != nil {
				return done(a.TasksDone(ctx, asked.GetChat()))
			}
			return &protocolv1.ChatDone{}, nil
		case *protocolv1.ChatDraft:
			if a.Draft != nil {
				return done(a.Draft(ctx, asked.GetChat(), asked.GetText()))
			}
		case *protocolv1.ChatRich:
			// What came of it goes back whatever it was, a failure among it, so icebath knows whether the reply may have been shown
			if a.Rich == nil {
				return &protocolv1.ChatRichShown{}, nil
			}
			sent, shown, err := a.Rich(ctx, asked.GetChat(), asked.GetInto(), asked.GetMarkdown(), asked.GetMessage())
			out := &protocolv1.ChatRichShown{Ids: sent.GetIds(), Thread: sent.GetThread(), Done: shown}
			if err != nil {
				out.Failure = err.Error()
			}
			return out, nil
		case *protocolv1.ChatRichDraft:
			if a.RichDraft == nil {
				return &protocolv1.ChatRichShown{}, nil
			}
			shown, err := a.RichDraft(ctx, asked.GetChat(), asked.GetMarkdown())
			if err != nil {
				return nil, err
			}
			return &protocolv1.ChatRichShown{Done: shown}, nil
		case *protocolv1.ChatPost:
			if a.Posted != nil {
				answer, err := a.Posted(ctx, asked)
				if err != nil {
					return nil, err
				}
				if answer == nil {
					answer = &ChatPosted{}
				}
				return answer, nil
			}
		case *protocolv1.ChatStatus:
			// An app without a line of what the bot does shows none, which is no failure
			if a.Status != nil {
				return done(a.Status(ctx, asked.GetChat(), asked.GetText()))
			}
			return &protocolv1.ChatDone{}, nil
		case *protocolv1.ChatClose:
			if a.Close != nil {
				return done(a.Close(ctx))
			}
			return &protocolv1.ChatDone{}, nil
		}
		return nil, unserved("chat app", name, request)
	}}, nil
}
