// Package tasks is the tasks domain (tasks, sub-issues, relations, recurrences, time entries, project
// members, fields and project icons). Saved views are package views; the task filter is package taskfilter.
//
// Files and owners (D3; write only in your own files):
//
//	doc.go, errors.go, problem.go, store.go, records.go, columns.go, cursor.go, field_values.go, shared.go,
//	routes.go, foundation_test.go                                     D3-FOUND (shared: ask before changing)
//	routes_core.go and the CORE files it needs                        CORE: tasks CRUD, list and query, bulk,
//	                                                                  reorder, trash, sub-issues, recurrences,
//	                                                                  relations, activity, GitHub links
//	routes_meta.go and the META files it needs                        META: projects, project members, project
//	                                                                  trash and order, icons, statuses, labels,
//	                                                                  cycles, milestones, task fields
//	routes_social.go and the SOCIAL files it needs                    SOCIAL: comments, notifications, time
//	                                                                  entries
//
// Name an area's new files after it (core_*.go, meta_*.go, social_*.go) so two agents never write one file.
//
// The shared pieces:
//
//   - Errors (errors.go): TaskError's variants. ErrNotFound and ErrForbidden are access.ErrNotFound and
//     access.ErrForbidden, so access.Require, RequireProject, RequireTask and RequireManager need no conversion.
//     TrialLimit is *hooks.TrialLimitReached from hooks.EnsureTrialCapacity(ctx, tx, ws, hooks.TrialLimitTasks, n).
//   - Problem (problem.go): Handlers return Problem(err) for every store error.
//   - Store (store.go): TaskRepository with WithProjectGrant, WithToken, WithRevisions, WithImport; recordWrite,
//     expectedVersion, notifies, checkProjectGrant, checkTargetGrant, requireGrantedProject.
//   - Records (records.go) and their decoders (columns.go): taskColumns + scanTaskRows + finishTasks,
//     taskInTx, projectInTx, statusInTx, labelInTx, scanProject/scanStatus/scanLabel, WebhookTaskInTx.
//   - Cursors (cursor.go): finishPage, cursorPair, cursorI64Pair, validatedCursor, encodeCursor.
//   - Shared logic (shared.go): validateMember, notifyUsers, mentionable, the description helpers, co-editing
//     (writeTaskDoc, replaceTaskDoc, flushTaskDoc), deletedBy, NormalizeProjectKey, ParseTaskIdentifier.
//   - Handlers (routes.go): Scope, ParseID, optionalID, parseIDs, parseReorder, message, projectKey, color,
//     category, priority, pageQuery, mutationQuery, restoreBody.
package tasks
