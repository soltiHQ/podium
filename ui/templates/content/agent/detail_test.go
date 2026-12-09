package agent

import (
	"bytes"
	"context"
	"strings"
	"testing"

	restv1 "github.com/soltiHQ/control-plane/api/rest/v1"
	"github.com/soltiHQ/control-plane/internal/uikit/policy"
)

// The agent card says whether the agent applied the current revision of its
// desired state, with the revision it is at and the one it applied.
func TestDetailShowsWhetherTheAgentIsInSync(t *testing.T) {
	for _, tc := range []struct {
		name  string
		agent restv1.Agent
		want  []string
	}{
		{"in sync", restv1.Agent{ID: "agent-1", Status: "active", Revision: 7, AppliedRevision: 7, InSync: true}, []string{"Desired state", "In sync", "revision 7 · applied 7"}},
		{"behind", restv1.Agent{ID: "agent-1", Status: "active", Revision: 9, AppliedRevision: 7}, []string{"Desired state", "Out of sync", "revision 9 · applied 7"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := Detail(tc.agent, policy.AgentDetail{}).Render(context.Background(), &buf); err != nil {
				t.Fatal(err)
			}
			for _, want := range tc.want {
				if !strings.Contains(buf.String(), want) {
					t.Errorf("the agent card lacks %q", want)
				}
			}
		})
	}
}
