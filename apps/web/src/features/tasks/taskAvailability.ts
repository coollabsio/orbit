import { ApiProblem } from '@orbit/api/problem'

/** The server has no such task for the user in this workspace: deleted, no access, or in another workspace. */
export function isTaskNotFound(error: unknown): boolean {
  return error instanceof ApiProblem && error.status === 404
}

export function taskUnavailableDescription(error: unknown): string {
  if (isTaskNotFound(error)) {
    return 'This task may have been deleted, or you may no longer have access to it.'
  }

  return 'The server could not load this task.'
}
