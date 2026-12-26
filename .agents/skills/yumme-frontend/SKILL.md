---
name: yumme-frontend
description: 在 Yumme 中制作或评审 Web 页面、组件、交互、界面文案、前端技术选型或交互原型时使用。
---

# Yumme 前端与原型约定

## 视觉方向

- 与官网（`yumme-website`）保持统一视觉语言：默认深色（Cool Slate / Deep Graphite 画布 `#0b0d10` + Signal Emerald 祖母绿 `#10b981` 主强调色），同时提供浅色（Cool Mineral Paper `#f4f5f7` + Deep Emerald `#059669`）与跟随系统三态切换（偏好存储于 `localStorage["yumme:theme"]`，由符合严格 `script-src 'self'` CSP 的静态脚本 `/theme-init.js` 零闪烁初始化）；优先保证字号、对比度、信息层级和专业控制台体验，全部色彩经语义 CSS 变量表达。
- 品牌标识统一复用官网 Y 形节点拓扑图 SVG `BrandLogo` 与 `favicon.svg`；字体采用本地打包的 `@fontsource/ibm-plex-sans` + `@fontsource/jetbrains-mono` latin 子集（中文回退系统无衬线字体），不外链 Google Fonts。

## 前端技术选型

- 正式前端以现有 `web/` 的 React 19 + TypeScript + Vite SPA 为基础（Go 嵌入或静态托管），不为后台引入 Node SSR 服务。
- 样式固定使用 Tailwind CSS 4（官方 Vite 插件）+ CSS 语义变量，不写入硬编码色值；主题切换通过替换变量实现。
- 组件使用 shadcn/ui（Radix 系 primitive），按需引入、源码入库；图标统一 Lucide React，图表用 shadcn Chart + Recharts，不自研图表引擎。
- 路由 / 服务端状态 / 表格 / 表单分别用 TanStack Router、Query（+ Connect 适配）、Table、Form + Zod；不并装 React Hook Form，不引入 Redux/Zustand。
- 验证保留 Vitest/Testing Library，并用 Playwright 覆盖跨页流程与响应式。完整表格、版本锁定与边界说明见 [前端设计](../../../docs/technical.md#7-前端技术选型)。
- 现状：`web/` 已按上述选型落地（Tailwind 4 + shadcn 组件源码在 `web/src/components/ui/`），正式入口为 `web/index.html`；新增 UI 继续按选型实施，组件优先从 shadcn registry 取源码。

## 页面制作

- 制作或改造页面、组件等 UI 前先加载 `ui-ux-pro-max` skill（pi 用 `/skill:ui-ux-pro-max`，Codex 靠 skill 描述自动触发），按其流程查样式、配色、字体、图表和交互规则，再动手实现。
- 检索入口：`python3 ~/.agents/skills/ui-ux-pro-max/scripts/search.py "<关键词>" --domain style|color|typography|chart|ux|icons|landing`，按框架加 `--stack shadcn|html-tailwind|react`（本项目以 `shadcn` 与 `html-tailwind` 为准），整体设计系统用 `--design-system -p "<应用名>"`。
- 该 skill 的产出只是设计建议，不直接照搬默认结果；与本文件“视觉方向”冲突时，以本文件为准（默认深色 + 深色 / 浅色 / 跟随系统三态切换的 Signal Emerald 语义色板）。需要组件时优先从 shadcn registry 取源码（官方 skill / MCP），不要手写替代现有的 shadcn 组件。
- skill 只用全局安装的 `~/.agents/skills/ui-ux-pro-max`，不要用 `uipro init` 在仓库内生成 `.codex/skills`、`.claude/skills` 等本地副本，避免同名版本冲突。

## 界面文案与多语言

- 多语言扩展：第一版界面中文直出，不引入 i18n 运行时或语言切换入口；新增文案集中放置、避免与逻辑拼接组合（为后续抽取消息目录预留），错误消息与提示语保持完整句子，多语言落地时另立设计再做。

## 表单与即时校验规范

- **必填红星标识**：所有必填字段的标签旁必须紧跟红色星号 `<span className="ml-0.5 text-destructive" aria-hidden="true">*</span>`（`DataForm` 根据 `required: true` 自动渲染；星号放在 `<Label>` 外侧的同行容器内，确保无障碍名称与 `getByLabelText` 匹配原始标签文案）；选填字段严禁加星号，可在占位符或辅助说明中标注“选填”。
- **失焦即时校验与可访问反馈**：所有表单字段（`<Input>`、`<Textarea>`、`<Select>` 及多选分组）必须在失焦（`onBlur`；下拉框在选值或关闭弹层时）立即校验，在字段正下方以 `text-destructive` + `role="alert"` 展示错误文案，同时在控件上设置 `aria-invalid="true"` 与 `aria-describedby` 关联错误节点以呈现红框；用户编辑或修正内容后须即时更新或清除错误提示。
- **清晰可执行的中文报错**：严禁仅使用泛化的「请填写此项」或仅依赖提交后的底部/顶部 Toast 报错。报错必须明确指出字段名称、格式或范围限制及修复方向（例如「请填写环境名称（1～64 个字符）」「默认根域名不能包含协议头（如 https://）或路径，请仅填写域名本身」）。
- **提交与聚焦**：`DataForm` 字段应显式传入 `required: true` 及带字段语义的 Zod 校验规则；自定义表单需维护 `touched` 与逐字段错误映射，提交校验未通过时标记全部字段为已触达并将焦点移至首个 `aria-invalid="true"` 控件。

## 原型交付

- 只交付可交互的原型网页，不生成或保留原型截图；文档直接链接网页。
- 如为自身检查临时截图，查看后立即删除，不作为交付文件保留。
