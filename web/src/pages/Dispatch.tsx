import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { api, asArray, errMsg } from '../api';
import { Badge, Empty, ErrorBox, Loading, OkBox, PageHead, confirmDelete, fmtNum, fmtTime } from '../ui';

// 調度總覽：durable task registry 的唯讀視圖（取消與 Policy 切換除外）。
// 資料來自 GET /api/dispatch/overview；watchlist / policy 走既有 API。

interface Attention {
  rank: number;
  reason_code: string;
  reason: string;
  since?: string;
  overdue?: boolean;
}

interface DispatchTask {
  id: string;
  parent_task_id?: string;
  job_id?: string;
  account_id: string;
  chat_id: number;
  chat_type?: string;
  sender_name?: string;
  initiator?: string;
  kind: string;
  status: string;
  title: string;
  depth: number;
  read_only: boolean;
  full_access: boolean;
  token_budget: number;
  token_used: number;
  token_used_cursor: number;
  token_used_utility: number;
  iter_budget: number;
  iter_used: number;
  progress_note?: string;
  progress_at?: string;
  lease_until?: string;
  lease_active: boolean;
  attempts: number;
  max_attempts: number;
  cancel_requested: boolean;
  wake_at?: string;
  deadline_at?: string;
  waiting_reason?: string;
  delivered_at?: string;
  delivery_mode?: string;
  outbox_pending: number;
  stage: string;
  attention?: Attention;
  error_class?: string;
  created_at: string;
  started_at?: string;
  finished_at?: string;
  updated_at?: string;
}

interface AccountBudget {
  account_id: string;
  name: string;
  daily_budget: number;
  effective_budget: number;
  budget_source: string;
  used_today: number;
  reserved_active: number;
  foreground_reserve: number;
  background_remaining: number;
}

interface SwitchView {
  value: string;
  effective: boolean | number | string;
  default: boolean | number | string;
}

interface Overview {
  generated_at: string;
  settings: Record<string, SwitchView | string>;
  summary: {
    status_counts: Record<string, number>;
    total: number;
    today: string;
    ledger_tokens: number;
    ledger_by_cat: Record<string, number>;
    accounts: AccountBudget[];
    proactive: { today_count: number; daily_cap: number };
    outbox_pending: number;
    inbox_pending: number;
    stage_counts: Record<string, number>;
    attention_count: number;
  };
  tasks: DispatchTask[];
  attention: DispatchTask[];
  policy_attention?: {
    observe_would_accept_count: number;
    observe_recent: { id: number; detail?: string; created_at: string }[];
    memory_pending_count: number;
    policy?: { version: number; accept_mode: string };
  };
}

interface WatchItem {
  id: string;
  account_id: string;
  chat_id: number;
  title: string;
  prompt: string;
  interval_hours: number;
  enabled: number;
  last_run_at?: string;
  last_task_id?: string;
  created_at: string;
}

interface PolicyVersion {
  version: number;
  accept_mode: string;
  updated_at?: string;
  note?: string;
  is_default: boolean;
}

interface PolicyState {
  current: PolicyVersion;
  history: PolicyVersion[];
}

interface TaskDetail {
  task: DispatchTask;
  goal: string;
  done_criteria: string;
  output_format: string;
  tool_allowlist: string[] | null;
  result_summary: string;
  result_ref: string;
  error_text: string;
  children: { id: string; title: string; kind: string; status: string }[];
  steps: { step_name: string; seq: number; output_summary: string; error_text: string; token_used: number; created_at: string }[];
  events: { from_status: string; to_status: string; kind: string; detail: string; created_at: string }[];
}

const STATUS_LABELS: Record<string, string> = {
  queued: '排隊中',
  running: '執行中',
  waiting_input: '等回覆',
  waiting_approval: '等審批',
  paused: '已暫停',
  done: '已完成',
  failed: '失敗',
  cancelled: '已取消',
};

// Stage：依等待對象推導（後端 dispatch.StageOf，程式確定性推導）。
const STAGE_ORDER = ['waiting_approval', 'waiting_input', 'waiting_budget', 'running', 'queued', 'finished'];
const STAGE_LABELS: Record<string, string> = {
  waiting_approval: '等你核准',
  waiting_input: '等你回覆',
  waiting_budget: '等預算',
  running: '執行中',
  queued: '排隊',
  finished: '已結束',
};

