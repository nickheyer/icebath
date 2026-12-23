package client

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/server"
	serverserver "github.com/lotekrelay/icebath/v2/internal/server/server"
	serverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

// offering is a registrant that offers every request kind a window can be sent, as the services that send them do.
type offering struct{}

func (offering) Mount(*connect.Server) {}

func (offering) Offers() server.Offers {
	return server.Offers{Requests: []string{server.RequestApproval, server.RequestBrowserCode, server.RequestClarify, server.RequestDoctor,
		server.RequestSecret, server.RequestStatus, server.RequestSudo}}
}

// helloServer returns an in-process server with the ServerService mounted that offers every request kind.
func helloServer(t *testing.T) *server.Server {
	t.Helper()
	_, srv := testServer(t, offering{})
	serverserver.Register(srv)
	return srv
}

// declared says hello from a new window of srv with info and returns the window's ID and the server's answer.
func declared(t *testing.T, srv *server.Server, info Info) (string, *serverv1.HelloResponse) {
	t.Helper()
	id := NewIdentity("default")
	said, err := Hello(t.Context(), InProcess(srv.Services, id), info, nil)
	if err != nil {
		t.Fatalf("Hello(%+v) failed: %v", info, err)
	}
	return id.ID(), said
}

func TestAWindowWithANameTheServerRefusesStillAnswers(t *testing.T) {
	srv := helloServer(t)
	id, said := declared(t, srv, Info{
		Name:            "My App",
		HandledRequests: []string{server.RequestApproval, server.RequestDoctor},
		ClientFeatures:  []string{"rich_cards"},
		Answers:         true,
	})

	if !srv.Windows.Answers(id) {
		t.Fatalf("Server.Windows.Answers(%q) = false, want true", id)
	}
	label, ok := srv.Windows.Label(id)
	if !ok || label.Name != "my-app" {
		t.Fatalf("Server.Windows.Label(%q) = (%+v, %v), want Name \"my-app\"", id, label, ok)
	}
	if negotiated := said.GetDeclared().GetNegotiatedRequests(); !slices.Contains(negotiated, server.RequestDoctor) {
		t.Fatalf("Hello() NegotiatedRequests = %v, want %q included", negotiated, server.RequestDoctor)
	}
	if got := srv.Windows.ClientFeatures(id); !slices.Equal(got, []string{"rich_cards"}) {
		t.Fatalf("ClientFeatures = %v, want [rich_cards]", got)
	}
}

func TestClientLabelFitsWhatTheServerTakes(t *testing.T) {
	defaultVersion := cmp.Or(install.Running().Version, "unknown")
	cases := []struct {
		name        string
		info        Info
		wantName    string
		wantKind    string
		wantVersion string
	}{
		{
			name:        "empty label leaves kind empty",
			info:        Info{},
			wantName:    "icebath",
			wantKind:    "",
			wantVersion: defaultVersion,
		},
		{
			name:        "the client's kind is kept",
			info:        Info{Name: "icebath", Kind: "tui"},
			wantName:    "icebath",
			wantKind:    "tui",
			wantVersion: defaultVersion,
		},
		{
			name:        "mixed case name and version",
			info:        Info{Name: "MyIDE", Version: "1.2.3"},
			wantName:    "myide",
			wantKind:    "",
			wantVersion: "1.2.3",
		},
		{
			name:        "spaces replaced with hyphen",
			info:        Info{Name: "my app"},
			wantName:    "my-app",
			wantKind:    "",
			wantVersion: defaultVersion,
		},
		{
			name:        "only dashes falls back to client",
			info:        Info{Name: "--"},
			wantName:    "client",
			wantKind:    "",
			wantVersion: defaultVersion,
		},
		{
			name:        "overlong kind cleared",
			info:        Info{Kind: strings.Repeat("k", 33)},
			wantName:    "icebath",
			wantKind:    "",
			wantVersion: defaultVersion,
		},
		{
			name:        "a label with an unknown kind keeps it",
			info:        Info{Kind: "watch"},
			wantName:    "icebath",
			wantKind:    "watch",
			wantVersion: defaultVersion,
		},
		{
			name:        "spaces stripped from version",
			info:        Info{Version: "1 2"},
			wantName:    "icebath",
			wantKind:    "",
			wantVersion: "12",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := clientLabel(tc.info)
			if got.GetName() != tc.wantName || got.GetKind() != tc.wantKind || got.GetVersion() != tc.wantVersion {
				t.Fatalf("clientLabel(%+v) = (%q, %q, %q), want (%q, %q, %q)", tc.info, got.GetName(), got.GetKind(), got.GetVersion(),
					tc.wantName, tc.wantKind, tc.wantVersion)
			}
			sc := server.Client{Name: got.GetName(), Kind: got.GetKind(), Version: got.GetVersion()}
			if problem := server.ClientProblem(sc); problem != "" {
				t.Fatalf("ClientProblem(%+v) = %q, want empty", sc, problem)
			}
		})
	}
}

