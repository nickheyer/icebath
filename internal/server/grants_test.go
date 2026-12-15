package server

import (
	"context"
	"testing"
)

func TestHereAndLocalGrants(t *testing.T) {
	withGrant := func(g Grant) context.Context {
		return context.WithValue(context.Background(), grantKey{}, g)
	}

	cases := []struct {
		name      string
		ctx       context.Context
		wantLocal bool
		wantHere  bool
	}{
		{
			name:      "in-process request",
			ctx:       context.WithValue(context.Background(), ownKey{}, true),
			wantLocal: true,
			wantHere:  true,
		},
		{
			name: "interactive host-scope uid ticket",
			ctx: withGrant(Grant{
				Subject: "uid:1000",
				Purpose: PurposeInteractive,
				Scope:   ScopeHost,
			}),
			wantLocal: true,
			wantHere:  true,
		},
		{
			name: "interactive profile-scope uid ticket",
			ctx: withGrant(Grant{
				Subject: "uid:1000",
				Purpose: PurposeInteractive,
				Scope:   ScopeProfile,
				Profile: "helper",
			}),
			wantLocal: true,
			wantHere:  false,
		},
		{
			name: "native_http purpose host ticket",
			ctx: withGrant(Grant{
				Subject: "uid:1000",
				Purpose: PurposeNativeHTTP,
				Scope:   ScopeHost,
			}),
			wantLocal: true,
			wantHere:  false,
		},
		{
			name: "web login subject ticket",
			ctx: withGrant(Grant{
				Subject: LoginSubjectPrefix + `["github","https://github.com","alice"]`,
				Purpose: PurposeInteractive,
				Scope:   ScopeHost,
			}),
			wantLocal: false,
			wantHere:  false,
		},
		{
			name: "agent process ticket",
			ctx: withGrant(Grant{
				Subject: "uid:1000",
				Purpose: PurposeInteractive,
				Scope:   ScopeHost,
				Agent:   true,
			}),
			wantLocal: false,
			wantHere:  false,
		},
		{
			name:      "server-password request with no grant",
			ctx:       context.Background(),
			wantLocal: false,
			wantHere:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Local(tc.ctx); got != tc.wantLocal {
				t.Errorf("Local() = %v, want %v", got, tc.wantLocal)
			}
			if got := Here(tc.ctx); got != tc.wantHere {
				t.Errorf("Here() = %v, want %v", got, tc.wantHere)
			}
		})
	}
}

func TestScopedGrants(t *testing.T) {
	if reaches, scoped := Scoped(context.Background()); scoped || reaches != nil {
		t.Fatalf("Scoped(no grant) = (%v, %v), want (nil, false)", reaches != nil, scoped)
	}

	hostCtx := context.WithValue(context.Background(), grantKey{}, Grant{
		Subject: "uid:1000",
		Purpose: PurposeInteractive,
		Scope:   ScopeHost,
	})
	if reaches, scoped := Scoped(hostCtx); scoped || reaches != nil {
		t.Fatalf("Scoped(host grant) = (%v, %v), want (nil, false)", reaches != nil, scoped)
	}

	profileCtx := context.WithValue(context.Background(), grantKey{}, Grant{
		Subject: "uid:1000",
		Purpose: PurposeInteractive,
		Scope:   ScopeProfile,
		Profile: "helper",
	})
	reaches, scoped := Scoped(profileCtx)
	if !scoped || reaches == nil {
		t.Fatalf("Scoped(profile grant) = (%v, %v), want (non-nil, true)", reaches != nil, scoped)
	}
	if !reaches("helper") {
		t.Error("reaches(\"helper\") = false, want true")
	}
	if reaches("other") {
		t.Error("reaches(\"other\") = true, want false")
	}
}
