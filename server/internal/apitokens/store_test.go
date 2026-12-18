package apitokens

import "testing"

func TestValidAgentScopes(t *testing.T) {
	for _, tc := range []struct {
		scopes []Scope
		want   bool
	}{
		{[]Scope{TasksRead, TasksWrite, DocsWrite, ChatRead}, true},
		// An agent stays a member, and import writes need an owner or admin.
		{[]Scope{TasksWrite, TasksImport}, false},
		{[]Scope{WebhooksManage}, false},
		{[]Scope{WorkspaceExportPersonal}, false},
	} {
		if got := ValidAgentScopes(tc.scopes); got != tc.want {
			t.Errorf("ValidAgentScopes(%v) = %v, want %v", tc.scopes, got, tc.want)
		}
	}
}
