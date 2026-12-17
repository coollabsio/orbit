package app

import (
	"sync"

	"github.com/coollabsio/orbit/server/internal/apitokens"
	"github.com/coollabsio/orbit/server/internal/mcp"
	"github.com/coollabsio/orbit/server/internal/oauth"
	"github.com/coollabsio/orbit/server/internal/tokenapi"
)

var mcpTools sync.Map // *Mount → func() *mcp.Tools

// MCPTools is the server's one tool registry: /mcp serves it and the assistant calls it through its Toolbox.
func MCPTools(m *Mount) *mcp.Tools {
	build, _ := mcpTools.LoadOrStore(m, sync.OnceValue(func() *mcp.Tools {
		api := tokenapi.New(m.DB, m.Config.HTTP.PublicOrigin).WithUploads(m.Uploads).WithSearch(SearchService(m))
		return mcp.NewTools(mcp.NewCalls(withPublicMail(m, api)))
	}))
	return build.(func() *mcp.Tools)()
}

func init() {
	register(func(m *Mount) error {
		version := ""
		if m.Backups != nil {
			version = m.Backups.AppVersion()
		}
		server := mcp.NewServer(apitokens.NewStore(m.DB), oauth.New(m.DB, m.Config.HTTP.PublicOrigin), MCPTools(m),
			m.Config.HTTP.PublicOrigin, version)
		mcp.Register(m.Router, server)
		return nil
	})
}
