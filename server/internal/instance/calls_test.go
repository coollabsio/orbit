package instance

import (
	"testing"

	"github.com/coollabsio/orbit/server/internal/platform/config"
	"github.com/coollabsio/orbit/server/internal/platform/secretbox"
)

func TestTurnSecretFromEnvironmentIsSealedAndNotKept(t *testing.T) {
	key := [32]byte{7}
	secret := config.Secret("shared")
	env, err := EnvironmentFromConfig(config.InstanceConfig{Calls: config.CallsConfig{TurnSecret: &secret}}, &key)
	if err != nil {
		t.Fatal(err)
	}
	if env.Config.Calls.TurnSecret != nil {
		t.Fatal("the plain secret is kept")
	}
	plain, err := secretbox.DecryptSecret(&key, env.CallsTurnSecret)
	if err != nil || plain != "shared" {
		t.Fatalf("%q %v", plain, err)
	}
}
