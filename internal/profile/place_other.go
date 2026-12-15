//go:build !windows

package profile

import "context"

// rejoin is a no-op outside Windows because only Windows directory junctions store absolute target paths.
func (p *Profiles) rejoin(context.Context) {}
