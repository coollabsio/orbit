//go:build orbit_push && !js

package push

import (
	"context"
	"errors"
	"runtime"

	"github.com/egoist/mygo"
	plugin "github.com/egoist/mygo/plugins/push"
)

func init() {
	if runtime.GOOS == "ios" || runtime.GOOS == "android" {
		native = pluginDevice{}
	}
}

type pluginDevice struct{}

func (pluginDevice) supported() bool { return true }
func (pluginDevice) os() string      { return runtime.GOOS }

func (pluginDevice) label() string {
	if runtime.GOOS == "android" {
		return "Android phone"
	}
	return "iPhone"
}

func (pluginDevice) token(ctx context.Context) (string, error) {
	if runtime.GOOS == "android" {
		if FirebaseProjectID == "" || FirebaseAppID == "" || FirebaseAPIKey == "" || FirebaseSenderID == "" {
			return "", ErrNoFirebase
		}
		if err := plugin.Configure(ctx, plugin.Firebase{ProjectID: FirebaseProjectID, AppID: FirebaseAppID, APIKey: FirebaseAPIKey, SenderID: FirebaseSenderID}); err != nil {
			return "", err
		}
	}
	token, err := plugin.Register(ctx)
	var native *mygo.NativeError
	switch {
	case errors.Is(err, errors.ErrUnsupported):
		return "", ErrUnsupported
	case errors.As(err, &native) && native.Code == "Denied":
		return "", ErrDenied
	}
	return token, err
}

func watch(open func(route string)) {
	plugin.OnOpened(func(data []byte) {
		if r := Route(OpenedURL(data)); r != "" {
			open(r)
		}
	})
}
