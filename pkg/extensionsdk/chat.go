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

	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Chat protocol message aliases exchanged between chat apps and icebath.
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

// Button styling hints for chat apps that support colored buttons.
const (
	ChatButtonGo   = "go"
	ChatButtonMain = "main"
	ChatButtonStop = "stop"
)

// Task card item statuses.
const (
	ChatTaskRunning = "running"
	ChatTaskDone    = "done"
	ChatTaskFailed  = "failed"
)

// Tool progress verbosity modes for chat apps.
const (
	ChatProgressOff     = "off"
	ChatProgressNew     = "new"
	ChatProgressAll     = "all"
	ChatProgressVerbose = "verbose"
	ChatProgressLog     = "log"
)

// ChatTier constants define default reply-display verbosity presets, from highest to lowest.
const (
	ChatTierHigh    = "high"
	ChatTierMedium  = "medium"
	ChatTierLow     = "low"
	ChatTierMinimal = "minimal"
)

// ChatDisplay constants identify display configuration keys overridden via ChatApp.Display.
const (
	ChatDisplayProgress       = "tool_progress"
	ChatDisplayGrouping       = "tool_progress_grouping"
	ChatDisplayCleanup        = "cleanup_progress"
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

// ChatOutgoing message roles.
const (
	ChatRoleAnswer   = "answer"
	ChatRoleInterim  = "interim"
	ChatRoleProgress = "progress"
)

// ErrChatTalkCut indicates speech playback was interrupted because someone spoke over the reply.
var ErrChatTalkCut = errors.New("Speech interrupted by barge-in.")

// ErrChatNoCard indicates the target chat cannot display a task card (for example outside a thread).
var ErrChatNoCard = errors.New("This chat does not support task cards.")

// ChatLater indicates a temporary chat app failure and specifies how long to wait before retrying.
type ChatLater struct {
	Err  error
	Wait time.Duration
}

func (l *ChatLater) Error() string {
	if l == nil || l.Err == nil {
		return "The chat app is temporarily unavailable. Try again shortly."
	}
	return l.Err.Error()
}

func (l *ChatLater) Unwrap() error {
	if l == nil {
		return nil
	}
	return l.Err
}

// Reply processing stages reported to voice rooms via ChatApp.Working.
const (
	ChatWorkBegan = protocolv1.ChatWork_CHAT_WORK_UNSPECIFIED
	ChatWorkLong  = protocolv1.ChatWork_CHAT_WORK_LONG
	ChatWorkEnded = protocolv1.ChatWork_CHAT_WORK_ENDED
)

// ChatTalk streams audio playback for a single reply in a chat or voice room.
type ChatTalk interface {
	Clip(format string, rate int) error
	Write(data []byte) error
	// Close ends playback after buffered audio finishes, or immediately when cut is true.
	Close(cut bool) error
}

// Text formatting modes supported by chat apps.
const (
	ChatMarkdown  = protocolv1.ChatFormat_CHAT_FORMAT_UNSPECIFIED
	ChatPlain     = protocolv1.ChatFormat_CHAT_FORMAT_PLAIN
	ChatHTML      = protocolv1.ChatFormat_CHAT_FORMAT_HTML
	ChatStars     = protocolv1.ChatFormat_CHAT_FORMAT_STARS
	ChatTableless = protocolv1.ChatFormat_CHAT_FORMAT_TABLELESS
	ChatSlack     = protocolv1.ChatFormat_CHAT_FORMAT_SLACK
	ChatDiscord   = protocolv1.ChatFormat_CHAT_FORMAT_DISCORD
)

// Message length measurement units for chat app limits.
const (
	ChatCountCharacters = protocolv1.ChatCount_CHAT_COUNT_UNSPECIFIED
	ChatCountUTF16      = protocolv1.ChatCount_CHAT_COUNT_UTF16
	ChatCountBytes      = protocolv1.ChatCount_CHAT_COUNT_BYTES
)

// ChatEvents contains incoming events and connection state returned by ChatApp.Poll.
type ChatEvents struct {
	Messages []*ChatMessage
	// Wait specifies how long to pause before the next Poll (zero polls immediately).
	Wait time.Duration
	// Lost reports an unrecoverable disconnect reason and optional retry backoff.
	Lost  string
	Retry time.Duration
	// Tell displays a connection prompt to the user (a single space clears it).
	Tell string
	// Hung lists voice rooms that closed automatically.
	Hung []*ChatPlace
	// Opened lists newly created empty threads to initialize sessions for.
	Opened []*ChatOpened
}

// ChatAsks lets a connected chat app query icebath asynchronously during Poll cycles.
// Calling Lets or Resumable from any goroutine wakes an active Poll to deliver the query.
type ChatAsks struct {
	mu      sync.Mutex
	next    int
	queued  []*protocolv1.ChatQuery
	waiting map[string]chan *protocolv1.ChatAnswer
	nudge   chan struct{}
}

// Lets checks whether the profile permits person to message the agent in chat without recording a message.
func (q *ChatAsks) Lets(ctx context.Context, chat *ChatPlace, person *ChatPerson) (bool, error) {
	answer, err := q.ask(ctx, &protocolv1.ChatQuery{Chat: chat, Person: person})
	if err != nil {
		return false, err
	}
	return answer.GetLets(), nil
}

// Resumable lists recent sessions in chat that person can resume via /resume.
func (q *ChatAsks) Resumable(ctx context.Context, chat *ChatPlace, person *ChatPerson) ([]*ChatResumable, error) {
	answer, err := q.ask(ctx, &protocolv1.ChatQuery{Chat: chat, Person: person, Resumable: true})
	if err != nil {
		return nil, err
	}
	return answer.GetSessions(), nil
}

func (q *ChatAsks) ready() {
	if q.waiting == nil {
		q.waiting, q.nudge = map[string]chan *protocolv1.ChatAnswer{}, make(chan struct{}, 1)
	}
}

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
	if len(queued) > 0 {
		select {
		case <-q.nudge:
		default:
		}
	}
	return queued, q.nudge
}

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

