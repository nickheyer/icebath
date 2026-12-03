package extensionsdk

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Way to sign the accounts of the providers it names in, which a person picks among the ways to connect an account in /providers. Its Run
// drives the sign-in one step at a time through the SignInFlow it is handed: what it says, the address to open and the code to type there,
// what it asks the person, and the loopback address icebath listens at for the browser to come back to. What it grants is kept by icebath
// in the account, never in the extension's files, and handed back to Renew, Check and SignOut. Holding the sign-ins of a person's accounts
// is a matter of trust, so the manifest grants the kind signin:
//
//	grants:
//	  kinds: [signin]
//	  net: [login.mycompany.example]
//
// A whole extension, a sign-in by a device code that hands out keys of the provider mymodels:
//
//	func init() {
//		extensionsdk.Register(func(host extensionsdk.Host) error {
//			_, err := host.Register(extensionsdk.SignInMethod{
//				Name: "sso", Title: "My Company sign-in", Providers: []string{"mymodels"},
//				Run: func(ctx context.Context, flow *extensionsdk.SignInFlow) (*extensionsdk.SignInGrant, error) {
//					device, err := startDevice(ctx, host)
//					if err != nil {
//						return nil, err
//					}
//					flow.Show(device.Link, device.Code)
//					flow.Say("Approve the sign-in in your browser.")
//					token, err := pollDevice(ctx, host, device)
//					if err != nil {
//						return nil, err
//					}
//					return &extensionsdk.SignInGrant{APIKey: token.Access, Identity: token.Email, Expires: token.Expires,
//						Kept: map[string]string{"refresh": token.Refresh}}, nil
//				},
//				Renew: func(ctx context.Context, held extensionsdk.SignInHeld) (*extensionsdk.SignInGrant, error) {
//					token, err := refresh(ctx, host, held.Kept["refresh"])
//					if err != nil {
//						return &extensionsdk.SignInGrant{Refused: "My Company refused to renew the sign-in."}, nil
//					}
//					return &extensionsdk.SignInGrant{APIKey: token.Access, Expires: token.Expires,
//						Kept: map[string]string{"refresh": token.Refresh}}, nil
//				},
//			})
//			return err
//		})
//	}
//
//	func main() { extensionsdk.Main() }
type SignInMethod struct {
	// Name among the sign-ins of the extension, and what a person calls it as a way to connect
	Name  string
	Title string
	About string
	// Kinds of provider whose accounts it signs in, by their names
	Providers []string
	// Signs an account in, the flow saying and asking what it needs; what it grants
	Run func(ctx context.Context, flow *SignInFlow) (*SignInGrant, error)
	// Renews what it granted before its key expires; a grant with Refused set for a sign-in that must be made again. Nil for none
	Renew func(ctx context.Context, held SignInHeld) (*SignInGrant, error)
	// Who a sign-in is and whether it still holds, as a person checks it: what it says of it, and why it ended, empty while it holds. Nil
	// for none
	Check func(ctx context.Context, held SignInHeld) ([]SignInDetail, string, error)
	// Ends a sign-in at the provider as its account goes; nil for none
	SignOut func(ctx context.Context, held SignInHeld) error
}

// What a sign-in granted: the key the account's requests carry, who signed in, when the key stops working, zero for never, and what the
// extension keeps of it to renew it. Refused, on a renewal, is why it could not be renewed, so the person signs in again
type SignInGrant struct {
	APIKey   string
	Identity string
	Expires  time.Time
	Kept     map[string]string
	Refused  string
}

// A sign-in an account keeps: its key, what the extension kept of it, the kind of provider and the provider's settings
type SignInHeld struct {
	APIKey   string
	Kept     map[string]string
	Provider string
	Settings map[string]string
}

// One thing said of a sign-in, such as who it signs in as
type SignInDetail struct {
	Name, Value string
}

// One sign-in as it runs, handed to the Run of a SignInMethod: what it says and shows goes with the next step, and Ask, Browser and Code
// wait for the person or the browser
type SignInFlow struct {
	// Kind of provider the account is of, the provider's settings by their names below it, and whether the person is on another computer
	// than icebath, whose browser can't come back to a loopback address of icebath's
	Provider string
	Settings map[string]string
	Remote   bool
	id       string
	steps    chan *protocolv1.SignInStep
	answers  chan *protocolv1.SignInAnswer
	stop     context.CancelFunc
	mu       sync.Mutex
	said     []string
	link     string
	code     string
	// The flow waits for an answer now, so one icebath gives is taken
	awaiting bool
	// It ended: what it granted, or why it failed
	ended   bool
	granted *protocolv1.SignInGranted
	failure error
}

