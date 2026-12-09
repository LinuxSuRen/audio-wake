import { copyFileSync, mkdirSync } from "node:fs";

// 单一 logo 源文件是 docs/logo.svg；PNG 是从它导出的位图（og:image / apple-touch-icon 用）。
// 修改 logo 后请重新导出 PNG（见 README「品牌资源」），本脚本在构建前把它们同步进静态目录。
mkdirSync("public", { recursive: true });
copyFileSync("../docs/logo.svg", "public/logo.svg");
copyFileSync("../docs/logo.png", "public/logo.png");
copyFileSync("../docs/logo-180.png", "public/logo-180.png");
