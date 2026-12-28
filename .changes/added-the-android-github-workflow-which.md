---
type: maintenance
---
Added the `Android` GitHub workflow, which builds an installable release APK of the mobile app

- The APK is a run artifact, signed with the `ANDROID_KEYSTORE_*` secrets when they are set and with the debug keystore otherwise; `GOOGLE_SERVICES_JSON` turns on push
