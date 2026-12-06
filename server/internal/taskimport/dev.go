package taskimport

import (
	"os"
	"strconv"

	"github.com/coollabsio/orbit/server/internal/platform/config"
)

// DevMockPort is the port of a local mock of the Linear, Asana and Trello APIs (server/tools/importmock) from
// ORBIT_DEV_IMPORT_MOCK, in development only. Without it, the clients always call the real APIs. The importers then use http://127.0.0.1:<port>/linear/graphql, /asana/api/1.0 and /trello/1, treat
// that port as their file host and space no requests.
func DevMockPort(cfg config.Config) (uint16, bool) {
	if cfg.Environment != config.EnvironmentDevelopment {
		return 0, false
	}
	port, err := strconv.ParseUint(os.Getenv("ORBIT_DEV_IMPORT_MOCK"), 10, 16)
	if err != nil || port == 0 {
		return 0, false
	}
	return uint16(port), true
}
