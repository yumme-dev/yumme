import * as React from "react"
import { Check, Minus } from "lucide-react"

import { cn } from "../../lib/utils"

type CheckboxProps = React.ComponentProps<"input"> & {
  indeterminate?: boolean
}

// Built on a native checkbox (peer sr-only) to preserve form, screen-reader, and test selector compatibility.
const Checkbox = React.forwardRef<HTMLInputElement, CheckboxProps>(
  ({ className, indeterminate = false, checked, ...props }, ref) => {
    const innerRef = React.useRef<HTMLInputElement | null>(null)
    React.useEffect(() => {
      if (innerRef.current) {
        innerRef.current.indeterminate = indeterminate
      }
    }, [indeterminate])
    const setRef = React.useCallback(
      (node: HTMLInputElement | null) => {
        innerRef.current = node
        if (typeof ref === "function") ref(node)
        else if (ref) ref.current = node
      },
      [ref],
    )
    const showMinus = indeterminate && !checked
    return (
      <span className={cn("relative inline-flex size-4 shrink-0 items-center justify-center align-middle", className)}>
        <input
          ref={setRef}
          type="checkbox"
          checked={checked}
          className="peer absolute inset-0 z-10 m-0 size-full cursor-pointer opacity-0 disabled:cursor-not-allowed"
          {...props}
        />
        <span
          aria-hidden="true"
          className={cn(
            "pointer-events-none flex size-4 items-center justify-center rounded-[4px] border border-input bg-card text-primary-foreground shadow-xs transition-colors peer-hover:border-border-strong peer-focus-visible:border-ring peer-focus-visible:ring-2 peer-focus-visible:ring-ring/20 peer-checked:border-primary peer-checked:bg-primary peer-disabled:cursor-not-allowed peer-disabled:opacity-50",
            showMinus && "border-primary bg-primary",
          )}
        >
          {showMinus ? (
            <Minus className="size-3" strokeWidth={3} />
          ) : (
            <Check className={cn("size-3 transition-opacity", checked ? "opacity-100" : "opacity-0 peer-checked:opacity-100")} strokeWidth={3} />
          )}
        </span>
      </span>
    )
  },
)
Checkbox.displayName = "Checkbox"

export { Checkbox }