type refusingLabelServer struct {
	serverv1connect.UnimplementedServerServiceHandler
	mu    sync.Mutex
	calls []*serverv1.DeclareRequest
}

func (s *refusingLabelServer) Hello(_ context.Context, req *serverv1.HelloRequest) (*serverv1.HelloResponse, error) {
	s.mu.Lock()
	s.calls = append(s.calls, req.GetDeclare())
	s.mu.Unlock()
	if req.GetDeclare().GetClient() != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "client label refused")
	}
	return &serverv1.HelloResponse{
		Declared: &serverv1.DeclareResponse{
			Features:           []string{"x"},
			Requests:           []string{server.RequestApproval, server.RequestDoctor},
			NegotiatedRequests: []string{server.RequestApproval},
		},
	}, nil
}

func TestHelloDeclaresWithoutALabelWhenTheServerRefusesIt(t *testing.T) {
	handler := &refusingLabelServer{}
	services := connect.NewServer()
	serverv1connect.RegisterServerServiceHandler(services, handler)
	mux := http.NewServeMux()
	connecthttp.Mount(mux, services)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	conn := connect.NewClient(connecthttp.NewTransport(srv.Client(), srv.URL))
	got, err := Hello(t.Context(), conn, Info{
		Name:            "my-app",
		HandledRequests: []string{server.RequestApproval, server.RequestClarify},
		ClientFeatures:  []string{"rich_diff"},
		Answers:         true,
	}, nil)
	if err != nil {
		t.Fatalf("Hello() failed: %v", err)
	}

	if features := got.GetDeclared().GetFeatures(); !slices.Equal(features, []string{"x"}) {
		t.Fatalf("Hello() Features = %v, want [x]", features)
	}
	if negotiated := got.GetDeclared().GetNegotiatedRequests(); !slices.Equal(negotiated, []string{server.RequestApproval}) {
		t.Fatalf("Hello() NegotiatedRequests = %v, want [approval]", negotiated)
	}
	handler.mu.Lock()
	defer handler.mu.Unlock()
	if len(handler.calls) != 2 {
		t.Fatalf("Hello received %d calls, want 2", len(handler.calls))
	}
	if handler.calls[0].GetClient() == nil {
		t.Fatal("first Hello call had nil Client")
	}
	if handler.calls[1].GetClient() != nil {
		t.Fatalf("second Hello call still carried Client %+v, want nil", handler.calls[1].GetClient())
	}
	if !handler.calls[1].GetServerRequests() {
		t.Fatal("second Hello call did not set server_requests=true")
	}
	if !slices.Equal(handler.calls[1].GetHandledRequests(), []string{server.RequestApproval, server.RequestClarify}) {
		t.Fatalf("second Hello call HandledRequests = %v, want [approval clarify]", handler.calls[1].GetHandledRequests())
	}
	if !slices.Equal(handler.calls[1].GetClientFeatures(), []string{"rich_diff"}) {
		t.Fatalf("second Hello call ClientFeatures = %v, want [rich_diff]", handler.calls[1].GetClientFeatures())
	}
}

// TestHelloDeclaresTheKindItIsGiven verifies that a window declares the kind its client gives, whether or not it answers server
// requests, and no kind when its client gives none.
func TestHelloDeclaresTheKindItIsGiven(t *testing.T) {
	srv := helloServer(t)

	quiet, _ := declared(t, srv, Info{Name: "icebath", Kind: "tui"})
	if label, ok := srv.Windows.Label(quiet); !ok || label.Kind != "tui" {
		t.Fatalf("declaration of a window that answers nothing = (%+v, %v), want Kind \"tui\"", label, ok)
	}

	answering, _ := declared(t, srv, Info{Name: "icebath", Kind: "tui", Answers: true})
	if label, ok := srv.Windows.Label(answering); !ok || label.Kind != "tui" {
		t.Fatalf("declaration of a window that answers = (%+v, %v), want Kind \"tui\"", label, ok)
	}

	plain, _ := declared(t, srv, Info{Name: "custom-ui", Answers: true})
	if label, ok := srv.Windows.Label(plain); !ok || label.Kind != "" {
		t.Fatalf("declaration of a window with no kind = (%+v, %v), want empty Kind", label, ok)
	}
}

