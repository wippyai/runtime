// SPDX-License-Identifier: MPL-2.0

package workflow

import (
	"testing"
	"time"

	bindings "go.temporal.io/sdk/internalbindings"
	"go.temporal.io/sdk/workflow"
)

type clockEnvironment struct {
	bindings.WorkflowEnvironment
	info workflow.Info
	now  time.Time
}

func (c *clockEnvironment) Now() time.Time               { return c.now }
func (c *clockEnvironment) WorkflowInfo() *workflow.Info { return &c.info }

func TestWorkflowTimeReferenceKeepsRunStart(t *testing.T) {
	start := time.Unix(123, 0)
	env := &clockEnvironment{info: workflow.Info{WorkflowStartTime: start}, now: start.Add(time.Second)}
	ref := &workflowTimeRef{env: env}
	for _, elapsed := range []time.Duration{time.Second, 3 * time.Second} {
		env.now = start.Add(elapsed)
		if got := ref.Now().Sub(ref.StartTime()); got != elapsed {
			t.Fatalf("got %v, want %v", got, elapsed)
		}
	}
}
