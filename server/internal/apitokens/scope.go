// Package apitokens holds API token scopes, the principal of an authenticated token, and
// the token store and the token management.
package apitokens

import "strings"

// Scope is ApiTokenScope: what a credential may do. API tokens and OAuth grants use the same names; tasks:write
// includes tasks:read, docs:write includes docs:read, mail:write includes mail:read, and drive:write includes
// drive:read.
type Scope string

const (
	TasksRead               Scope = "tasks:read"
	TasksWrite              Scope = "tasks:write"
	TasksImport             Scope = "tasks:import"
	DocsRead                Scope = "docs:read"
	DocsWrite               Scope = "docs:write"
	ChatRead                Scope = "chat:read"
	MailRead                Scope = "mail:read"
	MailWrite               Scope = "mail:write"
	WorkspaceExport         Scope = "workspace:export"
	WorkspaceExportPersonal Scope = "workspace:export:personal"
	WebhooksManage          Scope = "webhooks:manage"
	// DriveRead is the creator's Drive: the drives and files the creator can open, and downloads.
	DriveRead Scope = "drive:read"
	// DriveWrite is, with drive:read, create folders, upload, rename, move, copy, trash and restore as the creator.
	DriveWrite Scope = "drive:write"
)

// AllScopes is ApiTokenScope::ALL, the canonical order.
var AllScopes = [...]Scope{TasksRead, TasksWrite, TasksImport, DocsRead, DocsWrite, ChatRead, MailRead, MailWrite,
	WorkspaceExport, WorkspaceExportPersonal, WebhooksManage, DriveRead, DriveWrite}

func (s Scope) String() string { return string(s) }

// ParseScopeList is ApiTokenScope::parse_list: the scopes of a stored space-separated list, in canonical order;
// unknown names are dropped.
func ParseScopeList(value string) []Scope {
	names := strings.Fields(value)
	scopes := []Scope{}
	for _, scope := range AllScopes {
		for _, name := range names {
			if name == string(scope) {
				scopes = append(scopes, scope)
				break
			}
		}
	}
	return scopes
}

// FormatScopeList is ApiTokenScope::format_list.
func FormatScopeList(scopes []Scope) string {
	var names []string
	for _, scope := range AllScopes {
		if containsScope(scopes, scope) {
			names = append(names, string(scope))
		}
	}
	return strings.Join(names, " ")
}

// GrantsTasks is ApiTokenScope::grants_tasks: whether the scopes give task access, which is limited to the
// approved projects.
func GrantsTasks(scopes []Scope) bool {
	return containsScope(scopes, TasksRead) || containsScope(scopes, TasksWrite)
}

// ExportMode is the export a token may run (ApiTokenScope::export_mode): "full" or "personal" when its scopes
// are exactly one export scope, else "".
func ExportMode(scopes []Scope) string {
	if len(scopes) != 1 {
		return ""
	}
	switch scopes[0] {
	case WorkspaceExport:
		return "full"
	case WorkspaceExportPersonal:
		return "personal"
	}
	return ""
}

func containsScope(scopes []Scope, scope Scope) bool {
	for _, s := range scopes {
		if s == scope {
			return true
		}
	}
	return false
}
