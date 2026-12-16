import { Modal as NativeModal, type ModalProps } from 'react-native'

/**
 * React Native's `Modal` with every orientation. On iOS the native one opens in portrait only, but the unfolded iPhone
 * Duo runs the app in landscape too: there a portrait-only modal is laid out at the portrait width first, then jumps.
 */
export function Modal(props: ModalProps) {
  return <NativeModal supportedOrientations={['portrait', 'landscape']} {...props} />
}
