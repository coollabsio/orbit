// The Android build gets push notifications (FCM) only with the Firebase project's google-services.json. The file is
// not in git, and prebuild fails when app.json names a file that is missing, so it is added only when it is there.
// `extra.androidPush` tells the app (src/push.ts) whether this build has it: without Firebase, asking for a token throws.
const { existsSync } = require('node:fs')
const { join } = require('node:path')

module.exports = ({ config }) => {
  const androidPush = existsSync(join(__dirname, 'google-services.json'))
  return {
    ...config,
    android: androidPush ? { ...config.android, googleServicesFile: './google-services.json' } : config.android,
    extra: { ...config.extra, androidPush },
  }
}
