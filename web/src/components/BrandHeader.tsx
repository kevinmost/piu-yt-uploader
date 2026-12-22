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
      <div className="flex h-11 w-11 shrink-0 items-center justify-center rounded-xl border border-indigo-400/30 bg-indigo-500/15 shadow-inner shadow-indigo-500/10">
        <svg viewBox="0 0 28 28" width="24" height="24" aria-hidden="true" fill="none">
          <rect x="4" y="3" width="20" height="22" rx="4" stroke="#a5b4fc" strokeWidth="2" />
          <rect x="7" y="6.5" width="14" height="9" rx="2" fill="#1e2740" stroke="#818cf8" strokeWidth="1.5" />
          <path d="M12.5 9.2L16.2 11L12.5 12.8V9.2Z" fill="#34d399" />
          <circle cx="10" cy="19.5" r="1.6" fill="#a5b4fc" />
          <rect x="14" y="18.2" width="6" height="2.6" rx="1.3" fill="#6366f1" />
        </svg>
      </div>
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
