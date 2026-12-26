import { render, screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import {
  CLI_RELEASES_URL,
  CliInstallCommandBlock,
  cliInstallCommand,
  cliLoginCommand,
} from "./cli-install-hint";

describe("cli-install-hint", () => {
  it("renders the short install script command and GitHub Releases link", () => {
    render(<CliInstallCommandBlock origin="https://console.example.com" />);

    expect(screen.getByText("安装 CLI（macOS / Linux，amd64 / arm64）")).toBeTruthy();
    expect(screen.getByText("curl -fsSL https://console.example.com/install-cli.sh | sh")).toBeTruthy();

    const link = screen.getByRole("link", { name: /GitHub Releases 下载/ });
    expect(link.getAttribute("href")).toBe(CLI_RELEASES_URL);
    expect(link.getAttribute("target")).toBe("_blank");
    expect(screen.getByRole("button", { name: "复制CLI 安装命令" })).toBeTruthy();
  });

  it("formats install and auth login commands with the given origin or placeholder", () => {
    expect(cliInstallCommand("https://console.example.com/")).toBe("curl -fsSL https://console.example.com/install-cli.sh | sh");
    expect(cliInstallCommand("")).toBe("curl -fsSL https://your-yumme-host/install-cli.sh | sh");
    expect(cliLoginCommand("https://console.example.com")).toBe("yumme auth login --server https://console.example.com");
    expect(cliLoginCommand("")).toBe("yumme auth login --server https://your-yumme-host");
  });
});
