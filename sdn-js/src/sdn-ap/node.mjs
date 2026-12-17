import { createSdnAp as createReader } from './src/node.mjs';
import { bindCatalog } from './catalog.mjs';
import { bindSnapshot } from './snapshot.mjs';

export * from './src/node.mjs';
const loadClient = () => import('./relay-node.mjs');
export const createSdnAp = bindCatalog(createReader, loadClient);
export const createSdnApSnapshotSource = bindSnapshot(loadClient);
