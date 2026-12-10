package credentials

import "context"

// Detail is a non-secret status attribute for an account sign-in (such as region or identity).
type Detail struct {
	Name  string
	Value string
}

// Reporter provides extra status details for an account sign-in.
// Under Checking, implementations may contact the provider or mint tokens; otherwise they should remain read-only.
type Reporter interface {
	Report(ctx context.Context, account Account) ([]Detail, bool)
}

// Report returns extra sign-in details from the matching registrant Reporter.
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

// Checking marks ctx as an explicit user-triggered check that may make live provider requests.
func Checking(ctx context.Context) context.Context {
	return context.WithValue(ctx, checkingKey{}, true)
}

// Checks reports whether ctx is an explicit user-triggered check.
func Checks(ctx context.Context) bool {
	checking, _ := ctx.Value(checkingKey{}).(bool)
	return checking
}
