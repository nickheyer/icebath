package cli

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/cli"
	profilev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1/profilev1connect"
)

type stubProfileService struct {
	profilev1connect.ProfileServiceClient
	aliasCalls []*profilev1.AliasRequest
	aliasResp  *profilev1.AliasResponse
	aliasErr   error
	planResp   *profilev1.PlanResponse
	installReq *profilev1.InstallRequest
	installRes *profilev1.InstallResponse
}

func (s *stubProfileService) Alias(_ context.Context, req *profilev1.AliasRequest) (*profilev1.AliasResponse, error) {
	s.aliasCalls = append(s.aliasCalls, req)
	if s.aliasErr != nil {
		return nil, s.aliasErr
	}
	return s.aliasResp, nil
}

func (s *stubProfileService) Plan(context.Context, *profilev1.PlanRequest) (*profilev1.PlanResponse, error) {
	return s.planResp, nil
}

func (s *stubProfileService) Install(_ context.Context, req *profilev1.InstallRequest) (*profilev1.InstallResponse, error) {
	s.installReq = req
	return s.installRes, nil
}

func TestAliasCommandPrintsServerResponseAndExitsOnRefusal(t *testing.T) {
	svc := &stubProfileService{
		aliasResp: &profilev1.AliasResponse{Alias: "work", Path: "/srv/bin/work", OnPath: true},
	}
	set := &commandSet{service: svc}
	var out bytes.Buffer
	cmd := set.alias()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"work"})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("alias work failed: %v", err)
	}
	if !strings.Contains(out.String(), "/srv/bin/work") {
		t.Fatalf("alias output = %q, want server path", out.String())
	}
	if len(svc.aliasCalls) != 1 || svc.aliasCalls[0].GetName() != "work" || svc.aliasCalls[0].GetAlias() != "" || svc.aliasCalls[0].GetRemove() {
		t.Fatalf("alias call = %+v", svc.aliasCalls)
	}

	// Custom name flag --name forwards Alias.
	svc.aliasCalls = nil
	svc.aliasResp = &profilev1.AliasResponse{Alias: "w2", Path: "/srv/bin/w2", OnPath: true}
	out.Reset()
	cmd = set.alias()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"work", "--name", "w2"})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("alias --name failed: %v", err)
	}
	if len(svc.aliasCalls) != 1 || svc.aliasCalls[0].GetName() != "work" || svc.aliasCalls[0].GetAlias() != "w2" {
		t.Fatalf("alias --name call = %+v", svc.aliasCalls)
	}

	// --remove removes via server and prints Removed line.
	svc.aliasCalls = nil
	svc.aliasResp = &profilev1.AliasResponse{Alias: "work", Removed: true}
	out.Reset()
	cmd = set.alias()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"work", "--remove"})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("alias --remove failed: %v", err)
	}
	if !strings.Contains(out.String(), "Removed alias work") {
		t.Fatalf("alias --remove output = %q", out.String())
	}
	if len(svc.aliasCalls) != 1 || !svc.aliasCalls[0].GetRemove() {
		t.Fatalf("alias --remove call = %+v", svc.aliasCalls)
	}

	// Server refusal prints the refusal and returns exit code 1.
	svc.aliasCalls = nil
	svc.aliasErr = connect.NewError(connect.CodeInvalidArgument, "Command work already exists.")
	out.Reset()
	cmd = set.alias()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"work"})
	err := cmd.ExecuteContext(t.Context())
	if !errors.Is(err, cli.Exit(1)) {
		t.Fatalf("refused alias error = %v, want cli.Exit(1)", err)
	}
	if !strings.Contains(out.String(), "Command work already exists.") {
		t.Fatalf("refused alias output = %q", out.String())
	}
}

func TestInstallWithCustomNameRequestsThatAlias(t *testing.T) {
	plan := &profilev1.Plan{
		Target:   "/srv/profiles/other",
		Manifest: &profilev1.Manifest{Name: "research", Version: "1.0.0"},
	}
	svc := &stubProfileService{
		planResp:   &profilev1.PlanResponse{Plan: plan},
		installRes: &profilev1.InstallResponse{Plan: plan},
		aliasResp:  &profilev1.AliasResponse{Alias: "other", Path: "/srv/bin/other", OnPath: true},
	}
	set := &commandSet{service: svc}
	var out bytes.Buffer
	cmd := set.install()
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"./dist", "--name", "other", "--alias", "--yes"})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("install failed: %v", err)
	}
	if len(svc.aliasCalls) != 1 || svc.aliasCalls[0].GetName() != "other" {
		t.Fatalf("install alias calls = %+v, want [Name: other]", svc.aliasCalls)
	}
}
