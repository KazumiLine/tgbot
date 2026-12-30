import { useEffect, useState } from 'react';
import { api, asArray, errMsg } from '../api';
import type { ApprovalGrant, AuditEntry, LogEntry, Memory, ModelProfile, Routine, Settings, UsageRow } from '../types';
import type { ScopedProps } from './AccountScoped';
import {
  Badge,
  Empty,
  ErrorBox,
  Field,
  Loading,
  OkBox,
  PageHead,
  Toggle,
  confirmDelete,
  fmtNum,
  fmtPct,
  fmtTime,
  statusTone,
  useLoad,
} from '../ui';

function NoAccount({ title }: { title: string }) {
  return (
    <>
      <PageHead title={title} />
      <Empty text="請先在頂欄選擇一個 TG 帳號（若尚無帳號，請到「帳號」頁新增）。" />
    </>
  );
}

/* ---------------- 排程 Routines（唯讀） ---------------- */

const KIND_LABEL: Record<Routine['kind'], string> = {
  routine: '例行任務',
  proactive: '主動訊息',
  heartbeat: 'Heartbeat 巡檢',
  goal: '目標型任務',
};

function fmtSchedule(r: Routine): string {
  if (r.trigger_type === 'event') return `事件：${r.trigger_condition || '自訂'}`;
  if (r.trigger_type === 'webhook') return 'Webhook 觸發';
  if (r.cron_expr) return `Cron ${r.cron_expr} (${r.timezone || 'Asia/Taipei'})`;
  if (r.run_at) return `一次性 ${fmtTime(r.run_at)}`;
  return `每 ${r.interval_minutes} 分鐘`;
}