// ChatApp integrates an external messaging platform with icebath.
// Requires the chats kind grant:
//
//	grants:
//	  kinds: [chats]
//	  net: [api.pigeonpost.example]
//	needs: [PIGEON_TOKEN]
//
// Example long-polling chat app:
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
//					return fmt.Errorf("Pigeon Post returned %d: %s", response.Status, response.Body)
//				}
//				return json.Unmarshal(response.Body, out)
//			}
//			_, err := host.Register(extensionsdk.ChatApp{
//				Name: "pigeonpost", Title: "Pigeon Post", About: "Messaging via carrier pigeon", Limit: 4000, Groups: true,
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
	Name    string
	Title   string
	About   string
	Limit   int
	Count   ChatCount
	Format  ChatFormat
	Buttons bool
	Hint    string
	// Needs lists required environment variables. Apps without Needs stay disabled until manually enabled.
	Needs []string
	// Colons indicates chat IDs contain colons so addresses do not split on thread suffixes.
	Colons        bool
	Groups        bool
	Mentions      bool
	Bots          bool
	ID            string
	Trusted       bool
	Connect       func(ctx context.Context) (*ChatPerson, error)
	Poll          func(ctx context.Context) (ChatEvents, error)
	Send          func(ctx context.Context, chat *ChatPlace, message *ChatOutgoing) (*ChatSent, error)
	Edit          func(ctx context.Context, chat *ChatPlace, target string, message *ChatOutgoing) error
	Delete        func(ctx context.Context, chat *ChatPlace, target string) error
	Typing        func(ctx context.Context, chat *ChatPlace, words string) error
	React         func(ctx context.Context, chat *ChatPlace, target, emoji string, remove bool) error
	Fetch         func(ctx context.Context, file *ChatFile) ([]byte, error)
	Finished      func(ctx context.Context, chat *ChatPlace) error
	Silent        bool
	Thread        func(ctx context.Context, chat *ChatPlace, under, name string) (*ChatPlace, error)
	Rename        func(ctx context.Context, chat *ChatPlace, from, to string) error
	DirectThreads bool
	Topic         func(ctx context.Context, chat *ChatPlace, name string) (*ChatPlace, error)
	Describe      func(ctx context.Context, id string) (*ChatPlace, error)
	Chats         func(ctx context.Context) ([]*ChatPlace, error)
	History       func(ctx context.Context, chat *ChatPlace, limit int, before string) ([]*ChatMessage, error)
	Acknowledge   func(ctx context.Context, press *ChatPress, text string) error
	Settle        func(ctx context.Context, chat *ChatPlace, target string) error
	Command       func(ctx context.Context, message *ChatMessage) (reply string, handled bool, err error)
	Soundless     bool
	VoiceFormat   string
	VoiceLongest  time.Duration
	Talk          func(ctx context.Context, chat *ChatPlace) (ChatTalk, bool)
	Join          func(ctx context.Context, chat *ChatPlace, person *ChatPerson) (*ChatRoom, error)
	Leave         func(ctx context.Context, chat *ChatPlace) (bool, error)
	Room          func(ctx context.Context, chat *ChatPlace) (*ChatRoom, error)
	Working       func(ctx context.Context, chat *ChatPlace, stage ChatWork) error
	ReactionsOn   bool
	Quotes        bool
	Private       bool
	MostButtons   int
	Lists         bool
	MostFiles     int
	SharedThreads bool
	LimitVariable string
	Menu          func(ctx context.Context, commands []*ChatMenuItem) error
	Tasks         func(ctx context.Context, chat *ChatPlace, title string, tasks []*ChatTask) error
	TasksDone     func(ctx context.Context, chat *ChatPlace) error
	Asks          *ChatAsks
	// Marks restricts emoji reactions to a fixed set (empty allows any emoji).
	Marks           []string
	Tier            string
	Display         map[string]any
	Status          func(ctx context.Context, chat *ChatPlace, text string) error
	ChoicesVariable string
	Words           bool
	Draft           func(ctx context.Context, chat *ChatPlace, text string) error
	// Rich renders full Markdown replies natively when platform markup would lose formatting.
	Rich      func(ctx context.Context, chat *ChatPlace, into, markdown string, message *ChatOutgoing) (sent *ChatSent, done bool, err error)
	RichDraft func(ctx context.Context, chat *ChatPlace, markdown string) (bool, error)
	Posted    func(ctx context.Context, post *ChatPost) (*ChatPosted, error)
	Listen    string
	SignIn    *ChatSignIn
	Close     func(ctx context.Context) error
}