// TestAMalformedCapabilityCostsOnlyItself verifies that a client capability the server does not take is left out of the window's
// declaration, so the window keeps every prompt and approval it declared correctly, and that a window that answers nothing declares no
// request kinds and still declares its client features.
func TestAMalformedCapabilityCostsOnlyItself(t *testing.T) {
	srv := helloServer(t)
	windows := srv.Windows

	t.Run("malformed entries are left out and the rest declared", func(t *testing.T) {
		many := make([]string, server.CapabilitiesMost+3)
		for i := range many {
			many[i] = fmt.Sprintf("feature.n%02d", i)
		}
		id, said := declared(t, srv, Info{Name: "custom-ui", Answers: true,
			HandledRequests: []string{" Approval ", "not a kind!", server.RequestClarify, "approval"},
			ClientFeatures:  append([]string{"Action.Redraw", "bad space", "action:copy"}, many...)})
		if !windows.Answers(id) || !windows.AnswersKind(id, server.RequestApproval) || !windows.AnswersKind(id, server.RequestClarify) {
			t.Fatalf("window with a malformed handled request handles %v, want approval and clarify", windows.HandledRequests(id))
		}
		if windows.AnswersKind(id, server.RequestSudo) || windows.AnswersKind(id, server.RequestSecret) {
			t.Fatalf("window that named its kinds handles %v, want only approval and clarify", windows.HandledRequests(id))
		}
		if negotiated := said.GetDeclared().GetNegotiatedRequests(); !slices.Contains(negotiated, server.RequestApproval) {
			t.Fatalf("Hello() NegotiatedRequests = %v, want approval", negotiated)
		}
		features := windows.ClientFeatures(id)
		if len(features) != server.CapabilitiesMost || !windows.HasFeature(id, "action.redraw") {
			t.Fatalf("window declared %d client features (%v), want %d with action.redraw", len(features), features, server.CapabilitiesMost)
		}
	})

	t.Run("a list of malformed kinds handles none", func(t *testing.T) {
		// A window that names only kinds the server does not take handles none, rather than every core kind.
		id, _ := declared(t, srv, Info{Name: "custom-ui", Answers: true, HandledRequests: []string{"not a kind!", " "}})
		if !windows.DeclaredRequests(id) || windows.Answers(id) {
			t.Fatalf("window that named only malformed kinds handles %v, want none", windows.HandledRequests(id))
		}
	})

	t.Run("doctor and status survive a full list", func(t *testing.T) {
		// The kinds the client answers with its own checks and report sections go first, so a list cut to the most the server takes
		// still holds them.
		full := make([]string, server.CapabilitiesMost)
		for i := range full {
			full[i] = fmt.Sprintf("kind.n%02d", i)
		}
		id, _ := declared(t, srv, Info{Name: "custom-ui", Answers: true,
			HandledRequests: append(full, server.RequestStatus, server.RequestDoctor)})
		if !windows.AnswersKind(id, server.RequestDoctor) || !windows.AnswersKind(id, server.RequestStatus) {
			t.Fatalf("window that answers doctor and status handles %d kinds without them", len(windows.HandledRequests(id)))
		}
	})

	t.Run("a window that answers nothing declares no requests and its features", func(t *testing.T) {
		// A window that does not answer server requests declares none of the requests it was given, and still declares what the client
		// does itself.
		id, _ := declared(t, srv, Info{Name: "icebath", Kind: "tui", HandledRequests: []string{server.RequestApproval},
			ClientFeatures: []string{"action.redraw", "action.open"}})
		if features := windows.ClientFeatures(id); !slices.Equal(features, []string{"action.open", "action.redraw"}) ||
			windows.DeclaredRequests(id) {
			t.Fatalf("window declared client features %v and requests %v, want action.open and action.redraw and no requests", features,
				windows.HandledRequests(id))
		}
	})
}
