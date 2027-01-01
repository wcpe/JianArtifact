import react from "@vitejs/plugin-react";
import { defineConfig } from "vite";

// 前端产物内嵌进 Go 二进制（见 apps/server/web/embed.go）。
// 默认 base "/" 配合后端 SPA 回退，保证深层前端路由下静态资源路径正确。
export default defineConfig(({ command }) => ({
  plugins: [
    react(),
    {
      name: "portal-first-paint",
      apply: "build",
      transformIndexHtml: {
        order: "post",
        handler(html) {
          // 浏览器仍从 head 并行下载入口样式，但不会为了样式阻塞之前的静态搜索框。
          // 保留 Vite 的 crossorigin、指纹与原始顺序，样式仍先于模块执行生效。
          if (!html.includes('id="portal-start"') || !html.includes("</body>")) return html;
          const styles: string[] = [];
          const output = html.replace(/<link\b[^>]*\brel="stylesheet"[^>]*>/g, (link) => {
            styles.push(link);
            return link.replace('rel="stylesheet"', 'rel="preload" as="style"');
          });
          return output.replace("</body>", () => styles.join("\n") + "\n</body>");
        },
      },
    },
  ],
  // worker 仅在开发服务器由 public 目录提供，生产产物不能复制该目录。
  publicDir: command === "serve" ? "public" : false,
  build: {
    outDir: "dist",
    emptyOutDir: true,
  },
}));
