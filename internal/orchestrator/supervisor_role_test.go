package orchestrator

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/otwarteklatki/swarm-cannon/internal/agents"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge"
	"github.com/otwarteklatki/swarm-cannon/internal/cartridge/mock"
	"github.com/otwarteklatki/swarm-cannon/internal/domain"
	"github.com/otwarteklatki/swarm-cannon/internal/events"
)

// roles.<role>.model and research are stamped on every firing in one place,
// so the product owner gets its model whether the planner or the feedback
// loop's arbitration fires it, and only the planning product owner may use
// the web.
func TestSupervisorStampsTheRoleModelAndThePlannersWebAccess(t *testing.T) {
	f := supSetup(t, map[string]*mock.Scenario{supAlpha: supApproval("alpha")})
	s := f.supervisor(t, func(o *SupervisorOptions) {
		o.RoleModels = map[domain.Role]string{domain.RolePO: "claude-opus-5-5"}
		o.Research = true
	})
	stamp := func(role domain.Role, task events.Task) cartridge.RunSpec {
		run := agents.AgentRun{Spec: cartridge.RunSpec{Model: "sonnet"}}
		agent := domain.Agent{ID: "a", Role: role}
		s.stamp(&run, AgentFiring{Agent: agent, Task: task}, agent, supPrep{}, f.Run)
		return run.Spec
	}

	plan := stamp(domain.RolePO, events.TaskPlan)
	assert.Equal(t, "claude-opus-5-5", plan.Model)
	assert.True(t, plan.Web, "the planning product owner researches")

	arbitrate := stamp(domain.RolePO, events.TaskArbitrate)
	assert.Equal(t, "claude-opus-5-5", arbitrate.Model, "every product owner firing uses the role's model")
	assert.False(t, arbitrate.Web, "only planning is given the web")

	review := stamp(domain.RoleTester, events.TaskReview)
	assert.Equal(t, "sonnet", review.Model, "a role with no override keeps its builder's model")
	assert.False(t, review.Web)

	off := f.supervisor(t, nil)
	run := agents.AgentRun{Spec: cartridge.RunSpec{Model: "sonnet"}}
	agent := domain.Agent{ID: "b", Role: domain.RolePO}
	off.stamp(&run, AgentFiring{Agent: agent, Task: events.TaskPlan}, agent, supPrep{}, f.Run)
	assert.Equal(t, "sonnet", run.Spec.Model)
	assert.False(t, run.Spec.Web, "research off gives nobody the web")
}

// A role routed to another cartridge (roles.<role>.cartridge) must not be
// fired with the active cartridge's model, which the builders stamp on every
// firing: Cursor cannot run Claude's "sonnet". Without a role model the
// model is cleared so the adapter falls back to its own configured one; a
// role model still wins, and the active cartridge keeps its model.
func TestSupervisorDropsTheActiveModelOnAnotherCartridge(t *testing.T) {
	f := supSetup(t, map[string]*mock.Scenario{supAlpha: supApproval("alpha")})
	s := f.supervisor(t, func(o *SupervisorOptions) {
		o.ActiveCartridge = "claude"
		o.RoleModels = map[domain.Role]string{domain.RolePO: "claude-opus-5-5"}
	})
	claude, err := mock.NewAdapter("claude", mock.NewScenario("claude"))
	assert.NoError(t, err)
	cursor, err := mock.NewAdapter("cursor", mock.NewScenario("cursor"))
	assert.NoError(t, err)
	stamp := func(role domain.Role, c cartridge.Cartridge) string {
		run := agents.AgentRun{Spec: cartridge.RunSpec{Model: "sonnet"}}
		agent := domain.Agent{ID: "a", Role: role}
		s.stamp(&run, AgentFiring{Agent: agent, Task: events.TaskImplement}, agent, supPrep{cartridge: c}, f.Run)
		return run.Spec.Model
	}

	assert.Equal(t, "", stamp(domain.RoleEngineer, cursor), "the cursor engineer uses [cartridges.cursor] model")
	assert.Equal(t, "", stamp(domain.RoleTester, cursor))
	assert.Equal(t, "sonnet", stamp(domain.RoleEngineer, claude), "the active cartridge keeps its model")
	assert.Equal(t, "claude-opus-5-5", stamp(domain.RolePO, claude))
	assert.Equal(t, "claude-opus-5-5", stamp(domain.RolePO, cursor), "a role model wins on any cartridge")
}
