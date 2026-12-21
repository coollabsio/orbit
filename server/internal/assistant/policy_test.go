package assistant

import (
	"testing"

	"github.com/coollabsio/orbit/server/internal/mcp"
)

func TestDecide(t *testing.T) {
	for _, c := range []struct {
		def  mcp.ToolDef
		want Decision
	}{
		{mcp.ToolDef{Name: "list_tasks", Annotations: mcp.Annotations{ReadOnly: true}}, DecideRun},
		{mcp.ToolDef{Name: "create_task"}, DecideReceipt},
		{mcp.ToolDef{Name: "delete_task", Annotations: mcp.Annotations{Destructive: true}}, DecidePark},
		{mcp.ToolDef{Name: "send_mail_draft", Annotations: mcp.Annotations{OpenWorld: true}}, DecidePark},
		// A destructive hint wins over a read-only one: parking is the safe side.
		{mcp.ToolDef{Name: "odd", Annotations: mcp.Annotations{ReadOnly: true, Destructive: true}}, DecidePark},
		{mcp.ToolDef{Name: ToolAskUser}, DecideClient},
		// a schedule runs unattended as the member: creating or changing one waits for them
		{mcp.ToolDef{Name: ToolCreateAutomation, Group: automationGroup}, DecidePark},
		{mcp.ToolDef{Name: ToolUpdateAutomation, Group: automationGroup}, DecidePark},
		{mcp.ToolDef{Name: ToolListAutomations, Group: automationGroup, Annotations: mcp.Annotations{ReadOnly: true}}, DecideRun},
	} {
		if got := Decide(c.def); got != c.want {
			t.Errorf("Decide(%s) = %v, want %v", c.def.Name, got, c.want)
		}
	}
}

// Every MCP tool marked destructive or open-world in tools.json parks; the policy reads only the annotations.
func TestEveryDestructiveOrOpenWorldToolParks(t *testing.T) {
	parked := 0
	for _, def := range mcp.NewTools(nil).Toolbox().List(testPrincipal(allScopes()...)) {
		if (def.Annotations.Destructive || def.Annotations.OpenWorld) && Decide(def) != DecidePark {
			t.Errorf("%s does not park", def.Name)
		}
		if Decide(def) == DecidePark {
			parked++
		}
	}
	if parked < 40 {
		t.Errorf("only %d tools park", parked)
	}
}
