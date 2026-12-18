import { requireOptionalNativeModule } from 'expo'
import type { PasteEventPayload, TextInputWrapperViewProps } from 'expo-paste-input'
import type { ComponentType, ReactNode } from 'react'

/**
 * `expo-paste-input` hands pasted images to JavaScript; React Native's TextInput drops them. It has native code, so
 * Expo Go lacks it: there the field stays a plain TextInput.
 */
const PasteInput: ComponentType<TextInputWrapperViewProps> | null =
  requireOptionalNativeModule('ExpoPasteInput') ? (require('expo-paste-input') as typeof import('expo-paste-input')).TextInputWrapper : null

export function PasteField({ onPaste, children }: { onPaste: (payload: PasteEventPayload) => void; children: ReactNode }) {
  return PasteInput ? <PasteInput onPaste={onPaste}>{children}</PasteInput> : children
}
