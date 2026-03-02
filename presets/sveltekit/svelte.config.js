import adapter from "@sveltejs/adapter-static";

export default {
    kit: {
        adapter: adapter({
            pages: "dist",  // Changed from "build" to "dist"
            assets: "dist", // Changed from "build" to "dist"
            fallback: "index.html" // Usually recommended for SPAs, but keep null if you prefer
        })
    }
};