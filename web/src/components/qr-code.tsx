import { useMemo } from "react";
import { encode } from "uqr";
import { cn } from "../lib/utils";

const DEFAULT_QUIET_ZONE_MODULES = 4;

// Encodes text into a single merged SVG path so adjacent dark modules avoid hairline seams.
function buildQrSvgData(value: string, border: number): { size: number; path: string } | null {
  if (!value) return null;
  try {
    const qr = encode(value, { ecc: "M", border });
    const commands: string[] = [];
    for (let y = 0; y < qr.size; y++) {
      const row = qr.data[y];
      if (!row) continue;
      let x = 0;
      while (x < qr.size) {
        if (!row[x]) {
          x++;
          continue;
        }
        const start = x;
        while (x < qr.size && row[x]) {
          x++;
        }
        const width = x - start;
        commands.push(`M${start} ${y}h${width}v1h-${width}z`);
      }
    }
    return { size: qr.size, path: commands.join("") };
  } catch {
    return null;
  }
}

export function QrCodeSvg({
  value,
  label,
  border = DEFAULT_QUIET_ZONE_MODULES,
  className,
}: {
  value: string;
  label: string;
  border?: number;
  className?: string;
}) {
  const safeBorder = Math.max(border, DEFAULT_QUIET_ZONE_MODULES);
  const qr = useMemo(() => buildQrSvgData(value, safeBorder), [value, safeBorder]);
  if (!qr) return null;

  return (
    <div
      className={cn(
        "inline-flex shrink-0 items-center justify-center rounded-lg border border-black/10 bg-white p-3 text-black shadow-xs",
        className,
      )}
    >
      <svg
        role="img"
        aria-label={label}
        viewBox={`0 0 ${qr.size} ${qr.size}`}
        width={176}
        height={176}
        shapeRendering="crispEdges"
        className="block size-[168px] max-w-full sm:size-[176px]"
      >
        <rect width={qr.size} height={qr.size} fill="white" />
        <path d={qr.path} fill="currentColor" />
      </svg>
    </div>
  );
}
