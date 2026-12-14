import { CircleHelp } from "lucide-react";
import { useState } from "react";
import { Popover } from "../table/Popover.tsx";
import { cx } from "./ui.tsx";

// A help icon whose text shows at once on hover, unlike a title's delayed tooltip, and stays open
// on click until you click elsewhere or press Escape.
export function HelpTip({ text, label, className }: { text: string; label?: string; className?: string }) {
  const [anchor, setAnchor] = useState<HTMLElement>();
  const [pinned, setPinned] = useState(false);
  const close = () => {
    setAnchor(undefined);
    setPinned(false);
  };
  return (
    <>
      <button
        type="button"
        aria-label={label ? `About ${label}` : "Help"}
        className={cx("inline-flex shrink-0 align-[-2px] text-faint hover:text-ink", pinned && "text-info", className)}
        onMouseEnter={(e) => setAnchor(e.currentTarget)}
        onMouseLeave={() => !pinned && setAnchor(undefined)}
        onFocus={(e) => setAnchor(e.currentTarget)}
        onBlur={() => !pinned && setAnchor(undefined)}
        onClick={(e) => {
          e.stopPropagation();
          if (pinned) close();
          else {
            setAnchor(e.currentTarget);
            setPinned(true);
          }
        }}
      >
        <CircleHelp size={11} />
      </button>
      {anchor && (
        <Popover anchor={anchor} onClose={close} width={280}>
          {label && <span className="mb-1 block font-medium text-ink">{label}</span>}
          <span className="block text-[11px] leading-relaxed font-normal tracking-normal text-muted normal-case">{text}</span>
        </Popover>
      )}
    </>
  );
}
