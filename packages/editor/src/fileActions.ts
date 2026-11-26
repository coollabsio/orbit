import { createContext, useContext, type ReactNode } from 'react'

/** A file block of a page, as the host app sees it. */
export interface FileBlockInfo {
  name: string
  url: string
}

/**
 * Extra controls the host app shows on a file block (for example "Save to Drive"). The editor package knows no app
 * code: the app provides a function that returns the controls, or nothing.
 */
export type FileBlockActions = (file: FileBlockInfo) => ReactNode

export const FileBlockActionsContext = createContext<FileBlockActions | null>(null)

/** The host's controls for a file block, or null. */
export function useFileBlockActions(file: FileBlockInfo): ReactNode {
  const actions = useContext(FileBlockActionsContext)
  return actions && file.url ? actions(file) : null
}
