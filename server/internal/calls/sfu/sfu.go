// Package sfu is Orbit's SFU (selective forwarding unit): every device of a call sends its media here once, and
// the SFU forwards it to the others, picking for each receiver the camera layer its connection carries. Relay mode
// sends every call here; in P2P mode a call moves here when it grows past the peer-to-peer limit.
package sfu

// SFU is the SFU of this server, while it runs.
type SFU struct{}
