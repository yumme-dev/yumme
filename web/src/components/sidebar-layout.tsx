import { useState, type ReactNode } from "react";
import { Link } from "@tanstack/react-router";
import { ChevronDown, type LucideIcon } from "lucide-react";
import { cn } from "../lib/utils";
import { Button } from "./ui/button";

export type SidebarNavItem = {
  to: string;
  params?: Record<string, string>;
  label: string;
  icon?: LucideIcon;
  active?: boolean;
  exact?: boolean;
};

export type SidebarNavGroup = {
  title?: string;
  items: SidebarNavItem[];
};

// Desktop 208px grouped sidebar with a responsive mobile navigator: small flat
// lists stay inline as wrapping pills, while larger grouped menus (e.g. global
// admin) collapse behind a group-preserving toggle to avoid eating mobile fold space.
export function SidebarLayout({
  groups,
  navLabel,
  children,
  header,
}: {
  groups: SidebarNavGroup[];
  navLabel: string;
  children: ReactNode;
  header?: ReactNode;
}) {
  const flatItems = groups.flatMap((group) => group.items);
  const useCollapsibleMobile = groups.length > 1 || flatItems.length > 5;
  const [mobileOpen, setMobileOpen] = useState(false);
  const activeItem = flatItems.find((item) => item.active) ?? flatItems[0];
  const activeGroup = groups.find((group) => group.items.some((item) => item.active));
  const ActiveIcon = activeItem?.icon;

  return (
    <div className="page">
      {header}
      <nav aria-label={`${navLabel}（移动导航）`} className="mb-5 lg:hidden">
        {useCollapsibleMobile ? (
          <div className="space-y-2">
            <Button
              type="button"
              variant="outline"
              aria-expanded={mobileOpen}
              onClick={() => setMobileOpen((prev) => !prev)}
              className="flex h-10 w-full items-center justify-between gap-2 px-3 text-sm font-medium"
            >
              <span className="flex min-w-0 items-center gap-2">
                {ActiveIcon && <ActiveIcon className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />}
                {activeGroup?.title && (
                  <span className="shrink-0 text-xs font-normal text-muted-foreground">{activeGroup.title} /</span>
                )}
                <span className="truncate">{activeItem?.label ?? navLabel}</span>
              </span>
              <ChevronDown
                className={cn("size-4 shrink-0 text-muted-foreground transition-transform", mobileOpen && "rotate-180")}
                aria-hidden="true"
              />
            </Button>
            {mobileOpen && (
              <div className="space-y-3 rounded-lg border bg-card p-3 shadow-xs">
                {groups.map((group, index) => (
                  <div key={group.title ?? index} className="space-y-1.5">
                    {group.title && (
                      <p className="px-1 text-[11px] font-semibold tracking-wider text-muted-foreground">
                        {group.title}
                      </p>
                    )}
                    <div className="flex flex-wrap gap-1.5">
                      {group.items.map((item) => {
                        const Icon = item.icon;
                        return (
                          <Link
                            key={item.to}
                            to={item.to as never}
                            params={item.params as never}
                            activeOptions={item.exact ? { exact: true } : undefined}
                            aria-current={item.active ? "page" : undefined}
                            onClick={() => setMobileOpen(false)}
                            className={cn(
                              "inline-flex h-8 shrink-0 items-center gap-1.5 rounded-md border px-2.5 text-xs font-medium transition-colors",
                              item.active
                                ? "border-brand-border bg-brand-soft text-foreground"
                                : "border-transparent bg-surface-subtle text-muted-foreground hover:text-foreground",
                            )}
                          >
                            {Icon && <Icon className="size-3.5 shrink-0" aria-hidden="true" />}
                            <span>{item.label}</span>
                          </Link>
                        );
                      })}
                    </div>
                  </div>
                ))}
              </div>
            )}
          </div>
        ) : (
          <div className="segmented-nav flex w-full">
            {flatItems.map((item) => {
              const Icon = item.icon;
              return (
                <Link
                  key={item.to}
                  to={item.to as never}
                  params={item.params as never}
                  activeOptions={item.exact ? { exact: true } : undefined}
                  aria-current={item.active ? "page" : undefined}
                >
                  {Icon && <Icon className="size-3.5 shrink-0" aria-hidden="true" />}
                  <span>{item.label}</span>
                </Link>
              );
            })}
          </div>
        )}
      </nav>
      <div className="grid items-start gap-6 lg:grid-cols-[208px_minmax(0,1fr)] lg:gap-8">
        <aside className="hidden lg:sticky lg:top-20 lg:block">
          <nav aria-label={navLabel} className="space-y-5">
            {groups.map((group, index) => (
              <div key={group.title ?? index} className="space-y-1">
                {group.title && (
                  <p className="px-2.5 pb-1 text-[11px] font-semibold tracking-wider text-muted-foreground">
                    {group.title}
                  </p>
                )}
                {group.items.map((item) => {
                  const Icon = item.icon;
                  return (
                    <Link
                      key={item.to}
                      to={item.to as never}
                      params={item.params as never}
                      activeOptions={item.exact ? { exact: true } : undefined}
                      aria-current={item.active ? "page" : undefined}
                      className={cn(
                        "flex items-center gap-2.5 rounded-md px-2.5 py-2 text-sm font-medium transition-colors",
                        item.active
                          ? "bg-accent text-foreground"
                          : "text-muted-foreground hover:bg-accent/60 hover:text-foreground",
                      )}
                    >
                      {Icon && <Icon className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />}
                      <span className="truncate">{item.label}</span>
                    </Link>
                  );
                })}
              </div>
            ))}
          </nav>
        </aside>
        <div className="min-w-0">{children}</div>
      </div>
    </div>
  );
}
