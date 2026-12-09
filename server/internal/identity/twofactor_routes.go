package identity

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net/http"
	"strings"

	qrcode "github.com/skip2/go-qrcode"

	"github.com/coollabsio/orbit/server/internal/audit"
	"github.com/coollabsio/orbit/server/internal/httpx"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
	"github.com/coollabsio/orbit/server/internal/platform/timestamp"
	"github.com/coollabsio/orbit/server/internal/session"
)

// FirstFactor is what the first step of a sign-in proved (stored with the tag "kind": password or provider).
type FirstFactor struct {
	Kind            string  `json:"kind"`
	PasswordHash    string  `json:"password_hash,omitempty"`
	ReplacementHash *string `json:"replacement_hash,omitempty"`
	// Provider: the provider profile, and whether the identity is new (written once the code passes).
	Profile *ProviderProfile `json:"profile,omitempty"`
	Link    *bool            `json:"link,omitempty"`
}

// pendingLogin is Pending::Login: the first factor was right, the session waits for a code.
type pendingLogin struct {
	Kind        string      `json:"kind"`
	User        User        `json:"user"`
	FirstFactor FirstFactor `json:"first_factor"`
	Attempts    uint8       `json:"attempts"`
}

// MarshalJSON writes the password first factor as the stored JSON has it: replacement_hash is null, not left out.
func (f FirstFactor) MarshalJSON() ([]byte, error) {
	if f.Kind == "password" {
		type password struct {
			Kind            string  `json:"kind"`
			PasswordHash    string  `json:"password_hash"`
			ReplacementHash *string `json:"replacement_hash"`
		}
		return marshal(password{f.Kind, f.PasswordHash, f.ReplacementHash})
	}
	type provider struct {
		Kind    string           `json:"kind"`
		Profile *ProviderProfile `json:"profile"`
		Link    bool             `json:"link"`
	}
	link := f.Link != nil && *f.Link
	return marshal(provider{f.Kind, f.Profile, link})
}

// challenge answers a right first factor when the account has two-factor sign-in on.
func (h *routes) challenge(c *httpx.Ctx, user User, first FirstFactor) error {
	token, err := h.pending.Insert(c.Context(), pendingLogin{Kind: KindLogin, User: user, FirstFactor: first})
	if err != nil {
		return httpx.Internal(err)
	}
	if token == "" {
		return busy()
	}
	return c.JSON(http.StatusAccepted, map[string]string{"two_factor_token": token})
}

func (h *routes) loginSecondFactor(c *httpx.Ctx) error {
	var body struct {
		TwoFactorToken string `json:"two_factor_token"`
		Code           string `json:"code"`
	}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	expired := httpx.NewError(http.StatusBadRequest, "invalid_two_factor_token", "Sign-in expired",
		"This sign-in has expired. Enter your email and password again.")
	ctx := c.Context()
	taken, err := h.pending.Take(ctx, body.TwoFactorToken)
	if err != nil {
		return httpx.Internal(err)
	}
	var login pendingLogin
	if !taken.Decode(KindLogin, &login) {
		return expired
	}
	// Wrong codes count against their own key: a right password must not reset them.
	reservation, delay := h.throttler.Reserve(ctx, "two-factor:"+login.User.Email, clientIP(c), timestamp.Now())
	if delay != 0 {
		if err := h.pending.Restore(ctx, body.TwoFactorToken, taken.ExpiresAt, login); err != nil {
			return httpx.Internal(err)
		}
		return throttled(c, delay)
	}
	accepted, err := h.checkCode(ctx, login.User, body.Code, c.RequestID())
	if err != nil {
		return httpx.Internal(err)
	}
	if !accepted {
		h.throttler.Failure(ctx, reservation, timestamp.Now())
		if err := h.store.RecordSecurityEvent(ctx, &login.User.ID, "authentication.two_factor", audit.Failure,
			"authentication", &login.User.ID, c.RequestID(), empty(), timestamp.Now()); err != nil {
			return httpx.Internal(err)
		}
		if login.Attempts+1 < MaxCodeAttempts {
			login.Attempts++
			if err := h.pending.Restore(ctx, body.TwoFactorToken, taken.ExpiresAt, login); err != nil {
				return httpx.Internal(err)
			}
		}
		return httpx.NewError(http.StatusUnauthorized, "invalid_two_factor_code", "Authentication failed",
			"The code is not correct.")
	}
	h.throttler.Success(ctx, reservation)
	var s IssuedSession
	switch login.FirstFactor.Kind {
	case "password":
		replacement := ""
		if login.FirstFactor.ReplacementHash != nil {
			replacement = *login.FirstFactor.ReplacementHash
		}
		s, err = h.store.CreateSessionAudited(ctx, login.User, login.FirstFactor.PasswordHash, replacement,
			c.RequestID(), timestamp.Now())
		if errors.Is(err, ErrInvalidCredential) {
			return expired
		}
	default:
		link := login.FirstFactor.Link != nil && *login.FirstFactor.Link
		if login.FirstFactor.Profile == nil {
			return expired
		}
		s, err = h.store.CreateProviderSessionAudited(ctx, login.User, *login.FirstFactor.Profile, link,
			c.RequestID(), timestamp.Now())
		if errors.Is(err, ErrProviderRefused) {
			return expired
		}
	}
	if err != nil {
		return httpx.Internal(err)
	}
	return h.signedIn(c, login.User, s)
}

