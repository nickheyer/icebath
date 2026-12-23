package server

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/skills/v1/skillsv1connect"
)

// TestEveryRPCThatWritesAManagedSettingIsGuardedLikeIt verifies that each procedure Manages points a frontend to for writing a skills
// setting needs the capability writing that setting through ConfigService.Set needs, while listing stays open.
func TestEveryRPCThatWritesAManagedSettingIsGuardedLikeIt(t *testing.T) {
	guards := (&service{}).Guards()
	for _, procedure := range []string{skillsv1connect.SkillsServiceToggleProcedure, skillsv1connect.SkillsServiceTrustProcedure} {
		if guards[procedure] != server.CanLower {
			t.Errorf("Guards()[%s] = %q, want %q", procedure, guards[procedure], server.CanLower)
		}
	}
	if capability, guarded := guards[skillsv1connect.SkillsServiceListProcedure]; guarded {
		t.Errorf("Guards()[%s] = %q, want it unguarded", skillsv1connect.SkillsServiceListProcedure, capability)
	}
}
