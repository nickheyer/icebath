package credentials

import "context"

// One thing a status says of a sign-in, such as its region or who it signs in as
type Detail struct {
	Name  string
	Value string
}

// Registrant that says more of an account's sign-in than its credential does, such as the identity and region AWS signs as. A look says
// only what is kept or on this computer; under Checking it may ask the provider or mint a token, as a check the person asked for does.
// False for an account it doesn't keep
type Reporter interface {
	Report(ctx context.Context, account Account) ([]Detail, bool)
}

// What the account's registrant says of its sign-in beyond its credential
func (r *Registry) Report(ctx context.Context, account Account) ([]Detail, bool) {
	for _, registrant := range r.root().registrants {
		if reporter, ok := registrant.(Reporter); ok {
			if details, ok := reporter.Report(ctx, account); ok {
				return details, true
			}
		}
	}
	return nil, false
}

type checkingKey struct{}

// Context of a check of a sign-in the person asked for, under which a report may ask the provider who the sign-in is and whether it gives a
// token, which a look at a provider never does
func Checking(ctx context.Context) context.Context {
	return context.WithValue(ctx, checkingKey{}, true)
}

// Whether the report is of a check the person asked for, rather than a look
func Checks(ctx context.Context) bool {
	checking, _ := ctx.Value(checkingKey{}).(bool)
	return checking
}
