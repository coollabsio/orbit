import { useQueryClient } from '@tanstack/react-query'
import { ApiProblem } from '@orbit/api/problem'
import { queryKeys } from '@/api/queryKeys'

export function required<T>(data: T | undefined, message: string): T {
  if (data === undefined) throw new Error(message)
  return data
}

/** The server answers 404 for an item the caller cannot see, as for one that does not exist. */
export function isDriveNotFound(error: unknown): boolean {
  return error instanceof ApiProblem && error.status === 404
}

/** Refetches every Drive list, item and access list of the workspace after a write. */
export function useInvalidateDrive(workspaceId: string) {
  const queryClient = useQueryClient()
  return () => queryClient.invalidateQueries({ queryKey: queryKeys.drive.all(workspaceId) })
}
