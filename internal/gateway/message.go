package gateway

import (
	"context"
	"io"
	"net/http"
	"time"
)

// Kinds of chat, by the names sessions record them under
const (
	// One person and the bot
	Direct = "dm"
	// Several people who all write
	Group = "group"
	// A place of a server or a workspace that people post in, such as a Slack channel
	Channel = "channel"
)

// Kinds of file a message carries
const (
	Image    = "image"
	Audio    = "audio"
	Video    = "video"
	Document = "document"
	// Audio a person recorded to be heard as a message, which the app shows as a voice bubble
	Voice = "voice"
	// A moving picture without sound that plays on its own
	Animation = "animation"
	Sticker   = "sticker"
)

// Where on a chat app a message is written: the chat, and the thread or topic inside it
type Chat struct {
	// Id of the chat on the app
	ID string `json:"id"`
	// Direct, Group or Channel
	Kind string `json:"kind,omitempty"`
	// What the app calls the chat, such as a group's name
	Title string `json:"title,omitempty"`
	// Id of the thread or topic inside the chat, empty outside one
	Thread string `json:"thread,omitempty"`
	// What the app calls that thread or topic, where it has a name and the app tells it
	Topic string `json:"topic,omitempty"`
	// Id of the server, workspace or team the chat is part of, empty for a chat of none
	Scope string `json:"scope,omitempty"`
}

// Who wrote a message
type Person struct {
	// Id of the person on the app
	ID string `json:"id"`
	// What the person is called there
	Name string `json:"name,omitempty"`
	// Other things the app knows the person by, such as a handle, a phone number or an email address
	Aliases []string `json:"aliases,omitempty"`
	// Another bot wrote it
	Bot bool `json:"bot,omitempty"`
	// Roles the person holds in the chat's server, on apps that have them
	Roles []string `json:"roles,omitempty"`
	// Language the app says the person uses, as it names it, such as de or pt-BR; empty on apps that say none
	Language string `json:"language,omitempty"`
}

// A file a message carries. One that arrived names where its bytes come from, an address anyone with the link reads or an id only the
// connection can fetch; one to send names the file of this computer that holds it
type File struct {
	// Image, Audio, Video, Document, Voice, Animation or Sticker
	Kind string
	// Name of the file as the sender gave it, and its media type, either empty when the app tells neither
	Name, MIME string
	// Bytes it holds, zero when the app does not say
	Size int64
	// Seconds a recording lasts, zero when the app does not say
	Seconds float64
	// Address the bytes are read from as they are
	URL string
	// Id the connection fetches the bytes by, for an app whose files only the account reads
	ID string
	// File of this computer that holds the bytes
	Path string
	// Text sent with the file
	Caption string
}

// Message a reply answers, as far as the app told
type Quote struct {
	ID   string
	From Person
	Text string
	// The bot wrote the message answered
	Own bool
}

// A choice a person picked under a message of the bot
type Press struct {
	// What the button carries, as it was sent
	Data string
	// Message the button sits under
	Message string
	// What the app needs to answer the press, such as the id of a callback query
	Token string
}

// What arrived on a chat app: a message a person wrote, or a button of the bot's that a person pressed
type Message struct {
	// Id of the message on the app, which a later copy of the same message carries too
	ID   string
	Chat Chat
	From Person
	Text string
	// Files it carries
	Files []File
	// Message it answers, nil for one that answers none
	Reply *Quote
	// It names the bot or answers one of its messages
	Mentioned bool
	// It names other bots and not this one
	Others bool
	// The app says the bot already takes part in the thread it was written in
	Joined bool
	// Button pressed, nil for a message
	Press *Press
	// The person changed a message sent earlier, which carries the same id
	Edited bool
	// The person took back a message sent earlier, which carries the same id and nothing else: what was kept of it goes, and nothing
	// is answered
	Withdrawn bool
	// It can wait: where the session is at work it is taken up once that work ended, whatever the session's settings do with a message
	// that arrives meanwhile, as a hint that something waits elsewhere is no reason to stop or steer what runs. One that says what a
	// message already waiting says adds nothing to it
	Waits bool
	// The person pressed what the app shows to stop the reply being written, such as the button of a draft: it carries nothing else
	Stop bool
	// The person said it aloud in a room the bot sits in: its files are recordings of what was said, whose words become its text, and
	// nothing comes of one no words are heard in
	Spoken bool
	// The person said it over a reply the bot was reading aloud, which the connection stopped for it
	Cut bool
	// It came the way of the app that shows an answer to the one who wrote alone, such as a slash command of Slack: the answer to the
	// command it is goes back that way, as an Outgoing that is Private and answers its id
	Private bool
	// An emoji the person set on a message of the chat or took off it, nil for a message: it carries nothing else
	Reaction *Reaction
	// When it was written, the time it arrived when the app does not say
	Time time.Time

	// The person opened the chat without writing, which readies its session and is answered with nothing (Link.Opened)
	opening bool
}

