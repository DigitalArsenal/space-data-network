package node

import (
	"context"
	"fmt"
	"runtime/debug"
	"time"

	"github.com/libp2p/go-libp2p/core/network"
	libp2pprotocol "github.com/libp2p/go-libp2p/core/protocol"

	"github.com/spacedatanetwork/sdn-server/internal/license"
	"github.com/spacedatanetwork/sdn-server/internal/modulert"
)

// modulePublishGCWait is how long a publish waits for a Kubo garbage
// collection that runs, or is about to, to end. Collections take minutes, so
// the wait only smooths over one that is ending; a publish that cannot start
// answers why while its publisher still listens.
const modulePublishGCWait = 10 * time.Second

// SetModulePublishAuthorizer sets the wallet-admin lookup used by the libp2p
// module publish protocol.
func (n *Node) SetModulePublishAuthorizer(authorizer license.ModulePublishAuthorizer) {
	if n == nil {
		return
	}
	n.modulePublishAuthorizer = authorizer
}

func (n *Node) registerModulePublishHandler() {
	if n == nil || n.host == nil || n.pluginRegistry == nil {
		return
	}
	n.host.SetStreamHandler(
		libp2pprotocol.ID(license.ModulePublishProtocolID),
		n.handleModulePublishStream,
	)
	log.Infof("Module publish API available over libp2p protocol %s", license.ModulePublishProtocolID)
}

func (n *Node) handleModulePublishStream(stream network.Stream) {
	defer stream.Close()
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Errorf("module-publish stream from %s dropped: handler panicked: %v\n%s", stream.Conn().RemotePeer(), recovered, debug.Stack())
			_ = stream.Reset()
		}
	}()

	if n.modulePublishAuthorizer == nil {
		license.WriteModulePublishResponse(stream, license.ModulePublishResponse{
			OK:    false,
			Error: "module publish wallet authorizer is unavailable",
		})
		return
	}
	if n.pluginRegistry == nil {
		license.WriteModulePublishResponse(stream, license.ModulePublishResponse{
			OK:    false,
			Error: "plugin registry is unavailable",
		})
		return
	}
	if n.licensingModule == nil {
		license.WriteModulePublishResponse(stream, license.ModulePublishResponse{
			OK:    false,
			Error: "licensing module is unavailable",
		})
		return
	}

	// A publish adds each module's encrypted copy to Kubo, through the
	// licensing module. While Kubo collects garbage it answers no pinned add,
	// and a call that waits for one is cut off with what it had allocated still
	// taken (stack #1989). So a publish keeps garbage collection from starting
	// until it is done, and does not start while one runs: then nothing is
	// published, and the answer says why.
	holdBase := n.ctx
	if holdBase == nil {
		holdBase = context.Background()
	}
	holdCtx, cancelHold := context.WithTimeout(holdBase, modulePublishGCWait)
	releaseGC, held := n.kubo.HoldGC(holdCtx)
	cancelHold()
	if !held {
		license.WriteModulePublishResponse(stream, license.ModulePublishResponse{
			OK:    false,
			Error: "Kubo is collecting garbage, so nothing was published: publish again once the collection has ended",
		})
		return
	}
	defer releaseGC()

	response := license.ApplyModulePublishJSON(stream, n.pluginRegistry, n.modulePublishAuthorizer)
	if !response.OK {
		log.Warnf("ingress lane=module-publish peer=%s refused: %.1024q", stream.Conn().RemotePeer(), response.Error)
	}
	if response.OK {
		// Publish exactly the modules this request changed, and nothing else.
		//
		// This used to call bootstrapLicensingModule, which begins with
		// `server_configure_runtime` — a full session reset that drops every
		// pending challenge, every issued grant and every publication in the key
		// server, then re-provisions the entire catalog over dozens of serial
		// guest invocations. A publish is not a reconfiguration, and treating it
		// as one meant that any browser loading the gallery while an unrelated
		// module was published lost its module on the first attempt. See
		// graph/tasks/sdn-delivery-first-attempt-bar-remaining-modes.md.
		changed := make([]string, 0, len(response.Results))
		for _, result := range response.Results {
			changed = append(changed, result.ID)
		}
		generation := n.licensingModule.Generation()
		err := publishCatalogAssets(n.licensingModule, n.pluginRegistry, changed)
		if err != nil && modulert.IsInstanceFault(err) && n.licensingHealer != nil {
			// The licensing instance faulted. It is replaced and loaded again
			// (this publish holds off garbage collection already), and the
			// publish is made once more on the new instance.
			if healErr := n.licensingHealer.heal(generation, err); healErr != nil {
				err = fmt.Errorf("%w; the faulted licensing instance was not replaced: %v", err, healErr)
			} else {
				err = publishCatalogAssets(n.licensingModule, n.pluginRegistry, changed)
			}
		}
		if err != nil {
			response = license.ModulePublishResponse{
				OK:    false,
				Error: fmt.Sprintf("catalog updated but licensing runtime publish failed: %v", err),
			}
		}
	}
	license.WriteModulePublishResponse(stream, response)
}
