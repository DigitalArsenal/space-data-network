// Resolve the FlatSQL client's libp2p dependencies with the node condition.
// The browser peer-store lock owns a BroadcastChannel beyond client.stop().
export { createDefaultLibp2pFlatSqlSyncClient } from '../ui/runtime/sdn-backend-libp2p-sync';
