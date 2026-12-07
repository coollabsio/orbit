package webhooks

import "testing"

// The example of the Standard Webhooks spec, checked with Python's hmac module.
func TestSignsAsStandardWebhooks(t *testing.T) {
	key, ok := secretKey("whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw")
	if !ok {
		t.Fatal("key")
	}
	if got := sign(key, "msg_p5jXN8AQM9LWM0D4loKWxJek", "1614265330", `{"test": 2432232314}`); got != "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE=" {
		t.Fatal(got)
	}
	secret := NewSecret()
	if key, ok := secretKey(secret); !ok || len(key) != 32 || secret == NewSecret() {
		t.Fatal(secret)
	}
}
