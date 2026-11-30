import * as SecureStore from 'expo-secure-store'

/**
 * Readable after the first unlock, so a call answered on the lock screen (the app woken by a VoIP push) can read the
 * session; "this device only" keeps the items out of backups.
 */
const OPTIONS: SecureStore.SecureStoreOptions = { keychainAccessible: SecureStore.AFTER_FIRST_UNLOCK_THIS_DEVICE_ONLY }

/** Keychain (iOS) / Keystore (Android). `storage.web.ts` replaces it in the web preview. */
export const storage = {
  get: (key: string) => SecureStore.getItemAsync(key, OPTIONS),
  set: (key: string, value: string) => SecureStore.setItemAsync(key, value, OPTIONS),
  remove: (key: string) => SecureStore.deleteItemAsync(key, OPTIONS),
}
