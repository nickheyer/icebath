package server

import "context"

// Granting returns ctx as s serves the request of a connection a redeemed ticket of grant authenticated, so a test outside this package
// can hold a handler's caller to a grant no ticket this test process mints can have, such as an unproven one.
func Granting(ctx context.Context, s *Server, grant Grant) context.Context {
	return context.WithValue(context.WithValue(ctx, sharingKey{}, s), grantKey{}, grant)
}
