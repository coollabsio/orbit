// Where an entity the assistant names opens in the app.

/** Where an entity opens. The sheet closes on the way, as a pull request's task link does. */
export function entityHref(kind: string, id: string): string | null {
  const encoded = encodeURIComponent(id)
  switch (kind) {
    case 'task':
      return `/tasks/${encoded}`
    case 'doc':
      return `/docs/${encoded}`
    case 'mail_thread':
    case 'mail':
      return `/mail/${encoded}`
    case 'project':
      return `/tasks?project=${encoded}`
    default:
      return null
  }
}