// checkCode is whether code is a fresh authenticator app code or an unused recovery code. Uses it up.
func (h *routes) checkCode(ctx context.Context, user User, code, requestID string) (bool, error) {
	code = strings.ReplaceAll(trimSpace(code), " ", "")
	if len(code) == 6 && strings.Trim(code, "0123456789") == "" {
		step, ok, err := h.totpStep(ctx, user, code)
		if err != nil || !ok {
			return false, err
		}
		return h.store.UseTOTPStep(ctx, user.ID, step)
	}
	if h.AppKey == nil {
		return false, nil
	}
	return h.store.UseRecoveryCode(ctx, user.ID, code, NewRecoveryCodeKey(h.AppKey), requestID, timestamp.Now())
}

// totpStep is the time step code is right for, by the user's saved secret (enabled or still in setup).
func (h *routes) totpStep(ctx context.Context, user User, code string) (int64, bool, error) {
	stored, err := h.store.TOTP(ctx, user.ID)
	if err != nil || stored == nil || h.AppKey == nil {
		return 0, false, err
	}
	secret, err := secretbox.DecryptSecret(h.AppKey, stored.Secret)
	if err != nil {
		return 0, false, ErrInvalidCredential
	}
	key, err := base32NoPad.DecodeString(strings.TrimRight(strings.ToUpper(secret), "="))
	if err != nil || len(key) < 16 {
		return 0, false, nil
	}
	step, ok := totpCheck(key, code, uint64(timestamp.Now().Int64()/1000))
	if !ok || int64(step) <= stored.LastUsedStep {
		return 0, false, nil
	}
	return int64(step), true, nil
}

func (h *routes) getTwoFactor(c *httpx.Ctx) error {
	s, err := h.authenticate(c)
	if err != nil {
		return err
	}
	status, err := h.store.TwoFactorStatus(c.Context(), s.User.ID)
	if err != nil {
		return httpx.Internal(err)
	}
	return c.OK(status)
}

type passwordConfirmation struct {
	Password *string `json:"password"`
}

func alreadyEnabled() *httpx.Error {
	return httpx.NewError(http.StatusConflict, "two_factor_enabled", "Two-factor sign-in is on",
		"Two-factor sign-in is already on.")
}