// Says lines to the person with the next step
func (f *SignInFlow) Say(lines ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.said = append(f.said, lines...)
}

// Shows the address to open and the code to type there, empty for none, with the next step
func (f *SignInFlow) Show(link, code string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.link, f.code = link, code
}

// Hands icebath one step with what was said and shown since the last, and waits for its answer
func (f *SignInFlow) step(ctx context.Context, step *protocolv1.SignInStep) (*protocolv1.SignInAnswer, error) {
	f.mu.Lock()
	step.Flow, step.Say, step.Link, step.Code = f.id, f.said, f.link, f.code
	f.said, f.link, f.code = nil, "", ""
	f.mu.Unlock()
	select {
	case f.steps <- step:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case answer := <-f.answers:
		return answer, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Asks the person a question, masked when secret, and answers what they typed
func (f *SignInFlow) Ask(ctx context.Context, question string, secret bool) (string, error) {
	answer, err := f.step(ctx, &protocolv1.SignInStep{Ask: question, Secret: secret})
	return answer.GetText(), err
}

// Has icebath listen for the browser at the loopback address, such as http://127.0.0.1:43827/callback, or http://127.0.0.1:0/callback
// for any port, and check it comes back carrying the state given; the address icebath listens at, which the address to open names as its
// redirect
func (f *SignInFlow) Browser(ctx context.Context, listen, state string) (string, error) {
	answer, err := f.step(ctx, &protocolv1.SignInStep{Listen: listen, State: state})
	return answer.GetListening(), err
}

// Waits for the browser to come back to the address Browser listens at, answering the code it came back with. Show the address to open
// before it
func (f *SignInFlow) Code(ctx context.Context) (string, error) {
	answer, err := f.step(ctx, &protocolv1.SignInStep{Waits: true})
	return answer.GetCode(), err
}

// Ends the flow with what it granted or why it failed, which the next ask of icebath answers
func (f *SignInFlow) end(grant *SignInGrant, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ended = true
	switch {
	case err != nil:
		f.failure = err
	case grant == nil:
		f.failure = errors.New("the sign-in granted nothing")
	default:
		f.granted = granting(grant)
	}
	select {
	case f.steps <- nil:
	default:
	}
}

// Longest one ask of icebath waits for the next step of a flow, after which it is answered that the flow waits and asked again
const flowWait = 25 * time.Second

// The next step of the flow: one it handed, what it granted, why it failed, or after a while that it still waits, with what it said
func (f *SignInFlow) next(ctx context.Context) (*protocolv1.SignInStep, error) {
	timer := time.NewTimer(flowWait)
	defer timer.Stop()
	var step *protocolv1.SignInStep
	select {
	case step = <-f.steps:
	case <-timer.C:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if step != nil {
		// icebath now holds a step that waits for its answer, which the next answer of icebath is
		f.awaiting = true
		return step, nil
	}
	if f.ended {
		if f.failure != nil {
			return nil, f.failure
		}
		return &protocolv1.SignInStep{Flow: f.id, Say: f.said, Link: f.link, Code: f.code, Granted: f.granted}, nil
	}
	out := &protocolv1.SignInStep{Flow: f.id, Say: f.said, Link: f.link, Code: f.code, Waits: true}
	f.said, f.link, f.code = nil, "", ""
	return out, nil
}

// A grant as the protocol carries it
func granting(grant *SignInGrant) *protocolv1.SignInGranted {
	out := &protocolv1.SignInGranted{ApiKey: grant.APIKey, Identity: grant.Identity, Kept: grant.Kept, Refused: grant.Refused}
	if !grant.Expires.IsZero() {
		out.Expires = grant.Expires.UnixMilli()
	}
	return out
}

// A held sign-in as the extension takes it
func holding(held *protocolv1.SignInHeld) SignInHeld {
	return SignInHeld{APIKey: held.GetApiKey(), Kept: held.GetKept(), Provider: held.GetProvider(), Settings: held.GetSettings()}
}

func (s SignInMethod) bind() (*binding, error) {
	name, err := named("sign-in method", "a name", strings.ToLower(s.Name))
	if err != nil {
		return nil, err
	}
	if s.Run == nil {
		return nil, fmt.Errorf("sign-in method %s has no run function", name)
	}
	if len(s.Providers) == 0 {
		return nil, fmt.Errorf("sign-in method %s names no kind of provider it signs in", name)
	}
	spec := &protocolv1.SignInMethod{Name: name, Title: s.Title, About: s.About, Providers: s.Providers, Renews: s.Renew != nil,
		Checks: s.Check != nil, SignsOut: s.SignOut != nil}
	var mu sync.Mutex
	made := 0
	flows := map[string]*SignInFlow{}
	flow := func(id string) (*SignInFlow, error) {
		mu.Lock()
		defer mu.Unlock()
		if found, ok := flows[id]; ok {
			return found, nil
		}
		return nil, wire.Unknown("no sign-in runs as %s", id)
	}
	forget := func(id string) {
		mu.Lock()
		defer mu.Unlock()
		if found, ok := flows[id]; ok {
			found.stop()
			delete(flows, id)
		}
	}
	// The next step of a flow, the flow let go of once it ended
	stepped := func(ctx context.Context, f *SignInFlow) (proto.Message, error) {
		step, err := f.next(ctx)
		if err != nil || step.GetGranted() != nil {
			forget(f.id)
		}
		return step, err
	}
	release := func() {
		mu.Lock()
		defer mu.Unlock()
		for id, found := range flows {
			found.stop()
			delete(flows, id)
		}
	}
	return &binding{noun: "sign-in method", key: name, spec: spec, release: release,
		serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
			switch asked := request.(type) {
			case *protocolv1.SignInStart:
				running, stop := context.WithCancel(context.Background())
				mu.Lock()
				made++
				f := &SignInFlow{Provider: asked.GetProvider(), Settings: asked.GetSettings(), Remote: asked.GetRemote(),
					id: "signin" + strconv.Itoa(made), steps: make(chan *protocolv1.SignInStep, 1),
					answers: make(chan *protocolv1.SignInAnswer, 1), stop: stop}
				flows[f.id] = f
				mu.Unlock()
				go func() {
					grant, err := s.Run(running, f)
					f.end(grant, err)
				}()
				return stepped(ctx, f)
			case *protocolv1.SignInAnswer:
				f, err := flow(asked.GetFlow())
				if err != nil {
					return nil, err
				}
				// An answer the flow waits for is taken; one icebath gives a flow that waits on nothing of it, as it asks it again, is not
				f.mu.Lock()
				awaiting := f.awaiting
				f.awaiting = false
				f.mu.Unlock()
				if awaiting {
					f.answers <- asked
				}
				return stepped(ctx, f)
			case *protocolv1.SignInCancel:
				forget(asked.GetFlow())
				return nil, nil
			case *protocolv1.SignInRenew:
				if s.Renew == nil {
					break
				}
				grant, err := s.Renew(ctx, holding(asked.GetHeld()))
				if err != nil {
					return nil, err
				}
				if grant == nil {
					return nil, errors.New("the renewal granted nothing")
				}
				return granting(grant), nil
			case *protocolv1.SignInCheck:
				if s.Check == nil {
					break
				}
				details, ended, err := s.Check(ctx, holding(asked.GetHeld()))
				if err != nil {
					return nil, err
				}
				out := &protocolv1.SignInChecked{Ended: ended}
				for _, detail := range details {
					out.Details = append(out.Details, &protocolv1.SignInDetail{Name: detail.Name, Value: detail.Value})
				}
				return out, nil
			case *protocolv1.SignInOut:
				if s.SignOut == nil {
					return nil, nil
				}
				return nil, s.SignOut(ctx, holding(asked.GetHeld()))
			}
			return nil, unserved("sign-in method", name, request)
		}}, nil
}

// What a password manager answers for a session that ended or never began, which locks it again until the person unlocks it
var ErrManagerLocked = errors.New("The password manager is locked.")

// One account a password manager holds: its id there, title, when it was made, the name it signs in with, every address saved on it, and
// whether it keeps an authenticator key
type Login struct {
	ID       string
	Title    string
	Created  string
	Username string
	URLs     []string
	OTP      bool
}

// Password manager the autofill vault reads website accounts from beside its own store, which a person turns on in the settings of the
// vault as one of icebath's own; the agent sees the handles of its accounts alone, never their passwords. It hands over every account of a
// person, so icebath takes it only from an extension the catalog lists as official or verified, whose manifest grants the kind logins:
//
//	grants:
//	  kinds: [logins]
//
// A whole extension, a manager of a command line tool of this computer that needs its master password:
//
//	func init() {
//		extensionsdk.Register(func(host extensionsdk.Host) error {
//			_, err := host.Register(extensionsdk.PasswordManager{
//				Name: "keeper", Title: "Keeper",
//				Unlock: func(ctx context.Context, master string) (string, error) { return keeperLogin(ctx, master) },
//				Logins: func(ctx context.Context, session string) ([]extensionsdk.Login, error) { return keeperList(ctx, session) },
//				Password: func(ctx context.Context, session, id string) (string, error) { return keeperPassword(ctx, session, id) },
//			})
//			return err
//		})
//	}
//
//	func main() { extensionsdk.Main() }
type PasswordManager struct {
	// Name of its settings and of the handles of its accounts, in lower case letters, digits and underscores, and what a person calls it
	Name  string
	Title string
	About string
	// Variables it needs set before it counts as installed
	Needs []string
	// Signs in with the master password, answering the session token later calls carry; nil for a manager that works with no unlock
	Unlock func(ctx context.Context, master string) (string, error)
	// Accounts with a site; ErrManagerLocked for a session that ended
	Logins func(ctx context.Context, session string) ([]Login, error)
	// Password of an account, and its current one time code, empty for one with none; nil Code for a manager without codes
	Password func(ctx context.Context, session, id string) (string, error)
	Code     func(ctx context.Context, session, id string) (string, error)
}

// A secret of an account as the protocol carries it, locked for a session that ended
func secretOf(value string, err error) (proto.Message, error) {
	if errors.Is(err, ErrManagerLocked) {
		return &protocolv1.LoginsSecret{Locked: true}, nil
	}
	if err != nil {
		return nil, err
	}
	return &protocolv1.LoginsSecret{Value: value, None: value == ""}, nil
}

func (p PasswordManager) bind() (*binding, error) {
	name, err := named("password manager", "a name", strings.ToLower(p.Name))
	if err != nil {
		return nil, err
	}
	if p.Logins == nil || p.Password == nil {
		return nil, fmt.Errorf("password manager %s needs Logins to list its accounts and Password to give their passwords", name)
	}
	spec := &protocolv1.PasswordManager{Name: name, Title: p.Title, About: p.About, Needs: variables(p.Needs), Unlocks: p.Unlock != nil}
	return &binding{noun: "password manager", key: name, spec: spec, serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
		switch asked := request.(type) {
		case *protocolv1.LoginsUnlock:
			if p.Unlock == nil {
				return &protocolv1.LoginsUnlocked{}, nil
			}
			session, err := p.Unlock(ctx, asked.GetMaster())
			return &protocolv1.LoginsUnlocked{Session: session}, err
		case *protocolv1.LoginsItems:
			logins, err := p.Logins(ctx, asked.GetSession())
			if errors.Is(err, ErrManagerLocked) {
				return &protocolv1.LoginsList{Locked: true}, nil
			}
			if err != nil {
				return nil, err
			}
			out := &protocolv1.LoginsList{}
			for _, login := range logins {
				out.Items = append(out.Items, &protocolv1.LoginsItem{Id: login.ID, Title: login.Title, Created: login.Created,
					Username: login.Username, Urls: login.URLs, Otp: login.OTP})
			}
			return out, nil
		case *protocolv1.LoginsPassword:
			return secretOf(p.Password(ctx, asked.GetSession(), asked.GetId()))
		case *protocolv1.LoginsCode:
			if p.Code == nil {
				return &protocolv1.LoginsSecret{None: true}, nil
			}
			return secretOf(p.Code(ctx, asked.GetSession(), asked.GetId()))
		}
		return nil, unserved("password manager", name, request)
	}}, nil
}
