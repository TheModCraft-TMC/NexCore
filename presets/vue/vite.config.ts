import { defineConfig } from "vite";

export default defineConfig({
    build: {
        outDir: "dist", // Perfectly aligns with your Turbo "outputs"
        emptyOutDir: true // Important: Cleans the folder before building
    },
    server: {
        host: true,
        port: 3000
    }
});