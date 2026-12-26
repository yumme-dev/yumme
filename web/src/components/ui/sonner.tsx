import { Toaster as Sonner, type ToasterProps } from "sonner"
import { useTheme } from "../../lib/theme"

export function Toaster(props: ToasterProps) {
  // Follow the live console theme (dark / light / auto) instead of a
  // hard-coded light palette so toasts always match the active surfaces.
  const { resolved } = useTheme()
  return (
    <Sonner
      theme={resolved}
      position="top-right"
      offset={{ top: 64 }}
      mobileOffset={{ top: 64 }}
      closeButton
      toastOptions={{
        classNames: {
          toast: "group rounded-lg border bg-card text-foreground shadow-md text-sm",
          description: "text-xs text-muted-foreground",
          actionButton: "bg-primary text-primary-foreground",
          cancelButton: "bg-muted text-muted-foreground",
          success: "border-success-border bg-success-surface text-success",
          error: "border-danger-border bg-danger-surface text-destructive",
          warning: "border-warning-border bg-warning-surface text-warning",
          info: "border-info-border bg-info-surface text-info",
        },
      }}
      {...props}
    />
  )
}
