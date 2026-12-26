import { Check, Monitor, Moon, Sun, type LucideIcon } from "lucide-react";
import { useTheme, type ThemePref } from "../lib/theme";
import { cn } from "../lib/utils";
import { Button } from "./ui/button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "./ui/dropdown-menu";

const PREF_META: Record<ThemePref, { label: string; Icon: LucideIcon }> = {
  dark: { label: "深色", Icon: Moon },
  light: { label: "浅色", Icon: Sun },
  auto: { label: "跟随系统", Icon: Monitor },
};

const PREF_ORDER: ThemePref[] = ["dark", "light", "auto"];

/**
 * Three-state theme menu (dark / light / auto) with an explicit checkmark for
 * the active choice so switching between light and system mode always gives
 * clear feedback. `size-8!` wins the cascade over `size="icon"` (h-9 w-9) to
 * keep the trigger aligned with the topbar's 32px action height.
 */
export function ThemeToggle({ className }: { className?: string }) {
  const { pref, setPref } = useTheme();
  const { label, Icon } = PREF_META[pref];
  const title = `切换主题（当前：${label}）`;
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button
          type="button"
          variant="outline"
          size="icon"
          className={cn("size-8!", className)}
          aria-label={title}
          title={title}
        >
          <Icon className="size-3.5" aria-hidden="true" />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="w-40">
        <DropdownMenuLabel className="text-xs font-medium text-muted-foreground">外观主题</DropdownMenuLabel>
        <DropdownMenuSeparator />
        {PREF_ORDER.map((option) => {
          const OptionIcon = PREF_META[option].Icon;
          const active = pref === option;
          return (
            <DropdownMenuItem
              key={option}
              onSelect={() => setPref(option)}
              className="flex items-center justify-between gap-2"
            >
              <span className="flex items-center gap-2">
                <OptionIcon className="size-3.5" aria-hidden="true" />
                <span>{PREF_META[option].label}</span>
              </span>
              {active && <Check className="size-3.5 shrink-0 text-primary" aria-hidden="true" />}
            </DropdownMenuItem>
          );
        })}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}
