package icebath

import (
	"errors"
	"fmt"
	"io"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/protobuf/proto"

	configserver "github.com/nickheyer/icebath/v2/internal/config/server"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	mcpv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// TestTheDetailTypesAreTheServers verifies that every detail type the package names is the one the server attaches.
func TestTheDetailTypesAreTheServers(t *testing.T) {
	for ours, servers := range map[string]string{
		DetailConfigLocked:                      configserver.LockedRefusal,
		DetailConfigIgnored:                     configserver.IgnoredRefusal,
		DetailConfigMasked:                      configserver.MaskRefusal,
		DetailConfigPhantom:                     configserver.PhantomRefusal,
		DetailConfigUnreadable:                  configserver.UnreadableRefusal,
		DetailConfigProfileGone:                 configserver.GoneRefusal,
		DetailConfigCustom:                      configserver.CustomRefusal,
		DetailConfigConsent:                     configserver.ConsentRefusal,
		DetailAgentNeedsModel:                   agentconfig.NeedsModel,
		DetailAgentProviderNotConfigured:        agentconfig.ProviderNotConfigured,
		DetailAgentProviderCredentialsExhausted: agentconfig.ProviderCredentialsExhausted,
		DetailAgentProviderRateLimited:          agentconfig.ProviderRateLimited,
		DetailAgentProviderSignIn:               agentconfig.ProviderSignIn,
	} {
		if ours != servers {
			t.Errorf("detail type %q, the server attaches %q", ours, servers)
		}
	}
}

// TestARefusalIsReadWithEveryDetail verifies that RefusalOf reads the code, the sentence and every detail of a server's error as a
// client receives it, also wrapped or joined with another error, and that an error no server answered is no refusal.
func TestARefusalIsReadWithEveryDetail(t *testing.T) {
	packed := func(message proto.Message) *connect.ErrorDetail {
		detail, err := connectproto.NewErrorDetail(message)
		if err != nil {
			t.Fatal(err)
		}
		return detail
	}
	session := &sessionsv1.Refusal{Reason: "revision_conflict", Field: "revision", Detail: "the session moved on", SessionId: "s1"}
	imported := &sessionsv1.ImportErrors{Problems: []*sessionsv1.ImportProblem{{Index: 2, Error: "no messages", SessionId: "s2"}}}
	mcp := &mcpv1.Refusal{Reason: "unknown_target"}
	answered := connect.NewError(connect.CodeFailedPrecondition, "The session moved on, so nothing was changed.").
		WithDetail(packed(session)).WithDetail(packed(imported)).WithDetail(packed(mcp)).
		WithDetail(&connect.ErrorDetail{Type: DetailConfigLocked}).WithRemote()
	for name, err := range map[string]error{
		"answered": answered,
		"wrapped":  fmt.Errorf("saving: %w", answered),
		"joined":   errors.Join(io.ErrUnexpectedEOF, answered),
	} {
		refusal, ok := RefusalOf(err)
		switch {
		case !ok:
			t.Errorf("%s: RefusalOf() found no refusal", name)
		case refusal.Code != connect.CodeFailedPrecondition || refusal.Message != "The session moved on, so nothing was changed.":
			t.Errorf("%s: RefusalOf() = %v %q", name, refusal.Code, refusal.Message)
		case !proto.Equal(refusal.Session, session) || !proto.Equal(refusal.Import, imported) || !proto.Equal(refusal.MCP, mcp):
			t.Errorf("%s: RefusalOf() decoded %v, %v, %v", name, refusal.Session, refusal.Import, refusal.MCP)
		case !refusal.Marked(DetailConfigLocked) || !refusal.Marked("icebath.sessions.v1.Refusal") || refusal.Marked(DetailConfigConsent):
			t.Errorf("%s: RefusalOf() lists the detail types %q", name, refusal.Kinds)
		}
	}
	for _, err := range []error{nil, io.EOF, errors.New("The file already exists.")} {
		if refusal, ok := RefusalOf(err); ok || refusal != nil {
			t.Errorf("RefusalOf(%v) = %+v, want no refusal", err, refusal)
		}
	}
	if (*Refusal)(nil).Marked(DetailConfigLocked) {
		t.Error("a nil refusal is marked")
	}
}
