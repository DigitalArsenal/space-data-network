import { createSdnAp as createReader } from './src/browser.mjs';
import { bindCatalog } from './catalog.mjs';
import { bindSnapshot } from './snapshot.mjs';

export * from './src/browser.mjs';
const loadClient = () => import('../ui/index.mjs');
export const createSdnAp = bindCatalog(createReader, loadClient);
export const createSdnApSnapshotSource = bindSnapshot(loadClient);
