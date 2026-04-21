import { defineConfig } from 'vite';
import vue from '@vitejs/plugin-vue';

export default defineConfig({
    plugins: [vue()],
    build: {
        outDir: "dist", // Perfectly aligns with your Turbo "outputs"
        emptyOutDir: true // Important: Cleans the folder before building
    },
    server: {
        host: true,
        port: 3000
    }
});