// An emoji a person set on a message, or took off it
type Reaction struct {
	// Id of the message it is on
	Message string
	Emoji   string
	// The person took it off
	Removed bool
}

// A choice a person can press under a message
type Button struct {
	Label string
	// What a press of it sends back, kept short as apps bound it
	Data string
	// Address it opens instead of sending anything back
	URL string
	// How it looks where the app colours its buttons: ButtonGo, ButtonMain or ButtonStop, plain when empty
	Style string
}

// How a button looks where the app colours its buttons
const (
	// An answer that lets something go ahead, green where the app has colours
	ButtonGo = "go"
	// An answer that goes further than the others, the app's own colour
	ButtonMain = "main"
	// An answer that refuses or ends something, red where the app has colours
	ButtonStop = "stop"
)

// What is posted in a chat
type Outgoing struct {
	// Text as the app shows it, already rendered and within its limit
	Text string
	// Message it answers, empty for none
	Reply string
	// Files posted with it, the text their caption where the app has captions: one, or several images together up to the app's
	// Platform.MostFiles
	Files []File
	// Rows of choices under it
	Buttons [][]Button
	// It makes no sound on the person's phone
	Silent bool
	// It is changed as it grows, and a Settler is told once it took its last form: a reply that is still being written, whose Role is
	// Answer or Interim, or the lines of tool progress, whose Role is Progress
	Growing bool
	// What it is of the session's doing: Answer, Interim, Progress, or Aside when empty, on every post and change. An app that hands
	// whoever asked one result takes the answer for it
	Role string
	// People the text calls by name, each where it calls them, so an app with mentions of its own tells them: none for a text that calls
	// nobody the chat knows
	Mentions []Mention
	// It goes to one person alone where the connection still can, and is posted in the chat otherwise: to the one To names, or else as
	// the answer to a command that came the way of the app that shows an answer to the one who wrote alone, such as a slash command of
	// Slack, whose message Reply names
	Private bool
	// Person a Private message is shown to alone, such as in an ephemeral message of Slack: the one a notice of the host concerns, where
	// the profile has notices go so, such as why their reply failed or what their command did. Nobody for the answer of a command that
	// came the app's private way, which Reply names
	To Person
	// Choices shown as a list a person picks one of, such as a select menu, for an app that has Lists: each a label and what picking it
	// sends back, as a button would. Set in place of Buttons where the choices are more than the app's buttons
	List []Button
}

// A person a text calls by name, as the people who wrote in the chat are known to the host
type Mention struct {
	Person Person
	// The words of the text that call them, such as @Ann, which an app that writes mentions its own way puts its own in the place of
	Text string
}

// What a message posted is of its session's doing
const (
	// Something told beside the reply, such as what a command did or why a reply failed
	Aside = ""
	// What the agent wrote on the way to its answer, such as before it calls a tool
	Interim = "interim"
	// The agent's answer, which its reply ends with
	Answer = "answer"
	// What the agent does on the way to its answer, apart from what it writes: the lines of tool progress, which grow and are changed in
	// a message of their own, and the card of tasks shown as text
	Progress = "progress"
)

// Ids of what a send posted, in order, more than one when the app took the message in parts
type Sent struct {
	IDs []string
	// Thread the post started, such as the post of a forum, which the rest of what is posted goes on in; empty for none
	Thread string
}

// First message a send posted, empty when the app tells no ids
func (s Sent) ID() string {
	if len(s.IDs) == 0 {
		return ""
	}
	return s.IDs[0]
}

// A profile's live connection to one chat app
type Connection interface {
	// Posts the message in the chat
	Send(ctx context.Context, chat Chat, message Outgoing) (Sent, error)
	// Ends the connection and whatever it listens on
	Close() error
}

// Connection whose messages can be changed after they were posted, which a reply streams through
type Editor interface {
	Edit(ctx context.Context, chat Chat, id string, message Outgoing) error
}

// Connection that takes its messages back
type Deleter interface {
	Delete(ctx context.Context, chat Chat, id string) error
}

// Connection that shows the person a reply is being written, for the few seconds the app keeps saying so
type Typer interface {
	Typing(ctx context.Context, chat Chat) error
}

