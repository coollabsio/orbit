import { createContext, useContext, type ReactNode } from 'react'

/** An image or file block of a page or task text, as the host app sees it. `url` is the stored one. */
export interface FileBlockInfo {
  kind: 'file' | 'image'
  name: string
  url: string
}

/**
 * Extra controls the host app shows on a file block or over an image (for example "Save to Drive"). The editor package knows no app
 * code: the app provides a function that returns the controls, or nothing.
 */
export type FileBlockActions = (file: FileBlockInfo) => ReactNode

export const FileBlockActionsContext = createContext<FileBlockActions | null>(null)

/** The host's controls for a file block, or null. */
export function useFileBlockActions(file: FileBlockInfo): ReactNode {
  const actions = useContext(FileBlockActionsContext)
  return actions && file.url ? actions(file) : null
}
