// Package pushrelay is the APNs push relay that coollabs hosts at https://push.orbit.so (`orbit push-relay`).
//
// The App Store build of the Orbit app accepts only pushes signed with the coollabs APNs key, which self-hosted
// servers do not have. Phones register their APNs token here and get back a sealed device blob (AES-256-GCM, opaque
// to the Orbit server) and a device_key. Orbit servers send the blob with a notice; the relay opens it and sends the
// push to APNs.
//
// The relay stores nothing and opens no database. It never logs device tokens, blobs, titles or bodies. It imports
// no other Orbit package: the Orbit server talks to it as JSON over HTTP.
package pushrelay
