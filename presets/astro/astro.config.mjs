import { defineConfig } from "astro/config";

export default defineConfig({
    output: "static",
    outDir: "dist", // This ensures Astro builds into the folder Turbo is watching
    build: {
        format: "directory"
    }
});