function stageTone(stage: string): 'ok' | 'warn' | 'err' | 'muted' | 'info' {
  switch (stage) {
    case 'waiting_approval':
    case 'waiting_input':
    case 'waiting_budget':
      return 'warn';
    case 'running':
      return 'info';
    case 'finished':
      return 'ok';
    default:
      return 'muted';
  }
}

function StageBadge({ stage }: { stage: string }) {
  if (!stage) return null;
  return <Badge tone={stageTone(stage)}>{STAGE_LABELS[stage] ?? stage}</Badge>;
}

// 已等待多久（since 在未來 = 任務期限，改顯示期限）。
function fmtSince(since: string | undefined, generatedAt: string | undefined): string {
  if (!since) return '';
  const t = new Date(since).getTime();
  const now = generatedAt ? new Date(generatedAt).getTime() : Date.now();
  if (Number.isNaN(t) || Number.isNaN(now)) return '';
  const diffMs = now - t;
  if (diffMs < 0) return `期限 ${fmtTime(since)}`;
  const mins = Math.floor(diffMs / 60000);
  if (mins < 1) return '剛剛';
  if (mins < 60) return `已等 ${mins} 分鐘`;
  const hours = Math.floor(mins / 60);
  if (hours < 24) return `已等 ${hours} 小時${mins % 60 ? ` ${mins % 60} 分` : ''}`;
  return `已等 ${Math.floor(hours / 24)} 天 ${hours % 24} 小時`;
}

const KIND_LABELS: Record<string, string> = {
  subagent: 'Subagent',
  cursor: 'Cursor',
  foreground: '前台',
  routine: '排程',
  handoff: '轉交',
};

const INITIATOR_LABELS: Record<string, string> = {
  operator: '操作者',
  person: '群成員',
  routine: '排程',
  heartbeat: '巡檢',
  dispatch: '調度',
  subagent: 'Subagent',
};

function statusTone(status: string): 'ok' | 'warn' | 'err' | 'muted' | 'info' {
  switch (status) {
    case 'running':
      return 'info';
    case 'waiting_input':
    case 'waiting_approval':
    case 'paused':
      return 'warn';
    case 'done':
      return 'ok';
    case 'failed':
      return 'err';
    default:
      return 'muted';
  }
}

function BudgetBar({ used, budget, label }: { used: number; budget: number; label: string }) {
  const pct = budget > 0 ? Math.min(100, (used / budget) * 100) : 0;
  const over = budget > 0 && used > budget;
  return (
    <div className="dispatch-budget">
      <div className="dispatch-budget-track">
        <div
          className={`dispatch-budget-fill${over ? ' over' : pct > 80 ? ' warn' : ''}`}
          style={{ width: `${pct}%` }}
        />
      </div>
      <span className="small muted">
        {label} {fmtNum(used)} / {budget > 0 ? fmtNum(budget) : '未設上限'}
        {budget > 0 ? `（${pct.toFixed(0)}%）` : ''}
      </span>
    </div>
  );
}

const SWITCH_LABELS: [string, string][] = [
  ['dispatcher_enabled', '調度層'],
  ['dispatch_proactive_enabled', '主動巡檢 / Digest'],
  ['dispatch_report_judge', '回報判斷（judge）'],
  ['dispatch_proposal_autoapprove', '記憶提案自動核准'],
  ['taint_lite_enabled', 'Taint-lite'],
  ['dispatch_stale_steer_first', 'Stale 先 steer'],
];

