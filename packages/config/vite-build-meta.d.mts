import type { Plugin } from 'vite';

export declare const BUILD_META_FILE: '.build-meta.json';
/** Writes <outDir>/.build-meta.json after a build (vite-build-meta.mjs). */
export declare function buildMeta(): Plugin;