// Connection that marks a message with an emoji, and takes the mark off again
type Reactor interface {
	React(ctx context.Context, chat Chat, id, emoji string) error
	Unreact(ctx context.Context, chat Chat, id, emoji string) error
}

// Reactor of an app that takes only some emoji as reactions, such as the tapbacks of iMessage: the emoji it takes, with or without the
// mark that asks for an emoji's coloured form. The host sets and names under its prompts only those, an answer with none of them named
// by its word alone and a choice by its number alone. None given, or a Reactor that is no Marked, takes any emoji
type Marked interface {
	Marks() []string
}

// Connection that pins a message at the top of its chat, where everyone in the chat sees it, and unpins it again
type Pinner interface {
	Pin(ctx context.Context, chat Chat, id string) error
	Unpin(ctx context.Context, chat Chat, id string) error
}

// Connection that answers the press of a button, which apps wait a few seconds for: text shown to the one who pressed, empty for none
type Acknowledger interface {
	Acknowledge(ctx context.Context, press Press, text string) error
}

// Connection that reads the bytes of a file only the account can fetch
type Fetcher interface {
	Fetch(ctx context.Context, file File) (io.ReadCloser, error)
}

// Connection that tells what the app knows of a chat
type Describer interface {
	Describe(ctx context.Context, id string) (Chat, error)
}

// Connection that lists the chats the account is in, as far as the app tells
type Lister interface {
	Chats(ctx context.Context) ([]Chat, error)
}

// Connection that starts a thread in a chat, under the message given or on its own
type Threader interface {
	Thread(ctx context.Context, chat Chat, under, name string) (Chat, error)
}

// Connection of an app that shows the Markdown of a whole reply itself where the app's markup would lose some of it, such as a table.
// With no message named it posts the reply, and with one it puts the reply in the place of that message, which showed the reply being
// written. What it gives back says which of four things happened: not done and no error, the reply is none of the connection's to show
// and goes the usual way at once; not done with an error, the app refused or could not take it and nothing of it was posted or changed,
// so it goes the usual way at once too; done and no error, the app shows it; done with an error, the app may have shown it, as when the
// answer to the post was lost, so the host shows nothing in its place now and posts the whole reply again later rather than twice
type Richer interface {
	Rich(ctx context.Context, chat Chat, into, markdown string, out Outgoing) (sent Sent, done bool, err error)
}

// Connection of an app that shows the Markdown of a reply being written in a draft, whether it did
type RichDrafter interface {
	DraftRich(ctx context.Context, chat Chat, markdown string) bool
}

// Connection of an app with threads in chats of one person too, which says whether a talk that begins in such a chat outside any thread
// is moved into a thread made for it
type DirectThreader interface {
	Threader
	ThreadsDirect(chat Chat) bool
}

// Connection that gives a thread of a chat another name. From is the name the host last gave the thread, empty when it gave none: a
// thread a person named since is left as it is, as far as the app tells
type Renamer interface {
	Rename(ctx context.Context, chat Chat, from, to string) error
}

// Connection of an app whose threads are known by name: it tells the thread a name stands for in the chat, made when the chat has none
// of that name. The id of a thread is given back as it is
type Topical interface {
	Topic(ctx context.Context, chat Chat, name string) (Chat, error)
}

// Connection that reads the messages written in a chat before, newest last, at most so many and only those before the message given
type Historian interface {
	History(ctx context.Context, chat Chat, limit int, before string) ([]Message, error)
}

// Connection that knows the account it is signed in as. Its id is the account's own, the same wherever that account signs in and another
// for any other account, so the host keeps each account to one profile at a time on this computer; none while the connection does not
// know it yet
type Identified interface {
	Identity() Person
}

// Connection of an app that waits for a whole reply, as one does that hands whoever asked one result: it is told once the agent has
// nothing more to write in a chat, so whoever still waits there for an answer gets none
type Finisher interface {
	Finished(ctx context.Context, chat Chat)
}

// Connection of an app that shows the person a draft of the reply being written, where the app has drafts of its own: each call shows
// the reply as it stands, and the draft goes once the reply is posted
type Drafter interface {
	Draft(ctx context.Context, chat Chat, text string) error
}

// Connection of an app that shows a message as still being written until it is told otherwise, such as a card that is streamed onto: it
// is told once a message that showed a reply took its last form, after which the message is changed no more
type Settler interface {
	Settle(ctx context.Context, chat Chat, id string) error
}