function TaskDetailView({ detail, task }: { detail: TaskDetail | null; task: DispatchTask }) {
  return (
    <div className="dispatch-detail">
      {!detail ? (
        <Loading text="載入詳情…" />
      ) : (
        <>
          {detail.goal && (
            <p className="pre-wrap">
              <strong>目標：</strong>
              {detail.goal}
            </p>
          )}
          {detail.done_criteria && (
            <p className="pre-wrap">
              <strong>完成標準：</strong>
              {detail.done_criteria}
            </p>
          )}
          {detail.result_summary && (
            <p className="pre-wrap">
              <strong>結果：</strong>
              {detail.result_summary}
            </p>
          )}
          {detail.error_text && (
            <p className="pre-wrap">
              <strong>錯誤：</strong>
              {detail.error_text}
            </p>
          )}
          <p className="small muted">
            工具 allowlist：{(detail.tool_allowlist ?? []).join(', ') || '—'}
            {task.wake_at ? ` · wake_at ${fmtTime(task.wake_at)}` : ''}
            {task.deadline_at ? ` · deadline ${fmtTime(task.deadline_at)}` : ''}
            {task.progress_at ? ` · 最後進度 ${fmtTime(task.progress_at)}` : ''}
            {task.finished_at ? ` · 結束 ${fmtTime(task.finished_at)}` : ''}
          </p>
          {detail.steps.length > 0 && (
            <div className="step-timeline">
              {detail.steps.map((st, i) => (
                <div key={i} className={`step-row${st.error_text ? ' is-error' : ''}`}>
                  <div className="step-head">
                    <span className="step-tool">{st.step_name}</span>
                    <span className="small muted">
                      {st.token_used ? `${fmtNum(st.token_used)} tokens · ` : ''}
                      {fmtTime(st.created_at)}
                    </span>
                  </div>
                  {(st.output_summary || st.error_text) && (
                    <div className="step-summary pre-wrap">{st.error_text || st.output_summary}</div>
                  )}
                </div>
              ))}
            </div>
          )}
          {detail.events.length > 0 && (
            <p className="small muted" style={{ marginTop: 8 }}>
              狀態軌跡：
              {detail.events
                .map((e) => `${STATUS_LABELS[e.to_status] ?? e.to_status}`)
                .join(' → ')}
            </p>
          )}
        </>
      )}
    </div>
  );
}

// 接受政策 Policy：主動 / inferred 工作的 auto-accept 模式。
// off 不接受且擋 mandated resume；observe 只記錄 would-accept 不執行；
// auto 正常接受執行。操作者直接派工（explicit）不受此政策影響。
const POLICY_MODES: { mode: string; label: string; tone: 'ok' | 'warn' | 'err'; desc: string }[] = [
  {
    mode: 'off',
    label: 'Off 停止接受',
    tone: 'err',
    desc: '不接受主動 / inferred 工作，且擋下已授權（mandated）任務的 resume。操作者直接派工不受影響。',
  },
  {
    mode: 'observe',
    label: 'Observe 只觀察',
    tone: 'warn',
    desc: '只記錄 would-accept 決策、不執行主動 / inferred 工作；已授權任務的 resume 不受擋。適合先看會接受什麼再開啟。',
  },
  {
    mode: 'auto',
    label: 'Auto 正常接受',
    tone: 'ok',
    desc: '正常接受並執行主動 / inferred 工作（仍受預算、taint、付款等既有守門約束）。',
  },
];

function policyModeLabel(mode: string): string {
  return POLICY_MODES.find((m) => m.mode === mode)?.label ?? mode;
}

function policyModeTone(mode: string): 'ok' | 'warn' | 'err' | 'muted' {
  return POLICY_MODES.find((m) => m.mode === mode)?.tone ?? 'muted';
}

