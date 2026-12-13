/** A message for a failed call action: an API problem's detail, an Error's message, else `fallback`. */
export function errorText(error: unknown, fallback: string): string {
  if (error instanceof Error) return error.message || fallback
  if (typeof error === 'object' && error !== null && typeof (error as { detail?: unknown }).detail === 'string') {
    return (error as { detail: string }).detail || fallback
  }
  return fallback
}