func (h *routes) setupTOTP(c *httpx.Ctx) error {
	var body passwordConfirmation
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	s, err := h.authenticate(c)
	if err != nil {
		return err
	}
	if err := h.confirmIdentity(c, s, body.Password); err != nil {
		return err
	}
	if h.AppKey == nil {
		return httpx.Internal(errors.New("app key missing"))
	}
	raw := make([]byte, 20)
	if _, err := rand.Read(raw); err != nil {
		return httpx.Internal(err)
	}
	encoded := base32NoPad.EncodeToString(raw)
	encrypted, err := secretbox.EncryptSecret(h.AppKey, encoded)
	if err != nil {
		return httpx.Internal(err)
	}
	started, err := h.store.BeginTOTPSetup(c.Context(), s.User.ID, encrypted, timestamp.Now())
	if err != nil {
		return httpx.Internal(err)
	}
	if !started {
		return alreadyEnabled()
	}
	otpauth := totpURL(encoded, s.User.Email)
	png, err := qrcode.Encode(otpauth, qrcode.Medium, 256)
	if err != nil {
		return httpx.Internal(err)
	}
	return c.OK(struct {
		Secret     string `json:"secret"`
		OtpauthURL string `json:"otpauth_url"`
		QRCode     string `json:"qr_code"`
	}{encoded, otpauth, "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)})
}

type recoveryCodes struct {
	RecoveryCodes []string `json:"recovery_codes"`
}

func (h *routes) enableTOTP(c *httpx.Ctx) error {
	var body struct {
		Code string `json:"code"`
	}
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	s, err := h.authenticate(c)
	if err != nil {
		return err
	}
	ctx := c.Context()
	stored, err := h.store.TOTP(ctx, s.User.ID)
	if err != nil {
		return httpx.Internal(err)
	}
	if stored == nil {
		return httpx.NewError(http.StatusConflict, "two_factor_setup_missing", "Setup not started",
			"Start the authenticator app setup again.")
	}
	if stored.Enabled {
		return alreadyEnabled()
	}
	code := strings.ReplaceAll(trimSpace(body.Code), " ", "")
	step, ok, err := h.totpStep(ctx, userOf(s), code)
	if err != nil {
		return httpx.Internal(err)
	}
	if !ok {
		return httpx.NewError(http.StatusUnprocessableEntity, "invalid_two_factor_code", "Invalid code",
			"The code is not correct. Check the time on your device and try the newest code.")
	}
	if h.AppKey == nil {
		return httpx.Internal(errors.New("app key missing"))
	}
	codes, err := h.store.EnableTOTP(ctx, s.User.ID, step, NewRecoveryCodeKey(h.AppKey), c.RequestID(), timestamp.Now())
	if err != nil {
		return httpx.Internal(err)
	}
	if codes == nil {
		return alreadyEnabled()
	}
	return c.OK(recoveryCodes{codes})
}

func (h *routes) disableTwoFactor(c *httpx.Ctx) error {
	var body passwordConfirmation
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	s, err := h.authenticate(c)
	if err != nil {
		return err
	}
	if err := h.confirmIdentity(c, s, body.Password); err != nil {
		return err
	}
	if err := h.store.DisableTOTP(c.Context(), s.User.ID, c.RequestID(), timestamp.Now()); err != nil {
		return httpx.Internal(err)
	}
	return c.NoContent()
}

func (h *routes) regenerateRecoveryCodes(c *httpx.Ctx) error {
	var body passwordConfirmation
	if err := c.DecodeJSON(&body); err != nil {
		return err
	}
	s, err := h.authenticate(c)
	if err != nil {
		return err
	}
	if err := h.confirmIdentity(c, s, body.Password); err != nil {
		return err
	}
	if h.AppKey == nil {
		return httpx.Internal(errors.New("app key missing"))
	}
	codes, err := h.store.RegenerateRecoveryCodes(c.Context(), s.User.ID, NewRecoveryCodeKey(h.AppKey), c.RequestID(),
		timestamp.Now())
	if err != nil {
		return httpx.Internal(err)
	}
	if codes == nil {
		return httpx.NewError(http.StatusConflict, "two_factor_disabled", "Two-factor sign-in is off",
			"Turn on two-factor sign-in first.")
	}
	return c.OK(recoveryCodes{codes})
}

// confirmIdentity checks that the person at this session owns the account, before a change to how it signs in.
// An account with a password sends it again (throttled like sign-in); one without passes when the session
// signed in or confirmed with a provider in the last 10 minutes.
func (h *routes) confirmIdentity(c *httpx.Ctx, s *session.Session, password *string) error {
	ctx := c.Context()
	identity, err := h.store.FindByEmail(ctx, s.User.Email)
	if err != nil {
		return httpx.Internal(err)
	}
	if identity == nil {
		return httpx.Internal(errors.New("signed-in user's identity missing"))
	}
	if identity.PasswordHash == nil {
		fresh, err := h.store.SessionFreshSince(ctx, s.ID, timestamp.Now()-FreshSignInMillis)
		if err != nil {
			return httpx.Internal(err)
		}
		if fresh {
			return nil
		}
		return httpx.NewError(http.StatusUnauthorized, "reauthentication_required", "Confirm it is you",
			"Sign in with your connected account again to confirm this change.")
	}
	if password == nil {
		return httpx.NewError(http.StatusUnauthorized, "password_required", "Password required",
			"Enter your current password.")
	}
	reservation, delay := h.throttler.Reserve(ctx, s.User.Email, clientIP(c), timestamp.Now())
	if delay != 0 {
		return throttled(c, delay)
	}
	verification, err := h.passwords.Verify(ctx, *password, *identity.PasswordHash)
	if err != nil {
		return httpx.Internal(err)
	}
	if verification.Valid {
		h.throttler.Success(ctx, reservation)
		return nil
	}
	h.throttler.Failure(ctx, reservation, timestamp.Now())
	return invalidCredentials("The password is incorrect.")
}
