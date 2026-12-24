// Package icebath is icebath, an agentic harness that runs as a server, as a Go package. A Go program imports it for two things: to
// start an icebath server inside its own process (Start), and to get a client for that server or for any other icebath server
// (Server.Client, Local, Remote, Connect). The program stays in control: icebath never runs its main loop. Everything icebath does is a
// typed Connect call on the one connection a Client hands out (Client.Conn), made through the generated clients in pkg/gen, such as
// sessionsv1connect.NewSessionServiceClient. The icebath program in cmd/icebath takes no arguments: started in a terminal it is the
// terminal client, a program that imports this package like any other, and started without a terminal it is Main, which runs a
// standalone server.
//
// # Four ways in
//
// Start runs an embedded server in this process, for the settings folder ICEBATH_HOME names, or the icebath folder in the user config
// folder, when ServerOptions.Dir is empty. Server.Client gives the program a client of it with the standing of the user at this
// computer:
//
//	srv, err := icebath.Start(ctx, icebath.ServerOptions{})
//	if err != nil {
//		return err
//	}
//	defer srv.Stop()
//	c, err := srv.Client(ctx, icebath.ClientOptions{Label: icebath.Label{Name: "notes", Kind: icebath.KindDesktop}, Answers: true})
//	if err != nil {
//		return err
//	}
//	defer c.Close()
//	listed, err := sessionsv1connect.NewSessionServiceClient(c.Conn()).List(ctx, &sessionsv1.ListRequest{})
//
// Local attaches to the server of a settings folder on this computer, a standalone server or a program that publishes its embedded
// server, through the folder's private control channel and single-use tickets, so the client proves it is the user at this computer
// without a password:
//
//	c, err := icebath.Local(ctx, "", icebath.ClientOptions{Answers: true, DesktopLocal: true})
//	if err != nil {
//		return err // an *AttachError when no server serves the folder
//	}
//	defer c.Close()
//	pong, err := serverv1connect.NewServerServiceClient(c.Conn()).Ping(ctx, &serverv1.PingRequest{})
//
// Remote dials a server on any computer with its password, which goes to that server alone:
//
//	c, err := icebath.Remote(ctx, "http://icebath:PASSWORD@192.168.1.20:7433", icebath.ClientOptions{Answers: true})
//	if err != nil {
//		return err // an *UnreachedError when the server does not answer or refuses the password
//	}
//	defer c.Close()
//	profiles, err := profilev1connect.NewProfileServiceClient(c.Conn()).List(ctx, &profilev1.ListRequest{})
//
// Connect follows the rule the icebath program's own clients follow for which server to use: the server the profile saved (Save,
// /server connect) while it answers, else the folder's server on this computer, else an embedded server it starts. It moves between
// them on its own while the program keeps one connection, and tells each move:
//
//	c, err := icebath.Connect(ctx, icebath.ConnectOptions{Client: icebath.ClientOptions{Answers: true, Events: func(e icebath.Event) {
//		if e.Kind == icebath.EventJoined {
//			reopened <- e.Reach // the program opens its streams again and calls Client.Hello
//		}
//	}}})
//	if err != nil {
//		return err
//	}
//	defer c.Close()
//
// # One server per process
//
// Every icebath package logs through one process-wide logger, which routes the records of one settings folder to that folder's logs.
// A server keeps more state that exists once per process: the record it stamps on every process it starts, the IPv4 preference and
// the protection the sandbox gives the process. So one icebath server runs in a process at a time, the standalone one included, and
// Start fails with ErrRunning while one runs. A program reaches the servers of other settings folders with Local, Remote and Connect.
//
// # What an embedded server leaves alone
//
// An embedded server never handles a signal, never ends the process and never sets an exit status. It changes neither the environment
// nor the working folder, writes nothing to the standard streams, and changes neither the resource limits nor the process title. It
// tells a service manager nothing, takes over no child process, and leaves the default HTTP transport and the name resolver alone. Its
// console log records go to ServerOptions.Logs and nowhere else. Two things are shared by design: the process-wide logger above, and the
// Go runtime's crash output, which goes to the folder's logs as well. That logger is in place from the moment the package is imported:
// it is the zerolog global logger and the slog default, so the standard log package writes to it too, holds the first records in memory
// and writes them to a server's logs once one runs, and shows none on the program's standard error. A program that logs with slog or
// the log package for itself sets its own slog default again after the import. An update or /restart never restarts the program: the server
// stops with ErrRestart and the program starts it again. Main, the standalone program, does own its process.
//
// # Windows
//
// A Client is one window of a client program: one view it shows, which the server knows by the window ID every request carries
// (HeaderWindow), with the profile, language and approvals setting of that view. Each constructor says hello once, declaring the
// program's Label, the server requests the window answers and the client features it has, resolves the window's language, starts
// answering the server's asks for the program's own doctor checks and status sections (Own), and holds the window on its profile for as
// long as the client reaches the server, so the server keeps the window and tells it when the profile is renamed or deleted
// (EventProfile). A client of a server on another computer also offers this computer to that server when the program gives it
// DeviceOptions. A program calls Hello itself after it opened its streams again, to catch up.
//
// # MCP
//
// A program that an MCP host starts and talks to over its standard input and output serves icebath's tools to that host through any
// client: Client.ServeMCP relays the host's lines to an MCP session on the server, with no key and nothing that runs the icebath
// program. Other programs reach the server's MCP endpoint over HTTP, at the address McpService.Endpoint gives.
//
// # Signing in
//
// Every sign-in to a model provider runs on the server, and the client does only the steps that need the user's own computer, when the
// server asks for them: it opens a link in the user's browser, catches the browser's return at a loopback address and passes it to the
// server, and reads a file the user picks. Client.SignIn drives a whole sign-in, with the program's callbacks for whatever the user sees
// or decides, and returns the account it saved. The ways to sign in come from ProviderService.SignInMethods:
//
//	signed, err := c.SignIn(ctx, icebath.SignInOptions{Spec: way.GetSpec(), Method: way.GetName(),
//		Show: func(link, code string) { shown <- link + " " + code },
//		Ask: func(ctx context.Context, question icebath.SignInQuestion) (string, error) { return answer(ctx, question) }})
//
// The sign-ins of MCP servers, extensions and the Spotify tool give a window their link in the answer of a slash command, which
// OpenAction opens on this computer for a window that declared FeatureOpen.
//
// # This computer
//
// What a client does on its own computer is here as well, and the server decides everything else. Client.Environment gives the first
// message of a session the variables of this process that the server's rules keep. SaveExport, SaveBackup and SaveSessions save what a
// server sends on this computer's disk, checked against the digest it sends and never over a file unless told, and UploadProfile,
// UploadBackup, UploadDistribution and UploadSessions send an archive, a folder or a session export this computer holds, and
// RestoreSessions restores an uploaded session export on a server on any computer. EncodeValue and DecodeValue write and read setting
// values in the grammar ConfigService takes, and SaveSettings saves several in one write. PickLanguage, Words, Carry and FollowLanguage
// give the window its language and the program its own words in it. FollowExtensions and FollowWidgets follow the extension and widget
// lists, and OpenWidget drives a widget the program shows in a window that declared FeatureWidgets. RefusalOf reads a server's refusal
// in its typed form.
//
// # Voice
//
// Voice mode runs on the server: it finds where speech starts and ends, transcribes it, sends it to the session, reads the reply aloud
// sentence by sentence and lets the user talk over it. A client hears the user and plays the reply. PushToTalk, HandsFree and WakeWord
// run a conversation on this computer's microphone and speaker, or on the program's own audio path (VoiceSource, VoiceSink), over one
// two-way stream or over Open and ordered pushes where the connection cannot stream requests, and tell the server what sounded, from
// which the server tells the model the words the user heard before talking over a reply:
//
//	conv, err := c.PushToTalk(ctx, icebath.VoiceOptions{Events: func(e *speechv1.DuplexEvent) { shown <- e }})
//	if err != nil {
//		return err
//	}
//	defer conv.Close()
//	conv.Press() // and conv.Release() when the user lets go
//
// Dictate is live dictation without a session, ReadAloud reads a text aloud, and ListenForWake feeds the server's wake-word listener
// this computer's microphone. VoiceService and SpeechService in proto/icebath/speech/v1 give a program in another language the same.
//
// # Events
//
// A server and a client tell the program what happens to them through the Events function of their options: notices, a change in the
// server's place in its settings folder, updates, memory pressure and the server's stop for a server, and every server reached, every
// fallback, a host that left and a profile that moved for a client. Events arrive in the order they happened, one at a time, from one
// goroutine, and the receiver returns quickly. A client that moves to another server ends the streams open on the server it left with
// the code Unavailable and the cause ErrMoved. The program opens them again, which reaches the server the client moved to.
//
// # Following streams
//
// The server streams every change a client would otherwise ask for again and again. Follow keeps one such stream for as long as the
// program wants it: it opens the stream, hands each message on, and when the stream breaks it waits a pause that grows from FollowPause to
// FollowPauseMost, opens the stream again from where it stopped, by its cursor, its snapshot or its whole answer as each stream's protocol
// says, and tells every break and resume (FollowEvent). After a move to another server, or when the window it follows switches profile,
// it opens the stream there at once. The client's typed followers sit on it, one for each stream a client keeps open: FollowSession keeps
// a session's Transcript while its events come, FollowSettings, FollowLog, FollowRoom, FollowUpdates and the followers of lists and jobs
// keep the rest, and FollowSudo, FollowCodes and FollowConnections hold the prompts a window answers:
//
//	w := c.FollowSession(ctx, session, icebath.SessionOptions{Events: func(e icebath.SessionEvent) { shown <- e }})
//	defer w.Stop()
//	text, _ := w.Transcript().Draft()
//
// Presence sends the window's activity reports in order, Run runs one message to its end and survives a lost stream, and Fences, Resend
// and Through are the session store's fences and the end of a task stream.
//
// # Waits
//
// Most calls wait RequestWait for their answer, and ClientOptions.TimedOut is asked whether to send one that went unanswered again. A
// stream that stays quiet that long is asked whether its server still answers, and ends with Silent when it does not. A call that can run
// for minutes, such as an install or a model call, waits as long as it takes. The method options of the protos say which call is which
// (proto/icebath/options/v1). ClientOptions.Wait, or ICEBATH_RPC_TIMEOUT_MS in the program's environment, sets another wait. A session
// open that the folder's server restarts under waits for the server that takes over, and is sent to it (ClientOptions.Restarting).
//
// # Other languages
//
// Nothing here is Go only. A program in another language generates a Connect client from the protos in proto/icebath, or posts JSON to
// the server's Connect routes, which answer at /icebath.<feature>.v1.<Service>/<Method>. The pieces a client keeps itself, which this
// package carries for Go, are protocols written down in docs/FRONTEND_CONTRACT.md: the request headers (HeaderProfile, HeaderWindow,
// HeaderLanguage, HeaderYolo, HeaderTicket), the settings folder's control channel and its tickets, the server a profile saved, the hello
// and its declaration, holding the window on its profile, the doctor and status asks a client answers, the activity report, the shell a
// session learns about, the steps of a sign-in on the user's computer, the files a client saves and sends, the grammar of setting
// values, the window's language and the program's own words, following lists and driving a widget, following every stream across its
// breaks and building a session's transcript from its events, and the device bridge.
package icebath

