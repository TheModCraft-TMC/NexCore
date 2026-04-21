import adapter from '@sveltejs/adapter-auto';
import { vitePreprocess } from '@sveltejs/kit/vite';

/** @type {import('@sveltejs/kit').Config} */
const config = {
    preprocess: vitePreprocess(),
    kit: {
        adapter: adapter({
            pages: "dist",  // Changed from "build" to "dist"
            assets: "dist", // Changed from "build" to "dist"
            fallback: "index.html" // Usually recommended for SPAs, but keep null if you prefer
        })
    }
};
export default config;