func (a ChatApp) bind() (*binding, error) {
	name, err := named("chat app", "a name", a.Name)
	if err != nil {
		return nil, err
	}
	if a.Connect == nil || a.Poll == nil || a.Send == nil {
		return nil, fmt.Errorf("chat app %s requires Connect, Poll, and Send functions", name)
	}
	if rooms := a.Join != nil; rooms != (a.Leave != nil) || rooms != (a.Room != nil) {
		return nil, fmt.Errorf("chat app %s with voice rooms requires Join, Leave, and Room functions", name)
	}
	if a.Thread == nil && (a.Rename != nil || a.DirectThreads) {
		return nil, fmt.Errorf("chat app %s with threads requires a Thread function", name)
	}
	if a.Tasks == nil && a.TasksDone != nil {
		return nil, fmt.Errorf("chat app %s with TasksDone requires a Tasks function", name)
	}
	if a.React == nil && (a.ReactionsOn || len(a.Marks) > 0) {
		return nil, fmt.Errorf("chat app %s with reactions requires a React function", name)
	}
	if a.Typing == nil && a.Words {
		return nil, fmt.Errorf("chat app %s with custom typing text requires a Typing function", name)
	}
	if a.Posted == nil && strings.TrimSpace(a.Listen) != "" {
		return nil, fmt.Errorf("chat app %s with Listen requires a Posted function", name)
	}
	if a.SignIn != nil && (strings.TrimSpace(a.SignIn.GetProvider()) == "" || strings.TrimSpace(a.SignIn.GetClientVariable()) == "") {
		return nil, fmt.Errorf("chat app %s with SignIn requires Provider and ClientVariable", name)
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
			return nil, fmt.Errorf("chat app %s display default must be a string, number, boolean, or list: %w", name, err)
		}
		spec.Display = display
	}
	var (
		talking     sync.Mutex
		lifecycleMu sync.Mutex
		closed      bool
	)
	talks, opened := map[string]ChatTalk{}, 0
	abortTalks := func() {
		talking.Lock()
		active := make([]ChatTalk, 0, len(talks))
		for id, talk := range talks {
			active = append(active, talk)
			delete(talks, id)
		}
		talking.Unlock()
		for _, talk := range active {
			_ = talk.Close(true)
		}
	}
	closeAll := func(ctx context.Context) error {
		abortTalks()
		lifecycleMu.Lock()
		if closed {
			lifecycleMu.Unlock()
			return nil
		}
		closed = true
		lifecycleMu.Unlock()
		if a.Close != nil {
			return a.Close(ctx)
		}
		return nil
	}
	done := func(err error) (proto.Message, error) {
		if err != nil {
			return nil, err
		}
		return &protocolv1.ChatDone{}, nil
	}
	told := func(chat *ChatPlace, err error) (proto.Message, error) {
		if err != nil {
			return nil, err
		}
		if chat == nil {
			chat = &ChatPlace{}
		}
		return chat, nil
	}
	release := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = closeAll(ctx)
	}
	return &binding{noun: "chat app", key: name, spec: spec, release: release, serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
		switch asked := request.(type) {
		case *protocolv1.ChatConnect:
			lifecycleMu.Lock()
			closed = false
			lifecycleMu.Unlock()
			identity, err := a.Connect(ctx)
			if later := (*ChatLater)(nil); errors.As(err, &later) {
				return &protocolv1.ChatConnected{Refused: later.Error(), Retry: durationpb.New(later.Wait)}, nil
			}
			if err != nil {
				return nil, err
			}
			return &protocolv1.ChatConnected{Identity: identity}, nil
		case *protocolv1.ChatPoll:
			queued, nudge := a.Asks.settle(asked.GetAnswers())
			// Flush pending queries immediately. Incoming events will be collected on the next poll.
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
			// Suppress cancellation errors when Poll was interrupted by a new ChatAsks query.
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
			if a.Command == nil {
				return &protocolv1.ChatCommanded{}, nil
			}
			reply, handled, err := a.Command(ctx, asked.GetMessage())
			if err != nil {
				return nil, err
			}
			return &protocolv1.ChatCommanded{Reply: reply, Handled: handled}, nil
		case *protocolv1.ChatMenu:
			if a.Menu != nil {
				return done(a.Menu(ctx, asked.GetCommands()))
			}
			return &protocolv1.ChatDone{}, nil
		case *protocolv1.ChatTasks:
			if a.Tasks != nil {
				err := a.Tasks(ctx, asked.GetChat(), asked.GetTitle(), asked.GetTasks())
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
			// Return the outcome even on error so icebath knows whether a message may have been posted.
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
			if a.Status != nil {
				return done(a.Status(ctx, asked.GetChat(), asked.GetText()))
			}
			return &protocolv1.ChatDone{}, nil
		case *protocolv1.ChatClose:
			return done(closeAll(ctx))
		}
		return nil, unserved("chat app", name, request)
	}}, nil
}
