import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";

// In dev, Connect RPC calls go to the local runtime (`mise run dev:runtime`).
const runtime = process.env.TELETYPE_ADDR ?? "http://127.0.0.1:7340";

export default defineConfig({
  plugins: [react()],
  server: {
    port: 5173,
    proxy: {
      "^/teletype\.": { target: runtime },
    },
  },
});
