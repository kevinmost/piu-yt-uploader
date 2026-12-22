import type { ReactNode } from "react";

interface BrandHeaderProps {
  title?: string;
  subtitle?: string;
  href?: string;
  action?: ReactNode;
}

export function BrandHeader({
  title = "Stream Cab",
  subtitle = "Preview replays & upload straight to YouTube",
  href,
  action,
}: BrandHeaderProps) {
  const brandInner = (
    <div className="flex items-center gap-3.5 min-w-0">
      <img
        src="/static/favicon.svg"
        alt=""
        width={44}
        height={44}
        aria-hidden="true"
        className="h-11 w-11 shrink-0 rounded-xl shadow-inner shadow-indigo-500/15"
      />
      <div className="min-w-0">
        <h1 className="truncate text-xl font-bold tracking-tight text-ink">{title}</h1>
        {subtitle ? <p className="truncate text-sm text-muted">{subtitle}</p> : null}
      </div>
    </div>
  );

  return (
    <header className="mb-5 flex items-center justify-between gap-4">
      {href ? (
        <a href={href} className="min-w-0 rounded-xl transition hover:opacity-90">
          {brandInner}
        </a>
      ) : (
        brandInner
      )}
      {action ? <div className="shrink-0">{action}</div> : null}
    </header>
  );
}
