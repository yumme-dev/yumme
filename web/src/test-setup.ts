import { configure } from "@testing-library/react";

// Lazy-loaded TanStack Router routes (e.g. DeploymentsPage with recharts/xterm)
// can take slightly over Testing Library's default 1000ms asyncUtilTimeout on
// heavily loaded 2-core CI runners when 15 Vitest workers import concurrently.
configure({ asyncUtilTimeout: 5000 });

// jsdom 环境未内置 ResizeObserver 与 Pointer Capture API；Radix Switch / Select 等组件会调用这些方法。
if (typeof globalThis.ResizeObserver === "undefined") {
  globalThis.ResizeObserver = class ResizeObserver {
    observe() {}
    unobserve() {}
    disconnect() {}
  };
}

if (typeof Element !== "undefined") {
  Element.prototype.hasPointerCapture ??= () => false;
  Element.prototype.setPointerCapture ??= () => {};
  Element.prototype.releasePointerCapture ??= () => {};
  Element.prototype.scrollIntoView ??= () => {};
}
