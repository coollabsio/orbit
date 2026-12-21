package assistant

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/coollabsio/orbit/server/internal/apitokens"
)

// approvalGuard is what an approval is about, read again when it is answered: a call that waits for approval keeps a
// fingerprint of the thing it acts on, and runs only if the thing is still the same. Without it, a mail draft edited
// while the approval waits would send recipients or words that the member did not see.
type approvalGuard struct {
	read string // the read-only tool that returns the thing
	key  string // the argument of the call that names it, passed to read as is
}

// defaultGuards are the guarded calls, by tool name.
var defaultGuards = map[string]approvalGuard{
	"send_mail_draft": {read: "get_mail_draft", key: "draft_id"},
}

const msgGuardChanged = "This changed after the member was asked to approve it, so it was not done. Show the member " +
	"what it is now and call the tool again for a new approval."

// fingerprint is the fingerprint of what a guarded call acts on: "" for a call without a guard. refused is the
// tool's own words when the read fails (the draft does not exist, for example).
func (r *Runner) fingerprint(ctx context.Context, p *apitokens.Principal, name string, input json.RawMessage) (
	print, refused string) {
	g, ok := r.guards[name]
	if !ok {
		return "", ""
	}
	args, err := json.Marshal(map[string]any{g.key: decodeObject(input)[g.key]})
	if err != nil {
		return "", err.Error()
	}
	out, isError, err := r.toolbox.Call(ctx, p, g.read, args)
	if err != nil {
		return "", err.Error()
	}
	if isError {
		if _, text := toolOutput(out); text != "" {
			return "", text
		}
		return "", "The tool failed."
	}
	sum := sha256.Sum256(out)
	return hex.EncodeToString(sum[:]), ""
}
