import { defineConfig, loadEnv } from "vite";
import vue from "@vitejs/plugin-vue";

export default defineConfig(({ mode }) => {
  // 后端端口被占时会漂移，代理目标不写死：VITE_API_TARGET 或 VITE_API_PORT 注入实际地址。
  const env = loadEnv(mode, process.cwd(), "");
  const target =
    env.VITE_API_TARGET || `http://127.0.0.1:${env.VITE_API_PORT || 8765}`;
  return {
    plugins: [vue()],
    build: { outDir: "../ui/dist", emptyOutDir: true },
    server: {
      proxy: { "/api": { target, changeOrigin: true } },
    },
  };
});
