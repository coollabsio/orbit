import { useRef } from 'react'
import { Modal as NativeModal, type ModalProps, Platform } from 'react-native'

/**
 * React Native's `Modal` with every orientation. On iOS the native one opens in portrait only, but the unfolded iPhone
 * Duo runs the app in landscape too: there a portrait-only modal is laid out at the portrait width first, then jumps.
 */
export function Modal(props: ModalProps) {
  return <NativeModal supportedOrientations={['portrait', 'landscape']} {...props} />
}

/**
 * Runs a menu row's action after its modal is gone. iOS presents a share sheet, an alert or another modal on top of the
 * modal that is still closing: it then closes with it, and the invisible modal left behind blocks every touch. Give
 * `onDismiss` to the `Modal`; `later(run)` waits for it on iOS (the only platform that calls it) and runs at once
 * elsewhere.
 */
export function useAfterDismiss() {
  const pending = useRef<(() => void) | null>(null)
  return {
    later: (run: () => void) => {
      if (Platform.OS === 'ios') pending.current = run
      else run()
    },
    onDismiss: () => {
      const run = pending.current
      pending.current = null
      run?.()
    },
  }
}