import (
	"cmp"
	"fmt"
	"path/filepath"

	"github.com/lotekrelay/icebath/v2/internal/kernel"
	"github.com/lotekrelay/icebath/v2/internal/profile"
)

// Main runs the icebath server while the process lives, like the icebath program: it stops the server on a termination signal, writes
// what ended a failed run to standard error and ends the process with the status the run asked for. It takes no arguments.
func Main() {
	kernel.Main()
}

// Home returns the settings folder the icebath program uses on this computer: the folder ICEBATH_HOME names, or the icebath folder in
// the user config folder.
func Home() (string, error) {
	dir, _, err := profile.Home()
	return dir, err
}

// pick is the profile a client starts on and what picked it: ICEBATH_HOME pinning a profile folder, ICEBATH_PROFILE naming one, or the
// program.
type pick struct {
	name, by string
}

// folder returns the absolute settings folder dir, or the folder Home returns when dir is empty, and the profile a client starts on
// there: name when it is set, otherwise a profile ICEBATH_HOME pins or ICEBATH_PROFILE gives. It reads the folder Home returns like the
// standalone server reads it: under sudo, a profile only the invoking user's folder has opens that folder instead.
func folder(dir, name string) (string, pick, error) {
	given := dir != ""
	pinned := ""
	if !given {
		var err error
		if dir, pinned, err = profile.Home(); err != nil {
			return "", pick{}, err
		}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", pick{}, fmt.Errorf("icebath cannot tell where the settings folder %s is: %w.", dir, err)
	}
	picked := pick{name: name}
	if picked.name == "" {
		picked.name, picked.by = profile.Chosen(pinned)
	}
	if !given {
		opening := cmp.Or(picked.name, profile.Opening(abs))
		if sudo := profile.SudoHome(abs, opening); sudo != "" {
			abs, picked.name = sudo, opening
		}
	}
	return abs, picked, nil
}