function PolicySection() {
  const [data, setData] = useState<PolicyState | null>(null);
  const [selected, setSelected] = useState('');
  const [note, setNote] = useState('');
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState('');
  const [okMsg, setOkMsg] = useState('');

  const load = useCallback(async (silent = false) => {
    try {
      const st = await api.get<PolicyState>('/api/dispatch/policy?limit=50');
      setData({ current: st.current, history: asArray(st.history) });
      setSelected((prev) => prev || st.current.accept_mode);
      if (!silent) setError('');
    } catch (e) {
      if (!silent) setError(errMsg(e));
    }
  }, []);

  useEffect(() => {
    void load();
    const id = window.setInterval(() => void load(true), 15000);
    return () => window.clearInterval(id);
  }, [load]);

  const cur = data?.current;
  const sameMode = !!cur && selected === cur.accept_mode;

  const apply = async () => {
    if (!cur || !selected || busy) return;
    const target = POLICY_MODES.find((m) => m.mode === selected);
    const warnings: Record<string, string> = {
      off: '切到 off 後，主動 / inferred 工作將不再被接受，已授權任務的 resume 也會被擋下（操作者直接派工不受影響）。',
      observe: '切到 observe 後，主動 / inferred 工作只會記錄 would-accept、不會執行。',
      auto: '切到 auto 後，主動 / inferred 工作將恢復正常接受與執行。',
    };
    const sameNote = sameMode ? '目前已是此模式；仍會建立新版本，把這次確認與備註寫入歷史。' : '';
    if (
      !window.confirm(
        `確定要把接受政策從 ${policyModeLabel(cur.accept_mode)}（v${cur.version}）切換到 ${target?.label ?? selected} 嗎？\n` +
          `${warnings[selected] ?? ''}${sameNote}\n已在執行的工作不會被中斷，於下一次接受 / resume 重新驗證時生效。`,
      )
    ) {
      return;
    }
    setBusy(true);
    setError('');
    setOkMsg('');
    try {
      const res = await api.post<PolicyState & { previous: PolicyVersion; mode_changed: boolean }>(
        '/api/dispatch/policy',
        { accept_mode: selected, note: note.trim() },
      );
      setData({ current: res.current, history: asArray(res.history) });
      setNote('');
      setOkMsg(
        `已切換：v${res.previous.version} ${res.previous.accept_mode} → v${res.current.version} ${res.current.accept_mode}` +
          (res.mode_changed ? '' : '（模式未變，新版本已記錄）'),
      );
    } catch (e) {
      setError(errMsg(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="card dispatch-policy">
      <div className="dispatch-attention-head">
        <h3>接受政策 Policy</h3>
        {cur ? (
          <span className="dispatch-policy-current">
            目前 <Badge tone={policyModeTone(cur.accept_mode)}>{policyModeLabel(cur.accept_mode)}</Badge>{' '}
            <span className="mono">v{cur.version}</span>
            {cur.is_default && <Badge tone="muted">預設（尚未設定）</Badge>}
            {cur.updated_at && <span className="small muted"> · {fmtTime(cur.updated_at)}</span>}
          </span>
        ) : (
          <span className="small muted">載入中…</span>
        )}
      </div>
      <p className="small muted" style={{ marginTop: 0 }}>
        控制主動巡檢與 inferred 工作的自動接受模式；每次切換都建立新版本並寫入 audit，mandate 會記錄授權當下的版本。
        {cur?.is_default &&
          '目前是預設 v0（auto）：從未設定過政策時即為 auto，因為主動工作本身已由 dispatch_proactive_enabled 開關 opt-in。'}
        {cur && !cur.is_default && cur.note ? `目前版本備註：${cur.note}` : ''}
      </p>
      <ErrorBox message={error} />
      <OkBox message={okMsg} />
      <div className="dispatch-policy-modes" role="group" aria-label="接受政策模式">
        {POLICY_MODES.map((m) => (
          <button
            key={m.mode}
            type="button"
            aria-pressed={selected === m.mode}
            className={`dispatch-policy-mode${selected === m.mode ? ' selected' : ''}`}
            onClick={() => setSelected(m.mode)}
          >
            <span className="dispatch-policy-mode-head">
              <strong>{m.label}</strong>
              {cur?.accept_mode === m.mode && <Badge tone={m.tone}>目前</Badge>}
            </span>
            <span className="small muted">{m.desc}</span>
          </button>
        ))}
      </div>
      <div className="dispatch-policy-apply">
        <input
          type="text"
          value={note}
          maxLength={500}
          placeholder="切換備註（選填，會寫入版本歷史與 audit）"
          aria-label="切換備註"
          onChange={(e) => setNote(e.target.value)}
        />
        <button
          className={`btn${selected === 'off' ? ' btn-danger' : ' btn-primary'}`}
          disabled={!cur || !selected || busy}
          onClick={() => void apply()}
        >
          {busy
            ? '切換中…'
            : sameMode
              ? `重新確認 ${selected}（建立新版本）`
              : `切換到 ${selected || '…'}`}
        </button>
      </div>
      <h4 className="dispatch-policy-history-title">版本歷史</h4>
      {!data ? (
        <p className="muted small">載入中…</p>
      ) : data.history.length === 0 ? (
        <p className="muted small">
          尚無版本紀錄：目前使用預設 v0 auto。第一次切換後會從 v1 開始記錄。
        </p>
      ) : (
        <div className="dispatch-policy-history">
          {data.history.map((p) => (
            <div key={p.version} className="dispatch-policy-row">
              <span className="mono">v{p.version}</span>
              <Badge tone={policyModeTone(p.accept_mode)}>{p.accept_mode}</Badge>
              <span className="small muted">{fmtTime(p.updated_at)}</span>
              {p.note && <span className="small dispatch-policy-note">{p.note}</span>}
            </div>
          ))}
        </div>
      )}
    </div>
  );
}

export default function DispatchPage() {
  const [data, setData] = useState<Overview | null>(null);
  const [watchlist, setWatchlist] = useState<WatchItem[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [filter, setFilter] = useState('');
  const [expanded, setExpanded] = useState<string>('');
  const [detail, setDetail] = useState<TaskDetail | null>(null);
  const [attExpanded, setAttExpanded] = useState<string>('');
  const [attDetail, setAttDetail] = useState<TaskDetail | null>(null);
  const [busy, setBusy] = useState('');
  const timer = useRef<number | null>(null);

  const reload = useCallback(async (silent = false) => {
    if (!silent) setLoading(true);
    try {
      const [ov, wl] = await Promise.all([
        api.get<Overview>('/api/dispatch/overview?limit=200'),
        api.get<WatchItem[]>('/api/dispatch/watchlist').then(asArray),
      ]);
      setData(ov);
      setWatchlist(wl);
      setError('');
    } catch (e) {
      if (!silent) setError(errMsg(e));
    } finally {
      if (!silent) setLoading(false);
    }
  }, []);

  useEffect(() => {
    void reload();
    timer.current = window.setInterval(() => void reload(true), 15000);
    return () => {
      if (timer.current) window.clearInterval(timer.current);
    };
  }, [reload]);

  const toggleDetail = async (
    id: string,
    open: string,
    setOpen: (v: string) => void,
    setDet: (v: TaskDetail | null) => void,
  ) => {
    if (open === id) {
      setOpen('');
      setDet(null);
      return;
    }
    setOpen(id);
    setDet(null);
    try {
      setDet(await api.get<TaskDetail>(`/api/dispatch/tasks/${encodeURIComponent(id)}`));
    } catch (e) {
      setError(errMsg(e));
    }
  };

  const cancelTask = async (t: DispatchTask) => {
    const note =
      t.status === 'running'
        ? '執行中的任務會在下一個 step 邊界 checkpoint 後取消，不會硬中斷。'
        : '任務會立即取消。';
    if (!window.confirm(`確定要取消「${t.title || t.id}」嗎？${note}`)) return;
    setBusy(t.id);
    try {
      await api.post(`/api/dispatch/tasks/${encodeURIComponent(t.id)}/cancel`);
      await reload(true);
    } catch (e) {
      setError(errMsg(e));
    } finally {
      setBusy('');
    }
  };

  const deleteWatch = async (w: WatchItem) => {
    if (!confirmDelete(w.title || w.id)) return;
    setBusy(w.id);
    try {
      await api.del(`/api/dispatch/watchlist/${encodeURIComponent(w.id)}`);
      await reload(true);
    } catch (e) {
      setError(errMsg(e));
    } finally {
      setBusy('');
    }
  };

  // 任務樹：父任務不在清單內（被 limit 截斷或已完成清理）時視為根。
  const tree = useMemo(() => {
    const tasks = (data?.tasks ?? []).filter((t) => !filter || t.status === filter);
    const ids = new Set(tasks.map((t) => t.id));
    const children = new Map<string, DispatchTask[]>();
    const roots: DispatchTask[] = [];
    for (const t of tasks) {
      if (t.parent_task_id && ids.has(t.parent_task_id) && t.parent_task_id !== t.id) {
        const arr = children.get(t.parent_task_id) ?? [];
        arr.push(t);
        children.set(t.parent_task_id, arr);
      } else {
        roots.push(t);
      }
    }
    const flat: { task: DispatchTask; level: number }[] = [];
    const seen = new Set<string>();
    const walk = (t: DispatchTask, level: number) => {
      if (seen.has(t.id)) return;
      seen.add(t.id);
      flat.push({ task: t, level });
      for (const c of children.get(t.id) ?? []) walk(c, level + 1);
    };
    for (const r of roots) walk(r, 0);
    for (const t of tasks) walk(t, 0); // 環狀父子關係的保底
    return flat;
  }, [data, filter]);

  if (loading && !data) return <Loading text="載入調度狀態…" />;
  const s = data?.summary;
  const counts = s?.status_counts ?? {};
  const waiting = (counts.waiting_input ?? 0) + (counts.waiting_approval ?? 0);
  const attention = data?.attention ?? [];
  const stageCounts = s?.stage_counts ?? {};

  return (
    <div>
      <PageHead
        title="調度總覽"
        desc="前台調度與背景 subagent 的即時狀態：任務樹、預算、等待原因與回報投遞。唯讀為主，取消與 Policy 切換除外；steer / 回覆審批請走 Telegram。"
        actions={
          <button className="btn btn-sm" onClick={() => void reload()}>
            重新整理
          </button>
        }
      />
      <ErrorBox message={error} />

      <div className="card dispatch-attention">
        <div className="dispatch-attention-head">
          <h3>需要你處理（{attention.length}）</h3>
          <span className="small muted">
            {STAGE_ORDER.map((st) => `${STAGE_LABELS[st]} ${stageCounts[st] ?? 0}`).join(' · ')}
          </span>
        </div>
        {data?.policy_attention &&
          (data.policy_attention.observe_would_accept_count > 0 ||
            data.policy_attention.memory_pending_count > 0) && (
            <p className="small" style={{ margin: '0 0 8px' }}>
              {data.policy_attention.observe_would_accept_count > 0 &&
                `Observe 待確認 would-accept ${data.policy_attention.observe_would_accept_count} 件（切 auto 後才會執行）`}
              {data.policy_attention.observe_would_accept_count > 0 &&
                data.policy_attention.memory_pending_count > 0 &&
                ' · '}
              {data.policy_attention.memory_pending_count > 0 &&
                `記憶提案待審 ${data.policy_attention.memory_pending_count} 件`}
            </p>
          )}
        {attention.length === 0 ? (
          <p className="muted small" style={{ margin: 0 }}>
            目前沒有需要你處理的事：沒有等核准 / 等回覆、未送達的失敗、預算暫停或逾時停滯的任務。
          </p>
        ) : (
          <div className="dispatch-attention-list">
            {attention.map((t) => {
              const terminal = ['done', 'failed', 'cancelled'].includes(t.status);
              return (
                <div key={t.id} className={`job-item dispatch-attention-item${attExpanded === t.id ? ' active' : ''}`}>
                  <div className="job-item-head">
                    <div className="job-item-status">
                      <StageBadge stage={t.stage} />
                      {t.stage !== t.status && (
                        <Badge tone={statusTone(t.status)}>{STATUS_LABELS[t.status] ?? t.status}</Badge>
                      )}
                      <Badge tone={t.kind === 'cursor' ? 'warn' : 'muted'}>{KIND_LABELS[t.kind] ?? t.kind}</Badge>
                      {t.attention?.overdue && <Badge tone="err">已逾時</Badge>}
                      {t.outbox_pending > 0 && <Badge tone="warn">待投遞 {t.outbox_pending}</Badge>}
                    </div>
                    <span className="small muted">{fmtSince(t.attention?.since, data?.generated_at)}</span>
                  </div>
                  <div className="dispatch-attention-title" title={t.title}>
                    {t.title || '(無標題)'}
                  </div>
                  {t.attention && <div className="dispatch-attention-reason">{t.attention.reason}</div>}
                  {t.waiting_reason && <div className="dispatch-waiting">{t.waiting_reason}</div>}
                  {t.stage === 'waiting_budget' && (
                    <BudgetBar used={t.token_used} budget={t.token_budget} label="token" />
                  )}
                  <div className="job-item-meta">
                    <span className="mono">{t.id}</span>
                    <span>
                      {t.attention?.since ? `自 ${fmtTime(t.attention.since)}` : fmtTime(t.created_at)}
                      {t.sender_name ? ` · ${t.sender_name}` : ''}
                    </span>
                  </div>
                  <div className="job-item-actions">
                    <button
                      className="btn btn-sm btn-ghost"
                      onClick={() => void toggleDetail(t.id, attExpanded, setAttExpanded, setAttDetail)}
                    >
                      {attExpanded === t.id ? '收起' : '詳情'}
                    </button>
                    {!terminal && (
                      <button
                        className="btn btn-sm btn-danger"
                        disabled={busy === t.id || t.cancel_requested}
                        onClick={() => void cancelTask(t)}
                      >
                        取消
                      </button>
                    )}
                  </div>
                  {attExpanded === t.id && <TaskDetailView detail={attDetail} task={t} />}
                </div>
              );
            })}
          </div>
        )}
        <p className="small muted" style={{ marginTop: 10, marginBottom: 0 }}>
          依優先序排列：等你核准 → 等你回覆 → 失敗需處理 → 預算暫停 → 逾時 / 停滯 → 其他；回覆與審批請走 Telegram。
        </p>
      </div>

      <PolicySection />

      <div className="grid-stats">
        <div className="stat">
          <div className="stat-label">執行中</div>
          <div className="stat-value">{counts.running ?? 0}</div>
          <div className="stat-sub">排隊 {counts.queued ?? 0} · 暫停 {counts.paused ?? 0}</div>
        </div>
        <div className="stat">
          <div className="stat-label">等待中</div>
          <div className="stat-value">{waiting}</div>
          <div className="stat-sub">
            等回覆 {counts.waiting_input ?? 0} · 等審批 {counts.waiting_approval ?? 0}
          </div>
        </div>
        <div className="stat">
          <div className="stat-label">今日 token 帳（{s?.today ?? '—'}）</div>
          <div className="stat-value">{fmtNum(s?.ledger_tokens ?? 0)}</div>
          <div className="stat-sub">
            {Object.entries(s?.ledger_by_cat ?? {})
              .map(([k, v]) => `${k} ${fmtNum(v)}`)
              .join(' · ') || '尚無消耗'}
          </div>
        </div>
        <div className="stat">
          <div className="stat-label">主動會計桶（今日）</div>
          <div className="stat-value">
            {s?.proactive.today_count ?? 0} / {s?.proactive.daily_cap ?? 0}
          </div>
          <div className="stat-sub">巡檢 · 通知 · digest 共用上限</div>
        </div>
        <div className="stat">
          <div className="stat-label">待投遞</div>
          <div className="stat-value">{s?.outbox_pending ?? 0}</div>
          <div className="stat-sub">outbox 未送 · inbox 未處理 {s?.inbox_pending ?? 0}</div>
        </div>
      </div>

      {(s?.accounts ?? []).length > 0 && (
        <div className="card">
          <h3>帳號日預算與前台保留額</h3>
          {s!.accounts.map((a) => (
            <div key={a.account_id} className="dispatch-account">
              <div className="dispatch-account-head">
                <strong>{a.name || a.account_id}</strong>
                <span className="small muted">
                  日預算 {fmtNum(a.effective_budget)}
                  {a.budget_source === 'default' ? '（未設定，守門預設）' : ''} · 前台保留{' '}
                  {fmtNum(a.foreground_reserve)} · 背景剩餘 {fmtNum(a.background_remaining)} · 進行中預留{' '}
                  {fmtNum(a.reserved_active)}
                </span>
              </div>
              <BudgetBar used={a.used_today} budget={a.effective_budget} label="今日已用" />
            </div>
          ))}
        </div>
      )}

      <div className="toolbar">
        <div className="tabs" style={{ marginBottom: 0 }}>
          <button className={`tab${filter === '' ? ' active' : ''}`} onClick={() => setFilter('')}>
            全部（{s?.total ?? 0}）
          </button>
          {Object.keys(STATUS_LABELS).map((st) => (
            <button key={st} className={`tab${filter === st ? ' active' : ''}`} onClick={() => setFilter(st)}>
              {STATUS_LABELS[st]}（{counts[st] ?? 0}）
            </button>
          ))}
        </div>
      </div>

      {tree.length === 0 ? (
        <Empty text="目前沒有調度任務。派工後（dispatch_task / cursor_task / 巡檢）會出現在這裡。" />
      ) : (
        <div className="dispatch-tree">
          {tree.map(({ task: t, level }) => {
            const terminal = ['done', 'failed', 'cancelled'].includes(t.status);
            return (
              <div key={t.id} className="dispatch-node" style={{ marginLeft: Math.min(level, 4) * 22 }}>
                <div className={`job-item${expanded === t.id ? ' active' : ''}${t.status === 'running' ? ' live' : ''}`}>
                  <div className="job-item-head">
                    <div className="job-item-status">
                      {t.status === 'running' && <span className="pulse-dot" />}
                      {t.stage !== t.status && (
                        <Badge tone={statusTone(t.status)}>{STATUS_LABELS[t.status] ?? t.status}</Badge>
                      )}
                      <StageBadge stage={t.stage} />
                      <Badge tone={t.kind === 'cursor' ? 'warn' : 'muted'}>{KIND_LABELS[t.kind] ?? t.kind}</Badge>
                      {t.initiator && <Badge>{INITIATOR_LABELS[t.initiator] ?? t.initiator}</Badge>}
                      {t.read_only && <Badge>唯讀</Badge>}
                      {t.full_access && <Badge tone="warn">full-access</Badge>}
                      {t.cancel_requested && <Badge tone="err">取消中</Badge>}
                      {t.outbox_pending > 0 && <Badge tone="warn">待投遞 {t.outbox_pending}</Badge>}
                    </div>
                    <span className="small muted">{fmtTime(t.created_at)}</span>
                  </div>
                  <div className="job-item-title" title={t.title}>
                    {level > 0 ? '↳ ' : ''}
                    {t.title || '(無標題)'}
                  </div>
                  {t.waiting_reason && (
                    <div className="dispatch-waiting">等待：{t.waiting_reason}</div>
                  )}
                  {!t.waiting_reason && t.progress_note && (
                    <div className="job-item-prompt">{t.progress_note}</div>
                  )}
                  <BudgetBar used={t.token_used} budget={t.token_budget} label="token" />
                  <div className="job-item-meta">
                    <span className="mono">{t.id}</span>
                    <span>
                      iter {t.iter_used}/{t.iter_budget || '—'} · 嘗試 {t.attempts}/{t.max_attempts}
                      {t.lease_active ? ' · lease 有效' : ''}
                      {t.delivered_at ? ' · 已回報' : ''}
                    </span>
                  </div>
                  <div className="job-item-actions">
                    <button className="btn btn-sm btn-ghost" onClick={() => void toggleDetail(t.id, expanded, setExpanded, setDetail)}>
                      {expanded === t.id ? '收起' : '詳情'}
                    </button>
                    {!terminal && (
                      <button
                        className="btn btn-sm btn-danger"
                        disabled={busy === t.id || t.cancel_requested}
                        onClick={() => void cancelTask(t)}
                      >
                        取消
                      </button>
                    )}
                  </div>
                  {expanded === t.id && <TaskDetailView detail={detail} task={t} />}
                </div>
              </div>
            );
          })}
        </div>
      )}

      <div className="grid-2">
        <div className="card">
          <h3>關注清單 Watchlist</h3>
          {watchlist.length === 0 ? (
            <p className="muted small">尚無關注事項。用 Telegram 的 watch_manage 工具新增，巡檢結果無異常時保持沉默。</p>
          ) : (
            watchlist.map((w) => (
              <div key={w.id} className="dispatch-watch">
                <div>
                  <strong>{w.title || '(無標題)'}</strong>{' '}
                  <Badge tone={w.enabled ? 'ok' : 'muted'}>{w.enabled ? '啟用' : '停用'}</Badge>
                  <div className="small muted">
                    每 {w.interval_hours} 小時 · 上次巡檢 {fmtTime(w.last_run_at)}
                    {w.last_task_id ? ` · 任務 ${w.last_task_id}` : ''}
                  </div>
                  <div className="small pre-wrap">{w.prompt}</div>
                </div>
                <button
                  className="btn btn-sm btn-danger"
                  disabled={busy === w.id}
                  onClick={() => void deleteWatch(w)}
                >
                  刪除
                </button>
              </div>
            ))
          )}
        </div>

        <div className="card">
          <h3>調度開關（唯讀）</h3>
          {SWITCH_LABELS.map(([key, label]) => {
            const v = data?.settings?.[key];
            const eff = typeof v === 'object' ? v.effective : undefined;
            return (
              <div key={key} className="dispatch-switch">
                <span>{label}</span>
                <Badge tone={eff === true ? 'ok' : 'muted'}>{eff === true ? '開' : '關'}</Badge>
              </div>
            );
          })}
          <p className="small muted" style={{ marginTop: 10 }}>
            開關在設定頁或 settings 表調整；dispatcher_enabled 切換即時生效（關閉時既有任務只做投遞收尾）。
          </p>
        </div>
      </div>
    </div>
  );
}
