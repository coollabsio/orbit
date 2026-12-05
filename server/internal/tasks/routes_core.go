package tasks

// Owner: CORE (tasks CRUD, list and query, bulk, reorder, trash, sub-issues, recurrences, relations, activity,
// GitHub links). The handlers are in core_*.go.

import "github.com/coollabsio/orbit/server/internal/httpx"

const tasksBase = "/api/v1/workspaces/{workspace_id}/tasks"

func (h *routes) registerCore(r *httpx.Router) {
	r.Handle("GET "+tasksBase, h.listTasks)
	r.Handle("POST "+tasksBase, h.createTask)
	r.Handle("POST "+tasksBase+"/query", h.queryTasks)
	r.Handle("GET "+tasksBase+"/trash", h.listTaskTrash)
	r.Handle("POST "+tasksBase+"/trash/empty", h.emptyTaskTrash)
	r.Handle("GET "+tasksBase+"/trash/{task_id}", h.getTrashedTask)
	r.Handle("DELETE "+tasksBase+"/{task_id}/permanent", h.purgeTask)
	r.Handle("POST "+tasksBase+"/bulk", h.bulkTasks)
	r.Handle("POST "+tasksBase+"/reorder", h.reorderTasks)
	r.Handle("GET "+tasksBase+"/{task_id}", h.getTask)
	r.Handle("PATCH "+tasksBase+"/{task_id}", h.updateTask)
	r.Handle("DELETE "+tasksBase+"/{task_id}", h.deleteTask)
	r.Handle("GET "+tasksBase+"/{task_id}/activity", h.listTaskActivity)
	r.Handle("GET "+tasksBase+"/{task_id}/relations", h.listTaskRelations)
	r.Handle("POST "+tasksBase+"/{task_id}/relations", h.createTaskRelation)
	r.Handle("DELETE "+tasksBase+"/{task_id}/relations/{relation_id}", h.deleteTaskRelation)
	r.Handle("GET "+tasksBase+"/{task_id}/github-links", h.listGithubLinks)
	r.Handle("POST "+tasksBase+"/{task_id}/restore", h.restoreTask)
}
