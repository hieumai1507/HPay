import type { ReactNode } from 'react';

export type BadgeTone = 'success' | 'warning' | 'danger' | 'info' | 'neutral';

const toneClasses: Record<BadgeTone, string> = {
  success: 'bg-emerald-50 text-emerald-700 border-emerald-200',
  warning: 'bg-amber-50 text-amber-700 border-amber-200',
  danger: 'bg-rose-50 text-rose-700 border-rose-200',
  info: 'bg-cyan-50 text-cyan-700 border-cyan-200',
  neutral: 'bg-slate-100 text-slate-600 border-slate-200',
};

export interface StatusStyle {
  tone: BadgeTone;
  label: string;
}

/**
 * A badge for a status value, looked up in the page's own table. A status the table does not know
 * shows `fallback` when given, otherwise the raw value in the neutral tone.
 */
export function StatusBadge({
  status,
  styles,
  fallback,
}: {
  status: string;
  styles: Record<string, StatusStyle>;
  fallback?: StatusStyle;
}) {
  const style = Object.hasOwn(styles, status) ? styles[status] : (fallback ?? { tone: 'neutral', label: status });
  return <Badge tone={style.tone}>{style.label}</Badge>;
}

export function Badge({ tone = 'neutral', children }: { tone?: BadgeTone; children: ReactNode }) {
  return (
    <span
      className={`inline-flex items-center px-2.5 py-0.5 rounded-full text-xs font-bold whitespace-nowrap border ${toneClasses[tone]}`}
    >
      {children}
    </span>
  );
}
