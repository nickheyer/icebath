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

	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// SignInMethod registers an interactive authentication flow for provider accounts in /providers.
// Grants returned by Run and Renew are stored securely by icebath and passed back via SignInHeld.
// Requires the signin kind grant:
//
//	grants:
//	  kinds: [signin]
//	  net: [login.mycompany.example]
//
// Example device-code sign-in extension:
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
	Name      string
	Title     string
	About     string
	Providers []string
	Run       func(ctx context.Context, flow *SignInFlow) (*SignInGrant, error)
	// Renew refreshes an expiring grant. Returning Refused prompts the user to sign in again.
	Renew   func(ctx context.Context, held SignInHeld) (*SignInGrant, error)
	Check   func(ctx context.Context, held SignInHeld) ([]SignInDetail, string, error)
	SignOut func(ctx context.Context, held SignInHeld) error
}

// SignInGrant contains credentials and metadata produced by SignInMethod.Run or Renew.
type SignInGrant struct {
	APIKey   string
	Identity string
	Expires  time.Time
	Kept     map[string]string
	Refused  string
}

// SignInHeld contains stored credential state passed back into Renew, Check, and SignOut.
type SignInHeld struct {
	APIKey   string
	Kept     map[string]string
	Provider string
	Settings map[string]string
}

// SignInDetail represents a key/value status detail returned by SignInMethod.Check.
type SignInDetail struct {
	Name, Value string
}

// SignInFlow coordinates user prompts and browser callbacks during SignInMethod.Run.
type SignInFlow struct {
	Provider string
	Settings map[string]string
	// Remote is true when the client is not on the local host and cannot reach a local loopback redirect.
	Remote   bool
	id       string
	steps    chan *protocolv1.SignInStep
	answers  chan *protocolv1.SignInAnswer
	stop     context.CancelFunc
	mu       sync.Mutex
	said     []string
	link     string
	code     string
	awaiting bool
	ended    bool
	granted  *protocolv1.SignInGranted
	failure  error
}

// Say queues status lines to display to the user on the next flow step.
func (f *SignInFlow) Say(lines ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.said = append(f.said, lines...)
}

// Show sets the login URL and optional device code to display on the next flow step.
func (f *SignInFlow) Show(link, code string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.link, f.code = link, code
}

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

// Ask prompts the user for input (masked when secret is true) and returns their response.
func (f *SignInFlow) Ask(ctx context.Context, question string, secret bool) (string, error) {
	answer, err := f.step(ctx, &protocolv1.SignInStep{Ask: question, Secret: secret})
	return answer.GetText(), err
}

// Browser starts a local loopback callback listener (for example http://127.0.0.1:0/callback)
// validating the given OAuth state, and returns the bound redirect URL.
func (f *SignInFlow) Browser(ctx context.Context, listen, state string) (string, error) {
	answer, err := f.step(ctx, &protocolv1.SignInStep{Listen: listen, State: state})
	return answer.GetListening(), err
}

// Code waits for the browser redirect to the listener started by Browser and returns the authorization code.
// Call Show with the authorization URL before calling Code.
func (f *SignInFlow) Code(ctx context.Context) (string, error) {
	answer, err := f.step(ctx, &protocolv1.SignInStep{Waits: true})
	return answer.GetCode(), err
}

func (f *SignInFlow) end(grant *SignInGrant, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ended = true
	switch {
	case err != nil:
		f.failure = err
	case grant == nil:
		f.failure = errors.New("sign-in returned a nil grant")
	default:
		f.granted = granting(grant)
	}
	select {
	case f.steps <- nil:
	default:
	}
}

const flowWait = 25 * time.Second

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

func granting(grant *SignInGrant) *protocolv1.SignInGranted {
	out := &protocolv1.SignInGranted{ApiKey: grant.APIKey, Identity: grant.Identity, Kept: grant.Kept, Refused: grant.Refused}
	if !grant.Expires.IsZero() {
		out.Expires = grant.Expires.UnixMilli()
	}
	return out
}

func holding(held *protocolv1.SignInHeld) SignInHeld {
	return SignInHeld{APIKey: held.GetApiKey(), Kept: held.GetKept(), Provider: held.GetProvider(), Settings: held.GetSettings()}
}

func (s SignInMethod) bind() (*binding, error) {
	name, err := named("sign-in method", "a name", strings.ToLower(s.Name))
	if err != nil {
		return nil, err
	}
	if s.Run == nil {
		return nil, fmt.Errorf("sign-in method %s is missing a Run function", name)
	}
	if len(s.Providers) == 0 {
		return nil, fmt.Errorf("sign-in method %s requires at least one provider kind", name)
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
		return nil, wire.Unknown("sign-in flow %s is not active", id)
	}
	forget := func(id string) {
		mu.Lock()
		defer mu.Unlock()
		if found, ok := flows[id]; ok {
			found.stop()
			delete(flows, id)
		}
	}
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
				// Ignore poll responses arriving when the flow is not awaiting input.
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
					return nil, errors.New("sign-in renewal returned a nil grant")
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

// ErrManagerLocked indicates the password manager session is locked or expired.
var ErrManagerLocked = errors.New("The password manager is locked.")

// Login describes a website credential entry returned by PasswordManager.Logins.
type Login struct {
	ID       string
	Title    string
	Created  string
	Username string
	URLs     []string
	OTP      bool
}

// PasswordManager integrates an external password manager into the autofill vault.
// Requires official or verified catalog status and the logins kind grant:
//
//	grants:
//	  kinds: [logins]
//
// Example password manager extension:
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
	Name     string
	Title    string
	About    string
	Needs    []string
	Unlock   func(ctx context.Context, master string) (string, error)
	Logins   func(ctx context.Context, session string) ([]Login, error)
	Password func(ctx context.Context, session, id string) (string, error)
	Code     func(ctx context.Context, session, id string) (string, error)
	// FillBegin opens the manager's fill window for one fill (a lock, a frozen listing, or a manager session), so the items, passwords,
	// and codes icebath reads until FillEnd come from one snapshot. It returns a window handle, or ErrManagerLocked. FillEnd closes it.
	// Both are set together or not at all.
	FillBegin func(ctx context.Context, session string) (string, error)
	FillEnd   func(ctx context.Context, window string) error
}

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
		return nil, fmt.Errorf("password manager %s requires both Logins and Password functions", name)
	}
	if (p.FillBegin == nil) != (p.FillEnd == nil) {
		return nil, fmt.Errorf("password manager %s must set both FillBegin and FillEnd, or neither", name)
	}
	spec := &protocolv1.PasswordManager{Name: name, Title: p.Title, About: p.About, Needs: variables(p.Needs), Unlocks: p.Unlock != nil,
		Fills: p.FillBegin != nil}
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
		case *protocolv1.LoginsFillBegin:
			if p.FillBegin == nil {
				return &protocolv1.LoginsFillBegun{}, nil
			}
			window, err := p.FillBegin(ctx, asked.GetSession())
			if errors.Is(err, ErrManagerLocked) {
				return &protocolv1.LoginsFillBegun{Locked: true}, nil
			}
			return &protocolv1.LoginsFillBegun{Window: window}, err
		case *protocolv1.LoginsFillEnd:
			if p.FillEnd == nil {
				return &protocolv1.LoginsFillEnded{}, nil
			}
			return &protocolv1.LoginsFillEnded{}, p.FillEnd(ctx, asked.GetWindow())
		}
		return nil, unserved("password manager", name, request)
	}}, nil
}
