import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";
import tailwindcss from "@tailwindcss/vite";
import { resolve } from "node:path";

export default defineConfig({
  base: "/static/",
  plugins: [react(), tailwindcss()],
  build: {
    outDir: "../internal/webui/dist",
    emptyOutDir: true,
    rollupOptions: {
      input: {
        index: resolve(__dirname, "index.html"),
        users: resolve(__dirname, "users.html"),
        adminHome: resolve(__dirname, "admin-home.html"),
        deploy: resolve(__dirname, "deploy.html"),
        privacy: resolve(__dirname, "privacy.html"),
        terms: resolve(__dirname, "terms.html"),
      },
    },
  },
  server: {
    port: 5173,
    proxy: {
      "/admin/deploy/api": "http://localhost:8080",
      "/admin/deploy/auth": "http://localhost:8080",
      "/api": "http://localhost:8080",
      "/auth": "http://localhost:8080",
      "/healthz": "http://localhost:8080",
      "/daemon": "http://localhost:8080",
    },
  },
});
