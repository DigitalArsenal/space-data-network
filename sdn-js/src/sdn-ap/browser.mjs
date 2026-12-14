import { createSdnAp as createReader } from './src/browser.mjs';
import { bindCatalog } from './catalog.mjs';

export * from './src/browser.mjs';
export const createSdnAp = bindCatalog(createReader, () => import('../ui/index.mjs'));
