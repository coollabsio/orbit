package assistant

import "github.com/coollabsio/orbit/server/internal/mcp"

// Decision is what the run loop does with a tool call (spec §5.2). Only the tool's annotations decide it: nothing
// the model says and no tool changes the policy.
type Decision int

const (
	// DecideRun runs a read at once.
	DecideRun Decision = iota
	// DecideReceipt runs an ordinary write and records a receipt.
	DecideReceipt
	// DecidePark waits for the member's approval: destructive and open-world calls.
	DecidePark
	// DecideClient waits for the member's client to answer (ask_user).
	DecideClient
)

func (d Decision) String() string {
	return [...]string{"run", "receipt", "park", "client"}[d]
}

// Decide applies the policy to a tool. A destructive or open-world hint parks even when the tool also says it
// only reads: parking is the safe side.
func Decide(def mcp.ToolDef) Decision {
	switch {
	case def.Name == ToolAskUser:
		return DecideClient
	case def.Annotations.Destructive || def.Annotations.OpenWorld:
		return DecidePark
	// A schedule runs unattended as the member until they stop it, and text the run read could ask for one: creating
	// or changing it waits for them.
	case def.Group == automationGroup && !def.Annotations.ReadOnly:
		return DecidePark
	case def.Annotations.ReadOnly:
		return DecideRun
	}
	return DecideReceipt
}