// 後台只設定：排程的新增/編輯/刪除走 TG 工具/指令，後台僅唯讀檢視。
export function RoutinesPage({ account }: ScopedProps) {
  const accountId = account?.id ?? null;
  const { data, loading, error, reload } = useLoad(
    () =>
      accountId
        ? api.get<Routine[]>(`/api/routines?account_id=${accountId}`).then(asArray)
        : Promise.resolve([] as Routine[]),
    [accountId],
  );

  if (!account) return <NoAccount title="排程" />;

  return (
    <>
      <PageHead
        title="排程"
        desc={`目前帳號：${account.name}。後台唯讀：排程的新增、編輯與刪除請透過 Telegram 工具/指令進行。`}
        actions={
          <button className="btn" onClick={() => void reload()}>
            重新整理
          </button>
        }
      />
      <ErrorBox message={error} />
      {loading && !data ? (
        <Loading />
      ) : !data || data.length === 0 ? (
        <Empty text="尚無排程。透過 Telegram 工具/指令新增後會顯示在這裡。" />
      ) : (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>名稱</th>
                <th>類型</th>
                <th>間隔</th>
                <th>目標聊天</th>
                <th>下次執行</th>
                <th>上次狀態</th>
                <th>啟用</th>
              </tr>
            </thead>
            <tbody>
              {data.map((r) => (
                <tr key={r.id}>
                  <td>
                    <strong>{r.name}</strong>
                    <div className="muted small truncate">{r.prompt}</div>
                  </td>
                  <td>
                    <Badge tone="info">{KIND_LABEL[r.kind] ?? r.kind}</Badge>
                  </td>
                  <td style={{ whiteSpace: 'nowrap' }}>{fmtSchedule(r)}</td>
                  <td className="mono">{r.chat_id || '—'}</td>
                  <td style={{ whiteSpace: 'nowrap' }}>{fmtTime(r.next_run_at)}</td>
                  <td>
                    {r.last_status ? <Badge tone={statusTone(r.last_status)}>{r.last_status}</Badge> : '—'}
                    {r.fail_count > 0 && <div className="small" style={{ color: 'var(--err)' }}>連續失敗 {r.fail_count} 次</div>}
                  </td>
                  <td>{r.enabled ? <Badge tone="ok">啟用</Badge> : <Badge>停用</Badge>}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </>
  );
}

/* ---------------- 記憶（自動學習直接核准，後台可編輯/刪除） ---------------- */

// 自動學習產生的記憶會直接核准生效，不會在 Telegram 發審核通知；
// 可在後台檢視、編輯、核准/拒絕或刪除。
export function MemoriesPage({ account }: ScopedProps) {
  const accountId = account?.id ?? null;
  const { data, loading, error, reload } = useLoad(
    () =>
      accountId
        ? api.get<Memory[]>(`/api/memories?account_id=${accountId}`).then(asArray)
        : Promise.resolve([] as Memory[]),
    [accountId],
  );
  const [filter, setFilter] = useState<'all' | 'pending' | 'approved' | 'rejected' | 'superseded'>('all');
  const [editing, setEditing] = useState<string | null>(null);
  const [draft, setDraft] = useState('');
  const [actionErr, setActionErr] = useState('');

  if (!account) return <NoAccount title="記憶" />;

  const list = (data ?? []).filter((m) => filter === 'all' || m.status === filter);
  const pendingCount = (data ?? []).filter((m) => m.status === 'pending').length;

  const run = async (fn: () => Promise<unknown>) => {
    setActionErr('');
    try {
      await fn();
      await reload();
    } catch (e) {
      setActionErr(e instanceof Error ? e.message : String(e));
    }
  };

  return (
    <>
      <PageHead
        title="記憶"
        desc={`目前帳號：${account.name}。自動學習的記憶會直接核准並生效，不會在 Telegram 發審核通知；可在這裡編輯、核准/拒絕或刪除。`}
        actions={
          <button className="btn" onClick={() => void reload()}>
            重新整理
          </button>
        }
      />
      <ErrorBox message={error || actionErr} />
      <div className="tabs">
        <button className={`tab${filter === 'all' ? ' active' : ''}`} onClick={() => setFilter('all')}>
          全部
        </button>
        <button className={`tab${filter === 'approved' ? ' active' : ''}`} onClick={() => setFilter('approved')}>
          已核准
        </button>
        <button className={`tab${filter === 'pending' ? ' active' : ''}`} onClick={() => setFilter('pending')}>
          待審核{pendingCount > 0 ? `（${pendingCount}）` : ''}
        </button>
        <button className={`tab${filter === 'rejected' ? ' active' : ''}`} onClick={() => setFilter('rejected')}>
          已拒絕
        </button>
        <button className={`tab${filter === 'superseded' ? ' active' : ''}`} onClick={() => setFilter('superseded')}>
          已被取代
        </button>
      </div>
      {loading && !data ? (
        <Loading />
      ) : list.length === 0 ? (
        <Empty text={filter === 'pending' ? '沒有待審核的記憶。' : '此分類沒有記憶。'} />
      ) : (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>時間</th>
                <th>範圍</th>
                <th>內容</th>
                <th>狀態</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              {list.map((m) => (
                <tr key={m.id}>
                  <td style={{ whiteSpace: 'nowrap' }}>{fmtTime(m.created_at)}</td>
                  <td>{m.scope || '—'}</td>
                  <td className="pre-wrap">
                    {editing === m.id ? (
                      <textarea
                        value={draft}
                        onChange={(e) => setDraft(e.target.value)}
                        rows={3}
                        style={{ width: '100%' }}
                      />
                    ) : (
                      <>
                        {m.pinned ? <Badge tone="info">核心</Badge> : null}{' '}
                        {m.content}
                        {m.replaces_id ? (
                          <div className="muted pre-wrap">
                            取代舊記憶：{(data ?? []).find((o) => o.id === m.replaces_id)?.content ?? m.replaces_id}
                          </div>
                        ) : null}
                        {m.status === 'superseded' && m.superseded_by ? (
                          <div className="muted">已被 {m.superseded_by} 取代</div>
                        ) : null}
                      </>
                    )}
                  </td>
                  <td>
                    <Badge tone={statusTone(m.status)}>{m.status}</Badge>
                  </td>
                  <td>
                    <div className="row-actions">
                      {editing === m.id ? (
                        <>
                          <button
                            className="btn btn-sm btn-primary"
                            onClick={() =>
                              void run(async () => {
                                await api.put(`/api/memories/${m.id}`, { content: draft });
                                setEditing(null);
                              })
                            }
                          >
                            儲存
                          </button>
                          <button className="btn btn-sm" onClick={() => setEditing(null)}>
                            取消
                          </button>
                        </>
                      ) : (
                        <>
                          <button
                            className="btn btn-sm"
                            onClick={() => {
                              setEditing(m.id);
                              setDraft(m.content);
                            }}
                          >
                            編輯
                          </button>
                          {m.status === 'approved' && (
                            <button
                              className="btn btn-sm"
                              onClick={() => void run(() => api.post(`/api/memories/${m.id}/${m.pinned ? 'unpin' : 'pin'}`))}
                            >
                              {m.pinned ? '取消核心' : '設為核心'}
                            </button>
                          )}
                          {m.status !== 'approved' && m.status !== 'superseded' && (
                            <button
                              className="btn btn-sm"
                              onClick={() => void run(() => api.post(`/api/memories/${m.id}/approve`))}
                            >
                              核准
                            </button>
                          )}
                          {m.status !== 'rejected' && (
                            <button
                              className="btn btn-sm"
                              onClick={() => void run(() => api.post(`/api/memories/${m.id}/reject`))}
                            >
                              拒絕
                            </button>
                          )}
                          <button
                            className="btn btn-sm btn-danger"
                            onClick={() => {
                              if (window.confirm('確定刪除這筆記憶？')) {
                                void run(() => api.del(`/api/memories/${m.id}`));
                              }
                            }}
                          >
                            刪除
                          </button>
                        </>
                      )}
                    </div>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </>
  );
}

/* ---------------- 授權 Grants ---------------- */

// Standing approvals created via the Telegram approval flow. The admin
// backend can inspect and revoke them; it cannot create them.
export function ApprovalGrantsPage() {
  const { data, loading, error, reload } = useLoad(() =>
    api.get<ApprovalGrant[]>('/api/approval-grants').then(asArray),
  );
  const [actionError, setActionError] = useState('');
  const [ok, setOk] = useState('');
  const [busyId, setBusyId] = useState<string | null>(null);

  const revoke = async (g: ApprovalGrant) => {
    if (!confirmDelete(`授權 ${g.pattern || g.kind || g.id}`)) return;
    setBusyId(g.id);
    setActionError('');
    setOk('');
    try {
      await api.del(`/api/approval-grants/${g.id}`);
      setOk('授權已撤銷，之後同類操作會重新要求確認。');
      await reload();
    } catch (e) {
      setActionError(errMsg(e));
    } finally {
      setBusyId(null);
    }
  };

  return (
    <>
      <PageHead
        title="授權 Grants"
        desc="經 Telegram 核准流程建立的長期授權（同類操作免再確認）。後台可檢視與撤銷，不能新增。"
        actions={
          <button className="btn" onClick={() => void reload()}>
            重新整理
          </button>
        }
      />
      <ErrorBox message={error || actionError} />
      <OkBox message={ok} />
      {loading && !data ? (
        <Loading />
      ) : !data || data.length === 0 ? (
        <Empty text="尚無長期授權。操作者於 Telegram 核准「以後都允許」後會顯示在這裡。" />
      ) : (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>建立時間</th>
                <th>帳號</th>
                <th>類型</th>
                <th>範圍</th>
                <th>聊天</th>
                <th>模式 Pattern</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              {data.map((g) => (
                <tr key={g.id}>
                  <td style={{ whiteSpace: 'nowrap' }}>{fmtTime(g.created_at)}</td>
                  <td className="mono small">{g.account_id || '—'}</td>
                  <td>{g.kind || '—'}</td>
                  <td>
                    <Badge tone="info">{g.scope || '—'}</Badge>
                  </td>
                  <td className="mono">{g.chat_id || '—'}</td>
                  <td className="mono">{g.pattern || '—'}</td>
                  <td>
                    <button
                      className="btn btn-sm btn-danger"
                      disabled={busyId === g.id}
                      onClick={() => void revoke(g)}
                    >
                      撤銷
                    </button>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </>
  );
}

/* ---------------- 用量 / Audit / 日誌 ---------------- */

export function ObservabilityPage() {
  const [tab, setTab] = useState<'usage' | 'audit' | 'logs'>('usage');
  return (
    <>
      <PageHead title="用量 / Audit / 日誌" desc="模型用量統計、工具呼叫稽核與系統日誌。" />
      <div className="tabs">
        <button className={`tab${tab === 'usage' ? ' active' : ''}`} onClick={() => setTab('usage')}>
          模型用量
        </button>
        <button className={`tab${tab === 'audit' ? ' active' : ''}`} onClick={() => setTab('audit')}>
          Audit
        </button>
        <button className={`tab${tab === 'logs' ? ' active' : ''}`} onClick={() => setTab('logs')}>
          系統日誌
        </button>
      </div>
      {tab === 'usage' && <UsageTab />}
      {tab === 'audit' && <AuditTab />}
      {tab === 'logs' && <LogsTab />}
    </>
  );
}

function UsageTab() {
  const { data, loading, error, reload } = useLoad(() => api.get<UsageRow[]>('/api/usage').then(asArray));
  return (
    <>
      <div className="toolbar">
        <span className="muted small">依模型彙總（全期間）</span>
        <span className="grow" />
        <button className="btn btn-sm" onClick={() => void reload()}>
          重新整理
        </button>
      </div>
      <ErrorBox message={error} />
      {loading && !data ? (
        <Loading />
      ) : !data || data.length === 0 ? (
        <Empty text="尚無用量紀錄。" />
      ) : (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>模型</th>
                <th>呼叫次數</th>
                <th>Prompt tokens</th>
                <th>Completion tokens</th>
                <th>Cached tokens</th>
                <th>Cache 命中率</th>
                <th>總 tokens</th>
              </tr>
            </thead>
            <tbody>
              {data.map((u) => (
                <tr key={u.model}>
                  <td className="mono">{u.model}</td>
                  <td>{fmtNum(u.calls)}</td>
                  <td>{fmtNum(u.prompt_tokens)}</td>
                  <td>{fmtNum(u.completion_tokens)}</td>
                  <td>{fmtNum(u.cached_tokens)}</td>
                  <td>{fmtPct(u.cache_hit_rate)}</td>
                  <td>{fmtNum((u.prompt_tokens ?? 0) + (u.completion_tokens ?? 0))}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </>
  );
}

function AuditTab() {
  const [limit, setLimit] = useState(100);
  const { data, loading, error, reload } = useLoad(
    () => api.get<AuditEntry[]>(`/api/audit?limit=${limit}`).then(asArray),
    [limit],
  );
  const [expanded, setExpanded] = useState<number | null>(null);
  return (
    <>
      <div className="toolbar">
        <label className="small muted">
          筆數{' '}
          <select value={limit} onChange={(e) => setLimit(Number(e.target.value))} style={{ width: 'auto', display: 'inline-block' }}>
            <option value={50}>50</option>
            <option value={100}>100</option>
            <option value={200}>200</option>
            <option value={500}>500</option>
          </select>
        </label>
        <span className="grow" />
        <button className="btn btn-sm" onClick={() => void reload()}>
          重新整理
        </button>
      </div>
      <ErrorBox message={error} />
      {loading && !data ? (
        <Loading />
      ) : !data || data.length === 0 ? (
        <Empty text="尚無 Audit 紀錄。" />
      ) : (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>時間</th>
                <th>帳號</th>
                <th>發起者</th>
                <th>工具</th>
                <th>參數</th>
                <th>結果 / 錯誤</th>
              </tr>
            </thead>
            <tbody>
              {data.map((r) => (
                <tr key={r.id}>
                  <td style={{ whiteSpace: 'nowrap' }}>{fmtTime(r.created_at)}</td>
                  <td>{r.account_id ? `#${r.account_id}` : '—'}</td>
                  <td>{r.initiator || '—'}</td>
                  <td className="mono">{r.tool}</td>
                  <td>
                    <div className={`mono small ${expanded === r.id ? 'pre-wrap' : 'truncate'}`}>{r.args || '—'}</div>
                    {(r.args?.length ?? 0) > 60 && (
                      <button className="btn btn-sm btn-ghost" onClick={() => setExpanded(expanded === r.id ? null : r.id)}>
                        {expanded === r.id ? '收合' : '展開'}
                      </button>
                    )}
                  </td>
                  <td>
                    {r.error ? (
                      <span style={{ color: 'var(--err)' }} className="pre-wrap small">
                        {r.error}
                      </span>
                    ) : (
                      <span className="truncate small">{r.result || '成功'}</span>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </>
  );
}

function LogsTab() {
  const [limit, setLimit] = useState(200);
  const [level, setLevel] = useState('');
  const [q, setQ] = useState('');
  const [auto, setAuto] = useState(true);
  const { data, loading, error, reload } = useLoad(
    () => api.get<LogEntry[]>(`/api/logs?limit=${limit}${level ? `&level=${level}` : ''}`).then(asArray),
    [limit, level],
  );
  useEffect(() => {
    if (!auto) return;
    const t = window.setInterval(() => void reload(), 10000);
    return () => window.clearInterval(t);
  }, [auto, reload]);
  const levelTone = (level: string) => {
    const l = (level || '').toLowerCase();
    if (l === 'error' || l === 'fatal') return 'err' as const;
    if (l === 'warn' || l === 'warning') return 'warn' as const;
    if (l === 'info') return 'info' as const;
    return 'muted' as const;
  };
  const needle = q.trim().toLowerCase();
  const rows = (data ?? []).filter(
    (l) => !needle || `${l.message} ${l.account_id ?? ''} ${l.chat_id ?? ''}`.toLowerCase().includes(needle),
  );
  const errCount = (data ?? []).filter((l) => ['error', 'fatal'].includes((l.level || '').toLowerCase())).length;
  return (
    <>
      <div className="toolbar">
        <label className="small muted">
          等級{' '}
          <select value={level} onChange={(e) => setLevel(e.target.value)} style={{ width: 'auto', display: 'inline-block' }}>
            <option value="">全部</option>
            <option value="error">error（錯誤）</option>
            <option value="warn">warn</option>
            <option value="info">info</option>
          </select>
        </label>
        <label className="small muted">
          筆數{' '}
          <select value={limit} onChange={(e) => setLimit(Number(e.target.value))} style={{ width: 'auto', display: 'inline-block' }}>
            <option value={50}>50</option>
            <option value={100}>100</option>
            <option value={200}>200</option>
            <option value={500}>500</option>
          </select>
        </label>
        <input
          type="search"
          placeholder="搜尋訊息 / 帳號 / chat"
          value={q}
          onChange={(e) => setQ(e.target.value)}
          style={{ width: 220 }}
        />
        <label className="small muted">
          <input type="checkbox" checked={auto} onChange={(e) => setAuto(e.target.checked)} /> 每 10 秒自動更新
        </label>
        {level !== 'error' && errCount > 0 && (
          <button className="btn btn-sm" onClick={() => setLevel('error')}>
            只看錯誤（{errCount}）
          </button>
        )}
        <span className="grow" />
        <button className="btn btn-sm" onClick={() => void reload()}>
          重新整理
        </button>
      </div>
      <p className="muted small">
        Telegram 聊天室不會收到內部錯誤訊息（模型、供應商、預算、工具、排程等失敗）；這些錯誤都會記在這裡，等級為 error。
      </p>
      <ErrorBox message={error} />
      {loading && !data ? (
        <Loading />
      ) : rows.length === 0 ? (
        <Empty text="尚無日誌。" />
      ) : (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>時間</th>
                <th>等級</th>
                <th>帳號 / Chat</th>
                <th>訊息</th>
              </tr>
            </thead>
            <tbody>
              {rows.map((l) => {
                const isErr = ['error', 'fatal'].includes((l.level || '').toLowerCase());
                return (
                  <tr key={l.id ?? `${l.created_at}-${l.message}`} style={isErr ? { background: 'rgba(239, 68, 68, 0.08)' } : undefined}>
                    <td style={{ whiteSpace: 'nowrap' }}>{fmtTime(l.created_at)}</td>
                    <td>
                      <Badge tone={levelTone(l.level)}>{l.level}</Badge>
                    </td>
                    <td className="small mono" style={{ whiteSpace: 'nowrap' }}>
                      {l.account_id ? l.account_id : '—'}
                      {l.chat_id ? <div className="muted">chat {l.chat_id}</div> : null}
                    </td>
                    <td className="pre-wrap mono small" style={isErr ? { color: 'var(--err)' } : undefined}>
                      {l.message}
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
    </>
  );
}

/* ---------------- 設定 ---------------- */

export function SettingsPage() {
  const { data, loading, error, reload } = useLoad(() => api.get<Settings>('/api/settings'));
  const [globalInstructions, setGlobalInstructions] = useState<string | null>(null);
  const [webSearchUrl, setWebSearchUrl] = useState<string | null>(null);
  const [energyProvider, setEnergyProvider] = useState<string | null>(null);
  const [wcProjectId, setWcProjectId] = useState<string | null>(null);
  const [publicBaseUrl, setPublicBaseUrl] = useState<string | null>(null);
  const [helperAppShortName, setHelperAppShortName] = useState<string | null>(null);
  const [tronKey, setTronKey] = useState('');
  const [cursorKey, setCursorKey] = useState('');
  const [cursorTesting, setCursorTesting] = useState(false);
  const [cursorTestOk, setCursorTestOk] = useState('');
  const [cursorTestErr, setCursorTestErr] = useState('');
  const [helperToken, setHelperToken] = useState('');
  const [saving, setSaving] = useState(false);
  const profiles = useLoad(() => api.get<ModelProfile[]>('/api/model-profiles').then(asArray));
  const [mem, setMem] = useState<Record<string, string>>({});
  const [memKey, setMemKey] = useState('');
  const [geminiKey, setGeminiKey] = useState('');
  const [cfToken, setCfToken] = useState('');
  const mv = (k: keyof Settings, d = '') => mem[k] ?? ((data?.[k] as string | undefined) ?? d);
  const [actionError, setActionError] = useState('');
  const [ok, setOk] = useState('');

  const [oldPw, setOldPw] = useState('');
  const [newPw, setNewPw] = useState('');
  const [newPw2, setNewPw2] = useState('');
  const [pwError, setPwError] = useState('');
  const [pwOk, setPwOk] = useState('');
  const [pwSaving, setPwSaving] = useState(false);

  const save = async () => {
    if (!data) return;
    setSaving(true);
    setActionError('');
    setOk('');
    const body: Record<string, unknown> = {
      global_instructions: globalInstructions ?? data.global_instructions ?? '',
      web_search_url: webSearchUrl ?? data.web_search_url ?? '',
      energy_provider: energyProvider ?? data.energy_provider ?? '',
      walletconnect_project_id: wcProjectId ?? data.walletconnect_project_id ?? '',
      public_base_url: publicBaseUrl ?? data.public_base_url ?? '',
      helper_bot_app_short_name: helperAppShortName ?? data.helper_bot_app_short_name ?? '',
      ...mem,
    };
    if (memKey.trim()) body.memory_embedding_api_key = memKey.trim();
    if (geminiKey.trim()) body.gemini_api_key = geminiKey.trim();
    if (cfToken.trim()) body.cloudflare_api_token = cfToken.trim();
    if (tronKey.trim()) body.tron_grid_api_key = tronKey.trim();
    if (cursorKey.trim()) body.cursor_api_key = cursorKey.trim();
    if (helperToken.trim()) body.helper_bot_token = helperToken.trim();
    try {
      await api.put('/api/settings', body);
      setTronKey('');
      setCursorKey('');
      setHelperToken('');
      setMemKey('');
      setGeminiKey('');
      setCfToken('');
      setMem({});
      setOk('設定已儲存。');
      await reload();
    } catch (e) {
      setActionError(errMsg(e));
    } finally {
      setSaving(false);
    }
  };


  const testCursor = async () => {
    setCursorTesting(true);
    setCursorTestOk('');
    setCursorTestErr('');
    try {
      const res = await api.post<{ ok: boolean; api_key_name?: string; user_email?: string; error?: string }>(
        '/api/settings/cursor/test',
        cursorKey.trim() ? { api_key: cursorKey.trim() } : {},
      );
      if (res.ok) {
        const who = [res.api_key_name, res.user_email].filter(Boolean).join(' / ');
        setCursorTestOk(`連線成功${who ? `（${who}）` : ''}`);
      } else {
        setCursorTestErr(res.error || '連線測試失敗');
      }
    } catch (e) {
      setCursorTestErr(errMsg(e));
    } finally {
      setCursorTesting(false);
    }
  };

  const changePassword = async () => {
    setPwError('');
    setPwOk('');
    if (!oldPw || !newPw) {
      setPwError('請輸入舊密碼與新密碼。');
      return;
    }
    if (newPw !== newPw2) {
      setPwError('兩次輸入的新密碼不一致。');
      return;
    }
    if (newPw.length < 8) {
      setPwError('新密碼至少 8 個字元。');
      return;
    }
    setPwSaving(true);
    try {
      await api.post('/api/change-password', { old_password: oldPw, new_password: newPw });
      setOldPw('');
      setNewPw('');
      setNewPw2('');
      setPwOk('密碼已變更。');
    } catch (e) {
      setPwError(errMsg(e));
    } finally {
      setPwSaving(false);
    }
  };

  return (
    <>
      <PageHead title="設定" desc="全域指令、外部服務與後台帳號安全。" />
      <ErrorBox message={error || actionError} />
      <OkBox message={ok} />
      {loading && !data ? (
        <Loading />
      ) : data ? (
        <div className="card">
          <h3>全域設定</h3>
          <Field label="全域指令 Global Instructions" hint="套用到所有帳號的共同規則，會與各帳號人格一起注入。">
            <textarea
              className="tall"
              value={globalInstructions ?? data.global_instructions ?? ''}
              onChange={(e) => setGlobalInstructions(e.target.value)}
              placeholder="例如：回覆一律用繁體中文；付款前必須…"
            />
          </Field>
          <div className="form-row">
            <Field label="Web Search URL" hint="搜尋工具使用的端點；留空停用或用預設。">
              <input
                type="url"
                value={webSearchUrl ?? data.web_search_url ?? ''}
                onChange={(e) => setWebSearchUrl(e.target.value)}
                placeholder="https://…"
              />
            </Field>
            <Field label="TRON 能量租借供應商" hint="轉帳 USDT 時租借能量的服務名稱/端點，依後端支援填寫。">
              <input
                type="text"
                value={energyProvider ?? data.energy_provider ?? ''}
                onChange={(e) => setEnergyProvider(e.target.value)}
                placeholder="例如：tronenergy / 自訂 URL"
              />
            </Field>
          </div>
          <div className="form-row">
            <Field
              label={`TronGrid API Key ${data.tron_grid_api_key_set ? '（已設定）' : '（未設定）'}`}
              hint="只寫不回顯；留空表示不變更。"
            >
              <input
                type="password"
                value={tronKey}
                onChange={(e) => setTronKey(e.target.value)}
                placeholder={data.tron_grid_api_key_set ? '••••••••（留空不變更）' : '填入 API Key'}
                autoComplete="off"
              />
            </Field>
            <Field
              label={`Cursor API Key ${data.cursor_api_key_set ? '（已設定）' : '（未設定）'}`}
              hint="Cursor Cloud Agents API 派工用（讓手機 Cursor App 看得到任務）；加密儲存、只寫不回顯，留空不變更。"
            >
              <div style={{ display: 'flex', gap: 8 }}>
                <input
                  type="password"
                  style={{ flex: 1 }}
                  value={cursorKey}
                  onChange={(e) => setCursorKey(e.target.value)}
                  placeholder={data.cursor_api_key_set ? '••••••••（留空不變更）' : '填入 Cursor API Key（key_...）'}
                  autoComplete="off"
                />
                <button className="btn" disabled={cursorTesting || saving || (!cursorKey.trim() && !data.cursor_api_key_set)} onClick={testCursor}>
                  {cursorTesting ? '測試中…' : '測試連線'}
                </button>
                {data.cursor_api_key_set ? (
                  <button
                    className="btn"
                    disabled={saving}
                    onClick={() => {
                      if (!window.confirm('確定要清除 Cursor API Key？清除後將退回本機 Cursor CLI 派工。')) return;
                      setSaving(true);
                      setActionError('');
                      api
                        .put('/api/settings', { cursor_api_key: '-' })
                        .then(async () => {
                          setCursorKey('');
                          setCursorTestOk('');
                          setCursorTestErr('');
                          setOk('Cursor API Key 已清除。');
                          await reload();
                        })
                        .catch((e) => setActionError(errMsg(e)))
                        .finally(() => setSaving(false));
                    }}
                  >
                    清除
                  </button>
                ) : null}
              </div>
              {cursorTestOk ? <div className="hint" style={{ color: 'var(--ok, #16a34a)', marginTop: 4 }}>{cursorTestOk}</div> : null}
              {cursorTestErr ? <div className="hint" style={{ color: 'var(--err, #dc2626)', marginTop: 4 }}>{cursorTestErr}</div> : null}
            </Field>
          </div>
          <div className="form-row">
            <Field label="Cursor 執行環境類型" hint="machine = 自架 My Machines worker（預設 vultr），pool = 自架 Worker Pool，cloud = Cursor 雲端 VM。">
              <select
                value={mv('cursor_env_type', 'machine')}
                onChange={(e) => setMem({ ...mem, cursor_env_type: e.target.value })}
              >
                <option value="machine">自架機器（My Machines）</option>
                <option value="pool">自架 Worker Pool</option>
                <option value="cloud">Cursor 雲端 VM</option>
              </select>
            </Field>
            <Field label="Cursor 機器 / Pool 名稱" hint="選擇 machine 或 pool 時必填（正式機為 vultr）；cloud 可留空。">
              <input
                type="text"
                value={mv('cursor_env_name', 'vultr')}
                onChange={(e) => setMem({ ...mem, cursor_env_name: e.target.value })}
                placeholder="vultr"
              />
            </Field>
          </div>
          <div className="form-row">
            <Field label="Cursor 預設儲存庫 URL" hint="未指定時預設使用 COGC 儲存庫（Cursor Origin 或 GitLab）。">
              <input
                type="url"
                value={mv('cursor_repo_url', 'https://origin.cursor.com/moumoux001/dc-cog-clone')}
                onChange={(e) => setMem({ ...mem, cursor_repo_url: e.target.value })}
                placeholder="https://origin.cursor.com/moumoux001/dc-cog-clone"
              />
            </Field>
            <Field label="Cursor 預設分支（Ref）" hint="開新任務時的起始分支或 commit SHA。">
              <input
                type="text"
                value={mv('cursor_repo_ref', 'master')}
                onChange={(e) => setMem({ ...mem, cursor_repo_ref: e.target.value })}
                placeholder="master"
              />
            </Field>
          </div>
          <div className="form-row">
            <Field label="Cursor 預設模型（選填）" hint="留空使用 Cursor 帳號預設模型。">
              <input
                type="text"
                value={mv('cursor_model', '')}
                onChange={(e) => setMem({ ...mem, cursor_model: e.target.value })}
                placeholder="留空＝預設（例如 claude-4.5-sonnet-thinking）"
              />
            </Field>
            <Field label="Cursor 多專案對應（選填）" hint="每行一筆：本機路徑=RepoURL@分支，供管理多個專案時自動對應。">
              <textarea
                rows={2}
                value={mv('cursor_project_repos', '')}
                onChange={(e) => setMem({ ...mem, cursor_project_repos: e.target.value })}
                placeholder="/var/www/html/dc-cog-clone=https://origin.cursor.com/moumoux001/dc-cog-clone@master"
              />
            </Field>
          </div>
          <Field
            label={`Telegram Inline 按鈕 Helper Bot Token ${data.helper_bot_token_set ? `（已設定${data.helper_bot_username ? `：@${data.helper_bot_username}` : ''}）` : '（未設定）'}`}
            hint="讓助理能送出可點擊的 Inline 按鈕：到 @BotFather 建立一個 Bot 並複製 Token 貼在這裡，再到 @BotFather 用 /setinline 對這個 Bot 開啟 Inline Mode。開啟後助理會以「via @Bot」的方式送出按鈕，不需要把 Bot 拉進群組，私訊也不需要先 /start。只寫不回顯，留空表示不變更。"
          >
            <div style={{ display: 'flex', gap: 8 }}>
              <input
                type="password"
                style={{ flex: 1 }}
                value={helperToken}
                onChange={(e) => setHelperToken(e.target.value)}
                placeholder={data.helper_bot_token_set ? '••••••••（留空不變更）' : '例如：123456789:AA...'}
                autoComplete="off"
              />
              {data.helper_bot_token_set ? (
                <button
                  className="btn"
                  disabled={saving}
                  onClick={() => {
                    if (!window.confirm('確定要清除 Helper Bot Token？清除後助理將無法送出 Inline 按鈕。')) return;
                    setSaving(true);
                    setActionError('');
                    api
                      .put('/api/settings', { helper_bot_token: '-' })
                      .then(async () => {
                        setHelperToken('');
                        setOk('Helper Bot Token 已清除。');
                        await reload();
                      })
                      .catch((e) => setActionError(errMsg(e)))
                      .finally(() => setSaving(false));
                  }}
                >
                  清除
                </button>
              ) : null}
            </div>
          </Field>
          <div className="form-row">
            <Field
              label="公開網址 Public Base URL（Mini App 用）"
              hint="例如 https://agent.pp888.win；用於產生一次性加密輸入表單（/tg-miniapp/secret）連結。"
            >
              <input
                type="url"
                value={publicBaseUrl ?? data.public_base_url ?? ''}
                onChange={(e) => setPublicBaseUrl(e.target.value)}
                placeholder="https://agent.pp888.win"
              />
            </Field>
            <Field
              label="Helper Bot Mini App Short Name（選填）"
              hint="若已在 @BotFather 用 /newapp 建立 Direct Link Mini App（指向 <Public Base URL>/tg-miniapp/secret），填入 short name（例如 vault）即可在 Telegram 內直接滑出原生 Mini App；留空則改用 HTTPS 連結按鈕。"
            >
              <input
                type="text"
                value={helperAppShortName ?? data.helper_bot_app_short_name ?? ''}
                onChange={(e) => setHelperAppShortName(e.target.value)}
                placeholder="例如：vault（選填）"
              />
            </Field>
          </div>
          <Field
            label="WalletConnect Project ID"
            hint="用於 WalletConnect v2 付款請求（免本機熱私鑰）。可至 https://cloud.reown.com 免費建立 Project ID，或由環境變數 TGAGENT_WC_PROJECT_ID 提供。"
          >
            <input
              type="text"
              value={wcProjectId ?? data.walletconnect_project_id ?? ''}
              onChange={(e) => setWcProjectId(e.target.value)}
              placeholder="填入 Reown / WalletConnect Project ID"
            />
          </Field>
          <h3 style={{ marginTop: 24 }}>長期記憶檢索</h3>
          <Field
            label="記憶模式"
            hint="legacy：每一輪注入所有已核准記憶（原本行為）。retrieval：前綴只放核心記憶（已釘選），依本輪訊息檢索出的相關記憶放在提示詞最後的尾段，不影響 prompt cache。"
          >
            <select
              value={mv('memory_retrieval_mode', 'legacy')}
              onChange={(e) => setMem({ ...mem, memory_retrieval_mode: e.target.value })}
            >
              <option value="legacy">legacy（原本行為）</option>
              <option value="retrieval">retrieval（核心記憶＋相關記憶檢索）</option>
            </select>
          </Field>
          <div className="form-row">
            <Field label="Embedding 服務" hint="auto：有填 Base URL 就用它，否則沿用帳號輔助／主模型（OpenAI 相容）的網址與金鑰。off：只用關鍵字比對。">
              <select
                value={mv('memory_embedding_provider') || 'auto'}
                onChange={(e) => setMem({ ...mem, memory_embedding_provider: e.target.value })}
              >
                <option value="auto">auto（自動沿用）</option>
                <option value="openai">OpenAI 相容（EastX）</option>
                <option value="ollama">Ollama</option>
                <option value="off">off（停用 embedding）</option>
              </select>
            </Field>
            <Field label="沿用模型 Profile 的網址與金鑰" hint="選填；選了就用該 Profile 的 Base URL 與 API Key，不必另外貼金鑰。">
              <select
                value={mv('memory_embedding_profile_id')}
                onChange={(e) => setMem({ ...mem, memory_embedding_profile_id: e.target.value })}
              >
                <option value="">（不指定）</option>
                {(profiles.data ?? []).map((p) => (
                  <option key={String(p.id)} value={String(p.id)}>
                    {p.name}（{p.provider} / {p.model}）
                  </option>
                ))}
              </select>
            </Field>
          </div>
          <div className="form-row">
            <Field label="Embedding Base URL" hint="選填；OpenAI 相容端點填到 /v1，Ollama 例如 http://host:11434。">
              <input
                type="text"
                value={mv('memory_embedding_base_url')}
                onChange={(e) => setMem({ ...mem, memory_embedding_base_url: e.target.value })}
              />
            </Field>
            <Field label="Embedding 模型" hint="OpenAI 相容預設 qwen3.7-text-embedding；Ollama 必填。">
              <input
                type="text"
                value={mv('memory_embedding_model')}
                onChange={(e) => setMem({ ...mem, memory_embedding_model: e.target.value })}
                placeholder="qwen3.7-text-embedding"
              />
            </Field>
          </div>
          <Field
            label={`Embedding API Key ${data.memory_embedding_api_key_set ? '（已設定）' : '（未設定，沿用 Profile 金鑰）'}`}
            hint="只寫不回顯；留空表示不變更。輸入 - 可清除。"
          >
            <input type="password" value={memKey} onChange={(e) => setMemKey(e.target.value)} autoComplete="off" />
          </Field>
          {data.memory_embedding_resolved ? (
            <p className="muted">
              目前解析結果：{data.memory_embedding_resolved.source === 'off'
                ? '未啟用 embedding（只用關鍵字比對）'
                : `${data.memory_embedding_resolved.provider} / ${data.memory_embedding_resolved.model} @ ${data.memory_embedding_resolved.base_url}（來源 ${data.memory_embedding_resolved.source}，金鑰${data.memory_embedding_resolved.has_key ? '已有' : '無'}）`}
            </p>
          ) : null}
          <div className="form-row">
            <Field label="每輪檢索記憶數 Top-K" hint="預設 6。">
              <input
                type="number"
                value={mv('memory_retrieval_top_k')}
                onChange={(e) => setMem({ ...mem, memory_retrieval_top_k: e.target.value })}
                placeholder="6"
              />
            </Field>
            <Field label="核心記憶上限（條數）" hint="預設 20。">
              <input
                type="number"
                value={mv('memory_core_max_items')}
                onChange={(e) => setMem({ ...mem, memory_core_max_items: e.target.value })}
                placeholder="20"
              />
            </Field>
            <Field label="核心記憶上限（字數）" hint="預設 1500 字。">
              <input
                type="number"
                value={mv('memory_core_max_runes')}
                onChange={(e) => setMem({ ...mem, memory_core_max_runes: e.target.value })}
                placeholder="1500"
              />
            </Field>
          </div>
          <Field label="學習判斷模型" hint="自動學習提案（含取代判斷）使用的模型；不指定時用輔助模型。">
            <select
              value={mv('memory_learning_profile_id')}
              onChange={(e) => setMem({ ...mem, memory_learning_profile_id: e.target.value })}
            >
              <option value="">（輔助模型）</option>
              {(profiles.data ?? []).map((p) => (
                <option key={String(p.id)} value={String(p.id)}>
                  {p.name}（{p.provider} / {p.model}）
                </option>
              ))}
            </select>
          </Field>
          <h3 style={{ marginTop: 24 }}>決策模型（Gemini Decision 2 / Clef-2）</h3>
          <Field
            label="決策引擎供應商"
            hint="用於快速機率判斷（選工具、群組選擇性回覆、記憶精排）。發生 429／逾時／錯誤時會自動熔斷 60 秒並無縫退回原本的輔助模型或關鍵字路徑。"
          >
            <select
              value={mv('decision_provider', 'off')}
              onChange={(e) => setMem({ ...mem, decision_provider: e.target.value })}
            >
              <option value="off">關閉（沿用現有模型）</option>
              <option value="gemini">Gemini Decision 2（Google Decisions API）</option>
              <option value="cloudflare">Cloudflare Clef-2（Workers AI）</option>
            </select>
          </Field>
          <div className="form-row">
            <Field
              label={`Gemini API Key ${data.gemini_api_key_set ? '（已設定）' : '（未設定）'}`}
              hint="只寫不回顯；留空不變更，輸入 - 可清除。"
            >
              <input
                type="password"
                value={geminiKey}
                onChange={(e) => setGeminiKey(e.target.value)}
                placeholder={data.gemini_api_key_set ? '••••••••（留空不變更）' : '填入 Google AI Studio API Key'}
                autoComplete="off"
              />
            </Field>
            <Field label="Gemini 決策模型" hint="預設 gemini-decision-2。">
              <input
                type="text"
                value={mv('gemini_decision_model')}
                onChange={(e) => setMem({ ...mem, gemini_decision_model: e.target.value })}
                placeholder="gemini-decision-2"
              />
            </Field>
          </div>
          <div className="form-row">
            <Field label="Cloudflare Account ID" hint="Workers AI 帳號 ID（使用 Clef-2 時必填）。">
              <input
                type="text"
                value={mv('cloudflare_account_id')}
                onChange={(e) => setMem({ ...mem, cloudflare_account_id: e.target.value })}
                placeholder="32 碼 Cloudflare Account ID"
              />
            </Field>
            <Field
              label={`Cloudflare API Token ${data.cloudflare_api_token_set ? '（已設定）' : '（未設定）'}`}
              hint="需具 Workers AI Read/Edit 權限；只寫不回顯，留空不變更，輸入 - 可清除。"
            >
              <input
                type="password"
                value={cfToken}
                onChange={(e) => setCfToken(e.target.value)}
                placeholder={data.cloudflare_api_token_set ? '••••••••（留空不變更）' : '填入 Cloudflare API Token'}
                autoComplete="off"
              />
            </Field>
          </div>
          <Field label="Cloudflare Clef 模型" hint="預設 @cf/cloudflare/clef-2（也可填 @cf/cloudflare/clef-flash）。">
            <input
              type="text"
              value={mv('clef_model')}
              onChange={(e) => setMem({ ...mem, clef_model: e.target.value })}
              placeholder="@cf/cloudflare/clef-2"
            />
          </Field>
          <div style={{ display: 'flex', flexWrap: 'wrap', gap: 16, marginBottom: 14 }}>
            <Toggle
              checked={mv('decision_tool_selection', 'false') === 'true'}
              onChange={(v) => setMem({ ...mem, decision_tool_selection: v ? 'true' : 'false' })}
              label="選工具使用決策模型"
            />
            <Toggle
              checked={mv('decision_selective_reply', 'false') === 'true'}
              onChange={(v) => setMem({ ...mem, decision_selective_reply: v ? 'true' : 'false' })}
              label="群組選擇性回覆使用決策模型"
            />
            <Toggle
              checked={mv('decision_memory_rerank', 'false') === 'true'}
              onChange={(v) => setMem({ ...mem, decision_memory_rerank: v ? 'true' : 'false' })}
              label="記憶檢索精排使用決策模型"
            />
          </div>
          <div className="form-row">
            <Field label="選工具門檻 (0-1)" hint="預設 0.5。">
              <input
                type="number"
                step="0.05"
                min="0.05"
                max="1"
                value={mv('decision_tool_threshold')}
                onChange={(e) => setMem({ ...mem, decision_tool_threshold: e.target.value })}
                placeholder="0.5"
              />
            </Field>
            <Field label="群組回覆門檻 (0-1)" hint="預設 0.7（同時須非指定特定人）。">
              <input
                type="number"
                step="0.05"
                min="0.05"
                max="1"
                value={mv('decision_reply_threshold')}
                onChange={(e) => setMem({ ...mem, decision_reply_threshold: e.target.value })}
                placeholder="0.7"
              />
            </Field>
            <Field label="記憶精排門檻 (0-1)" hint="預設 0.5。">
              <input
                type="number"
                step="0.05"
                min="0.05"
                max="1"
                value={mv('decision_memory_threshold')}
                onChange={(e) => setMem({ ...mem, decision_memory_threshold: e.target.value })}
                placeholder="0.5"
              />
            </Field>
            <Field label="記憶粗篩候選數" hint="預設 20。">
              <input
                type="number"
                min="1"
                max="500"
                value={mv('decision_memory_candidates')}
                onChange={(e) => setMem({ ...mem, decision_memory_candidates: e.target.value })}
                placeholder="20"
              />
            </Field>
          </div>
          <button className="btn btn-primary" disabled={saving} onClick={() => void save()}>
            {saving ? '儲存中…' : '儲存設定'}
          </button>
        </div>
      ) : null}

      <div className="card">
        <h3>變更後台密碼</h3>
        <ErrorBox message={pwError} />
        <OkBox message={pwOk} />
        <div className="form-row-3">
          <Field label="舊密碼">
            <input type="password" value={oldPw} onChange={(e) => setOldPw(e.target.value)} autoComplete="current-password" />
          </Field>
          <Field label="新密碼">
            <input type="password" value={newPw} onChange={(e) => setNewPw(e.target.value)} autoComplete="new-password" />
          </Field>
          <Field label="確認新密碼">
            <input type="password" value={newPw2} onChange={(e) => setNewPw2(e.target.value)} autoComplete="new-password" />
          </Field>
        </div>
        <button className="btn" disabled={pwSaving} onClick={() => void changePassword()}>
          {pwSaving ? '變更中…' : '變更密碼'}
        </button>
      </div>
    </>
  );
}
