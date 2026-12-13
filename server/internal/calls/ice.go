package calls

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"strconv"

	"github.com/coollabsio/orbit/server/internal/calls/turn"
	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/id"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
)

// CredentialTTL is how long TURN credentials last (seconds). A browser refreshes its allocation with the
// credentials it joined with for the whole call, so they must outlast the longest call (the TURN REST draft
// suggests a day).
const CredentialTTL = 86_400

// IceServerView is one entry of RTCConfiguration.iceServers.
type IceServerView struct {
	URLs       []string `json:"urls"`
	Username   *string  `json:"username"`
	Credential *string  `json:"credential"`
}

// LimitsView is the limits a device keeps to in a call.
type LimitsView struct {
	// Devices in a peer-to-peer call.
	P2PLimit        uint8  `json:"p2p_limit"`
	CameraMaxKbps   uint32 `json:"camera_max_kbps"`
	ScreenMaxHeight uint32 `json:"screen_max_height"`
	ScreenMaxFps    uint32 `json:"screen_max_fps"`
}

// LimitsOf is the limits of the settings.
func LimitsOf(s Settings) LimitsView {
	return LimitsView{P2PLimit: s.P2PLimit, CameraMaxKbps: s.CameraMaxKbps, ScreenMaxHeight: s.ScreenMaxHeight,
		ScreenMaxFps: s.ScreenMaxFps}
}

// BuiltinSecret is the built-in TURN secret, the same on every server of a cluster (they share the app key).
func BuiltinSecret(appKey *[32]byte) [32]byte {
	key, err := hkdf.Key(sha256.New, appKey[:], nil, "orbit turn v1", 32)
	if err != nil {
		panic(err) // 32 bytes is a valid HKDF length
	}
	return [32]byte(key)
}

// TurnCredentials are coturn REST credentials for userID, valid until nowUnix + ttl.
func TurnCredentials(secret []byte, userID id.ID, nowUnix, ttl uint64) (username, password string) {
	username = strconv.FormatUint(nowUnix+ttl, 10) + ":" + userID.String()
	return username, Password(secret, username)
}

// Password is the coturn REST password of username: base64(HMAC-SHA1(secret, username)).
func Password(secret []byte, username string) string {
	mac := hmac.New(sha1.New, secret)
	mac.Write([]byte(username))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// IceServers is the STUN and TURN servers for userID's devices. Empty when TURN is off or cannot be offered (no
// app key, no address).
func IceServers(s Settings, appKey *[32]byte, userID id.ID, nowUnix uint64) []IceServerView {
	switch s.TurnMode {
	case config.TurnBuiltin:
		ip := s.PublicIP
		if !ip.IsValid() {
			detected, ok := turn.DetectPublicIP()
			if !ok {
				return []IceServerView{}
			}
			ip = detected
		}
		if appKey == nil {
			return []IceServerView{}
		}
		host := ip.String()
		if ip.Is6() {
			host = "[" + host + "]"
		}
		port := strconv.Itoa(int(s.TurnPort))
		secret := BuiltinSecret(appKey)
		username, password := TurnCredentials(secret[:], userID, nowUnix, CredentialTTL)
		return []IceServerView{
			{URLs: []string{"stun:" + host + ":" + port}},
			{URLs: []string{"turn:" + host + ":" + port + "?transport=udp"}, Username: &username, Credential: &password},
		}
	case config.TurnExternal:
		if appKey == nil || s.TurnSecret == nil || len(s.TurnURLs) == 0 {
			return []IceServerView{}
		}
		secret, err := secretbox.DecryptSecret(appKey, s.TurnSecret)
		if err != nil {
			return []IceServerView{}
		}
		username, password := TurnCredentials([]byte(secret), userID, nowUnix, CredentialTTL)
		return []IceServerView{{URLs: append([]string{}, s.TurnURLs...), Username: &username, Credential: &password}}
	}
	return []IceServerView{}
}
