import { useCallback, useEffect, useState, type ReactNode } from 'react';
import { errMsg } from './api';

/** 載入資料的共用 hook：回傳 data / loading / error / reload。 */
export function useLoad<T>(loader: () => Promise<T>, deps: unknown[] = []) {
  const [data, setData] = useState<T | null>(null);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  // eslint-disable-next-line react-hooks/exhaustive-deps
  const reload = useCallback(async () => {
    setLoading(true);
    setError('');
    try {
      setData(await loader());
    } catch (e) {
      setError(errMsg(e));
    } finally {
      setLoading(false);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, deps);
  useEffect(() => {
    void reload();
  }, [reload]);
  return { data, loading, error, reload, setData };
}

export function PageHead({ title, desc, actions }: { title: string; desc?: string; actions?: ReactNode }) {
  return (
    <div className="page-head">
      <div>
        <h1>{title}</h1>
        {desc && <p className="muted">{desc}</p>}
      </div>
      {actions && <div className="page-actions">{actions}</div>}
    </div>
  );
}

export function ErrorBox({ message }: { message: string }) {
  if (!message) return null;
  return <div className="alert alert-error">{message}</div>;
}

export function OkBox({ message }: { message: string }) {
  if (!message) return null;
  return <div className="alert alert-ok">{message}</div>;
}

export function Loading({ text = '載入中…' }: { text?: string }) {
  return <div className="empty">{text}</div>;
}

export function Empty({ text }: { text: string }) {
  return <div className="empty">{text}</div>;
}

export function Badge({ tone, children }: { tone?: 'ok' | 'warn' | 'err' | 'muted' | 'info'; children: ReactNode }) {
  return <span className={`badge badge-${tone ?? 'muted'}`}>{children}</span>;
}

export function statusTone(status: string): 'ok' | 'warn' | 'err' | 'muted' | 'info' {
  const s = (status || '').toLowerCase();
  if (['running', 'online', 'done', 'approved', 'success', 'ok', 'confirmed', 'completed', 'active'].includes(s)) return 'ok';
  if (['pending', 'waiting', 'starting', 'connecting'].includes(s)) return 'warn';
  if (['error', 'failed', 'rejected', 'stopped_error'].includes(s)) return 'err';
  return 'muted';
}

export function Field({ label, hint, children }: { label: string; hint?: string; children: ReactNode }) {
  return (
    <label className="field">
      <span className="field-label">{label}</span>
      {children}
      {hint && <span className="field-hint">{hint}</span>}
    </label>
  );
}

export function Toggle({
  checked,
  onChange,
  label,
}: {
  checked: boolean;
  onChange: (v: boolean) => void;
  label?: string;
}) {
  return (
    <label className="toggle">
      <input type="checkbox" checked={checked} onChange={(e) => onChange(e.target.checked)} />
      <span className="toggle-track" />
      {label && <span>{label}</span>}
    </label>
  );
}

export function Modal({
  title,
  onClose,
  children,
  wide,
}: {
  title: string;
  onClose: () => void;
  children: ReactNode;
  wide?: boolean;
}) {
  useEffect(() => {
    const h = (e: KeyboardEvent) => {
      if (e.key === 'Escape') onClose();
    };
    window.addEventListener('keydown', h);
    return () => window.removeEventListener('keydown', h);
  }, [onClose]);
  return (
    <div className="modal-backdrop" onClick={onClose}>
      <div className={`modal${wide ? ' modal-wide' : ''}`} onClick={(e) => e.stopPropagation()}>
        <div className="modal-head">
          <h2>{title}</h2>
          <button className="btn btn-ghost btn-sm" onClick={onClose} aria-label="關閉">
            ✕
          </button>
        </div>
        <div className="modal-body">{children}</div>
      </div>
    </div>
  );
}

export function fmtTime(v: string | null | undefined): string {
  if (!v) return '—';
  const d = new Date(v);
  if (Number.isNaN(d.getTime()) || d.getFullYear() <= 1) return '—';
  return d.toLocaleString('zh-TW', { hour12: false });
}

export function fmtNum(v: number | string | null | undefined): string {
  if (v === null || v === undefined || v === '') return '—';
  const n = typeof v === 'number' ? v : Number(v);
  return Number.isNaN(n) ? String(v) : n.toLocaleString('zh-TW');
}

/** Formats a 0..1 ratio as a percentage with one decimal (e.g. 62.5%). */
export function fmtPct(v: number | null | undefined): string {
  if (v === null || v === undefined || Number.isNaN(Number(v))) return '—';
  return `${(Number(v) * 100).toFixed(1)}%`;
}

export function confirmDelete(name: string): boolean {
  return window.confirm(`確定要刪除「${name}」嗎？此動作無法復原。`);
}
