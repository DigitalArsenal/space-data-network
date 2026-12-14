import { createSdnAp as createReader } from './src/node.mjs';
import { bindCatalog } from './catalog.mjs';

export * from './src/node.mjs';
export const createSdnAp = bindCatalog(createReader, () => import('../node/index.mjs'));
