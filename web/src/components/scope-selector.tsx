import { useMemo, useState } from "react";
import { ChevronDown, ChevronRight } from "lucide-react";
import { Notice } from "./console-kit";
import { Badge } from "./ui/badge";
import { Button } from "./ui/button";
import { Checkbox } from "./ui/checkbox";
import {
  SCOPE_GROUPS,
  SCOPE_PRESETS,
  canonicalizeScopes,
  expandScopes,
  hasHighRiskScopes,
  hasSensitiveScopes,
  isPlatformScope,
  isReadOnlyScopes,
  satisfies,
} from "../lib/scopes";

export type ScopeSelectorProps = {
  value: string[];
  onChange: (next: string[]) => void;
  allowedScopes?: string[];
  showPlatform?: boolean;
  allowEmpty?: boolean;
  disabled?: boolean;
  error?: string;
};

export function ScopeSelector({
  value,
  onChange,
  allowedScopes,
  showPlatform = false,
  allowEmpty = false,
  disabled = false,
  error,
}: ScopeSelectorProps) {
  const visibleGroups = useMemo(
    () =>
      SCOPE_GROUPS.filter((group) => showPlatform || group.parent !== "platform")
        .map((group) => ({
          ...group,
          children: group.children.filter((child) => !allowedScopes || satisfies(allowedScopes, child.code)),
        }))
        .filter((group) => group.children.length > 0),
    [allowedScopes, showPlatform],
  );

  const allowedLeaves = useMemo(
    () => visibleGroups.flatMap((group) => group.children.map((child) => child.code)),
    [visibleGroups],
  );

  const selectedLeaves = useMemo(() => {
    const allowedSet = new Set(allowedLeaves);
    return new Set(expandScopes(value).filter((leaf) => allowedSet.has(leaf)));
  }, [allowedLeaves, value]);

  const [expanded, setExpanded] = useState<Record<string, boolean>>({
    workspace: true,
    app: true,
    platform: showPlatform && allowedLeaves.some(isPlatformScope),
  });

  const commitLeaves = (leaves: Iterable<string>) => {
    onChange(canonicalizeScopes([...leaves]));
  };

  const toggleGroupExpand = (parent: string) => {
    setExpanded((prev) => ({ ...prev, [parent]: !prev[parent] }));
  };

  const toggleParent = (childCodes: string[], checked: boolean) => {
    const next = new Set(selectedLeaves);
    for (const code of childCodes) {
      if (checked) next.add(code);
      else next.delete(code);
    }
    commitLeaves(next);
  };

  const toggleChild = (code: string, checked: boolean) => {
    const next = new Set(selectedLeaves);
    if (checked) next.add(code);
    else next.delete(code);
    commitLeaves(next);
  };

  const applyPreset = (presetScopes: readonly string[]) => {
    const allowedSet = new Set(allowedLeaves);
    const leaves = expandScopes([...presetScopes]).filter((leaf) => allowedSet.has(leaf));
    if (leaves.length > 0) commitLeaves(leaves);
  };

  const readOnlyAllowed = allowedLeaves.filter((leaf) => leaf.endsWith(":read"));
  const canonicalCurrent = canonicalizeScopes([...selectedLeaves]);

  return (
    <div className="space-y-3" role="group" aria-label="权限范围选择">
      <div className="flex flex-wrap items-center gap-1.5">
        {SCOPE_PRESETS.filter((preset) => preset.id !== "all" || (showPlatform && allowedLeaves.some(isPlatformScope))).map(
          (preset) => {
            const allowedSet = new Set(allowedLeaves);
            const targetLeaves = expandScopes([...preset.scopes]).filter((leaf) => allowedSet.has(leaf));
            if (targetLeaves.length === 0) return null;
            const active =
              targetLeaves.length === selectedLeaves.size && targetLeaves.every((leaf) => selectedLeaves.has(leaf));
            return (
              <Button
                key={preset.id}
                type="button"
                size="sm"
                variant={active ? "secondary" : "outline"}
                aria-pressed={active}
                disabled={disabled}
                className="h-7 px-2.5 text-xs"
                onClick={() => applyPreset(preset.scopes)}
              >
                {preset.label}
              </Button>
            );
          },
        )}
        <span className="mx-1 hidden h-4 w-px bg-border sm:inline-block" aria-hidden="true" />
        <Button
          type="button"
          size="sm"
          variant="ghost"
          disabled={disabled || allowedLeaves.length === 0}
          className="h-7 px-2 text-xs text-muted-foreground"
          onClick={() => commitLeaves(allowedLeaves)}
        >
          全选可选
        </Button>
        {readOnlyAllowed.length > 0 && (
          <Button
            type="button"
            size="sm"
            variant="ghost"
            disabled={disabled}
            className="h-7 px-2 text-xs text-muted-foreground"
            onClick={() => commitLeaves(readOnlyAllowed)}
          >
            仅只读
          </Button>
        )}
        {allowEmpty && (
          <Button
            type="button"
            size="sm"
            variant="ghost"
            disabled={disabled || selectedLeaves.size === 0}
            className="h-7 px-2 text-xs text-muted-foreground"
            onClick={() => onChange([])}
          >
            清空
          </Button>
        )}
      </div>

      <div className="space-y-2">
        {visibleGroups.map((group) => {
          const childCodes = group.children.map((child) => child.code);
          const selectedCount = childCodes.filter((code) => selectedLeaves.has(code)).length;
          const allChecked = selectedCount === childCodes.length && childCodes.length > 0;
          const someChecked = selectedCount > 0 && selectedCount < childCodes.length;
          const isOpen = expanded[group.parent] ?? true;
          return (
            <section key={group.parent} className="overflow-hidden rounded-lg border bg-card">
              <div className="flex flex-wrap items-center justify-between gap-2 bg-surface-subtle/60 px-3 py-2.5">
                <div className="flex min-w-0 flex-1 items-center gap-2.5">
                  <Checkbox
                    aria-label={`${group.title}全部权限（${group.parent}）`}
                    checked={allChecked}
                    indeterminate={someChecked}
                    disabled={disabled}
                    onChange={(event) => toggleParent(childCodes, event.target.checked)}
                  />
                  <div className="min-w-0 flex-1">
                    <div className="flex flex-wrap items-center gap-1.5">
                      <span className="text-sm font-medium">{group.title}</span>
                      <code className="inline-code text-[11px]">{group.parent}</code>
                      <Badge variant="outline" className="text-[11px]">
                        {selectedCount}/{childCodes.length}
                      </Badge>
                    </div>
                    <p className="mt-0.5 text-xs text-muted-foreground">{group.description}</p>
                  </div>
                </div>
                <Button
                  type="button"
                  size="sm"
                  variant="ghost"
                  className="h-7 shrink-0 px-2 text-xs text-muted-foreground"
                  aria-expanded={isOpen}
                  aria-label={`${isOpen ? "收起" : "展开"}${group.title}子权限`}
                  onClick={() => toggleGroupExpand(group.parent)}
                >
                  {isOpen ? <ChevronDown className="size-3.5" /> : <ChevronRight className="size-3.5" />}
                  {isOpen ? "收起" : "展开"}
                </Button>
              </div>
              {isOpen && (
                <div className="divide-y border-t">
                  {group.children.map((child) => {
                    const checked = selectedLeaves.has(child.code);
                    return (
                      <label
                        key={child.code}
                        className="flex cursor-pointer items-start gap-2.5 px-3 py-2.5 pl-8 transition-colors hover:bg-surface-subtle/40"
                      >
                        <Checkbox
                          aria-label={`${child.title}（${child.code}）`}
                          checked={checked}
                          disabled={disabled}
                          className="mt-0.5"
                          onChange={(event) => toggleChild(child.code, event.target.checked)}
                        />
                        <div className="min-w-0 flex-1">
                          <div className="flex flex-wrap items-center gap-1.5">
                            <span className="text-sm font-medium">{child.title}</span>
                            <code className="inline-code text-[11px]">{child.code}</code>
                            {child.risk === "sensitive" && <Badge variant="warning">敏感</Badge>}
                            {child.risk === "high" && <Badge variant="destructive">高危</Badge>}
                          </div>
                          <p className="mt-0.5 text-xs text-muted-foreground">{child.description}</p>
                        </div>
                      </label>
                    );
                  })}
                </div>
              )}
            </section>
          );
        })}
      </div>

      {canonicalCurrent.length === 0 ? (
        <p className="text-xs text-muted-foreground">
          {allowEmpty ? "未选择任何业务权限（客户端将无法请求业务权限）。" : "请至少选择一项权限。"}
        </p>
      ) : isReadOnlyScopes(canonicalCurrent) ? (
        <p className="text-xs text-muted-foreground">
          当前仅含只读权限（<code className="inline-code text-[11px]">{canonicalCurrent.join(" ")}</code>）：不会修改资源或读取密钥明文。
        </p>
      ) : hasHighRiskScopes(canonicalCurrent) ? (
        <Notice tone="warning">
          已包含高危权限（<code className="inline-code text-[11px]">{canonicalCurrent.join(" ")}</code>）：可删除应用/持久卷或执行全局平台管理操作，请仅授权给可信工具。
        </Notice>
      ) : hasSensitiveScopes(canonicalCurrent) ? (
        <Notice tone="warning">
          已包含敏感权限（<code className="inline-code text-[11px]">{canonicalCurrent.join(" ")}</code>）：可读取连接凭据明文、下载备份或打开容器终端。
        </Notice>
      ) : (
        <p className="text-xs text-muted-foreground">
          已选择权限（<code className="inline-code text-[11px]">{canonicalCurrent.join(" ")}</code>）。实际权限始终受账户当前角色限制，授权父权限自动包含全部子权限。
        </p>
      )}

      {error && (
        <p role="alert" className="text-xs text-destructive">
          {error}
        </p>
      )}
    </div>
  );
}
