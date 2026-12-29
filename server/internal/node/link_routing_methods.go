package node

import (
	"context"

	"github.com/nwverse/persona/server/internal/linkroutingwire"
	"github.com/nwverse/persona/server/internal/node/linkbrowser"
	"github.com/nwverse/persona/server/internal/nodeproto"
)

// Cross-machine link routing PR1: read-only browser/profile discovery and a native, argv-based URL open. The hub
// answers node_outdated for a node that does not announce open_url_v1; these methods are never exposed to the model or
// Agent tools.

func init() {
	nodeRPC(nodeproto.MethodBrowsersList, func(_ *Node, _ context.Context, _ struct{}) (linkroutingwire.BrowsersListReply, error) {
		return linkbrowser.List(), nil
	})
	nodeRPC(nodeproto.MethodOpenURL, func(_ *Node, ctx context.Context, p linkroutingwire.OpenURLRequest) (linkroutingwire.OpenURLReply, error) {
		err := linkbrowser.Open(ctx, linkbrowser.NewRequest(
			p.URL, p.RequestID, p.BrowserID, p.ProfileID, p.AllowPrivateNetwork,
		))
		if err != nil {
			return linkroutingwire.OpenURLReply{}, err
		}
		return linkroutingwire.OpenURLReply{Opened: true}, nil
	})
}