// Connection of an app that shows the tools a reply runs as a card of tasks, such as the plan of a reply in Slack, where the profile asks
// for task cards and the person did not turn tool progress off; the card takes the place of the lines of tool progress. Neither is
// called for a reply that may be left out, as the card stays in the chat whatever the reply comes to
type Tasker interface {
	// Shows the tasks of the reply under way, the newest few in the order they started, each time a tool call of the reply starts or
	// ends: the first call of a reply makes its card and the next ones change it. An error leaves the card as it was for the rest of
	// the reply, which then shows its tasks as text in a message the host changes; ErrNoCard, for a chat with no place for a card, does
	// so only where the profile shows tool progress in the chats of the app
	Tasks(ctx context.Context, chat Chat, title string, tasks []Task) error
	// Settles the card of the reply that ended, or that the chat stopped hearing of, its tasks as last shown; called once for a reply
	// whose card was shown
	TasksDone(ctx context.Context, chat Chat)
}

// Connection of an app with a line of its own that says what the bot does, such as the status of a thread of Slack: each call shows
// what it does now, such as "is using Read file: main.go…", as the profile's status line asks, and empty text takes the line away once
// the tool call ends or the reply does
type StatusLine interface {
	ShowStatus(ctx context.Context, chat Chat, text string) error
}

// One tool call of a reply as a card of tasks shows it
type Task struct {
	// Id of the call, the same from the call that shows it start to the one that shows it end
	ID string
	// What the call does: the tool's title, and what it works on after it
	Title string
	// TaskRunning, TaskDone or TaskFailed
	Status string
}

// How a task of a card stands
const (
	TaskRunning = "running"
	TaskDone    = "done"
	TaskFailed  = "failed"
)

// Connection that answers commands of its own app, such as one that signs a person in to send files as them. It is asked of every
// message that starts with a slash from someone the profile lets in, and says whether the message was a command of its own; what it
// gives is posted in the chat as the answer
type Commander interface {
	Command(ctx context.Context, message Message) (reply string, handled bool)
}

// Connection of an app with a menu of commands of its own, such as Telegram's list under the slash, Discord's slash commands or a slash
// command of Slack that carries what follows it: handed the commands a person may run in its chats once it is connected, and again
// whenever they changed, the commands of the server and those the chats answer themselves among them. A command typed or picked there
// arrives as a message whose text is the command with its slash
type Menu interface {
	Menu(ctx context.Context, commands []Command) error
}

// A command as an app with a menu of commands lists it: its name without the slash, the other names it answers to, what may follow it
// and what it does in a phrase
type Command struct {
	Name    string
	Aliases []string
	Usage   string
	Help    string
	// It steers the work of the session: stops it, takes it back, sends it again, answers what it waits on or sets more beside it. A chat
	// of several people that keeps the steering of its session to one of them has that one alone run it, which an app learns from Menu
	// without naming any command itself
	Steers bool
}

// Connection of an app that posts what happens to it over HTTP. The HTTP API of this icebath hands it what arrives for the app at the
// API's own address, so one port can take the posts of every app of every profile. The request is as it arrived, so a signature over
// the address it was posted to still holds, and the connection checks that a post is the app's as it does at its own address; one that
// takes no posts as it is set up refuses them
type Webhook interface {
	Posted(w http.ResponseWriter, r *http.Request)
}

// Connection of an app where the bot speaks aloud to a chat, which opens what plays the speech of one reply; false while nothing plays
// speech for the chat, such as when the bot sits in no room of its server
type Talker interface {
	Talk(ctx context.Context, chat Chat) (Talk, bool)
}

// Connection of an app with rooms people talk in aloud, which the bot joins to listen and to speak. What is said there arrives as
// messages of the chat the bot was asked from, marked as spoken
type Caller interface {
	// Joins the room the person is in, with what is said there going to the chat
	Join(ctx context.Context, chat Chat, person Person) (Room, error)
	// Leaves the room of the chat's server, false when the bot was in none
	Leave(ctx context.Context, chat Chat) (bool, error)
	// The room of the chat's server the bot is in, false for none
	Room(chat Chat) (Room, bool)
}

// Connection of an app where the bot speaks aloud to a chat, which lets the people listening hear that the bot works on a reply to
// them: it is told each stage of the work once, for a reply that is read aloud
type Worker interface {
	Working(ctx context.Context, chat Chat, stage int)
}

// Connection that has the methods of rooms and may yet have no rooms, such as one of an app an extension brings: true takes it for a
// connection without rooms
type Roomless interface {
	Roomless() bool
}
