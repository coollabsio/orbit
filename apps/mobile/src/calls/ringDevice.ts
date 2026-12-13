/** What registering this phone for call rings needs; the real functions in the app, fakes in tests. */
export type RingDeviceDeps = {
  os: 'ios' | 'android' | string
  /** Android: whether the user allowed notifications (the call screen is a notification). */
  notificationsAllowed(): Promise<boolean>
  registerVoip(token: string): Promise<{ id: string }>
  registerFcm(token: string): Promise<{ id: string }>
}

/**
 * Registers the phone's token for call rings: the VoIP token on an iPhone, the FCM token with `rings` on Android. An
 * Android phone without the notification permission cannot show the call screen: it does not register, and the app
 * rings itself. Returns the device id, or null.
 */
export async function registerRingDevice(deps: RingDeviceDeps, token: string): Promise<string | null> {
  try {
    if (deps.os === 'android') {
      if (!(await deps.notificationsAllowed())) return null
      return (await deps.registerFcm(token)).id
    }
    return (await deps.registerVoip(token)).id
  } catch (error) {
    console.warn('[callkit] ring token not registered', error)
    return null
  }
}

