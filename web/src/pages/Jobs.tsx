import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { api, asArray, errMsg } from '../api';
import type { AgentJob, AgentJobDetail, AgentJobStep } from '../types';
import PlanPanel from './PlanPanel';
import { Badge, Empty, ErrorBox, Loading, PageHead } from '../ui';

const STATUS_LABELS: Record<string, string> = {
  running: '執行中',
  waiting_input: '等待輸入',
  done: '已完成',
  failed: '失敗',
  canceling: '中止中',
  canceled: '已中止',
};

const TRIGGER_LABELS: Record<string, string> = {
  telegram_dm: '私訊',
  telegram_group: '群組',
  cron: '排程',
  routine: '排程',
  heartbeat: '巡檢',
  secret_callback: '密鑰回呼',
  ask_reply: '回覆確認',
  handoff: '轉交',
  subagent: '子任務',
};

const STEP_KIND_LABELS: Record<string, { label: string; tone: 'ok' | 'warn' | 'err' | 'muted' | 'info' }> = {
  model_start: { label: '模型開始', tone: 'info' },
  model_end: { label: '模型回應', tone: 'info' },
  tool_start: { label: '工具呼叫', tone: 'warn' },
  tool_end: { label: '工具結果', tone: 'ok' },
  assistant_text: { label: '進度回覆', tone: 'muted' },
  thought: { label: '內心獨白', tone: 'muted' },
  status: { label: '狀態變更', tone: 'warn' },
  error: { label: '錯誤', tone: 'err' },
  plan_skip: { label: '不規劃，直接處理', tone: 'muted' },
  plan_fallback: { label: '規劃失敗，改用直接處理', tone: 'warn' },
  plan_signal_text: { label: '模型以文字提出計劃', tone: 'info' },
  plan_created: { label: '提出計劃', tone: 'info' },
  plan_carry_first_pass: { label: '帶入規劃前查到的結果', tone: 'muted' },
  plan_step_start: { label: '計劃步驟開始', tone: 'info' },
  plan_step_end: { label: '計劃步驟完成', tone: 'ok' },
  plan_continue: { label: '照原計劃繼續', tone: 'muted' },
  plan_replan: { label: '重新規劃', tone: 'warn' },
  plan_replan_err: { label: '重新規劃檢查失敗', tone: 'warn' },
  plan_replan_retry: { label: '重新規劃重試', tone: 'warn' },
  plan_replan_capped: { label: '重新規劃已達上限', tone: 'warn' },
  plan_early_finish: { label: '計劃提早結束', tone: 'ok' },
  plan_cursor_handoff: { label: '計劃中交給 Cursor', tone: 'warn' },
  plan_synth_retry: { label: '整理回覆重試', tone: 'warn' },
  plan_finish: { label: '計劃結束', tone: 'ok' },
};

function statusBadgeTone(status: string): 'ok' | 'warn' | 'err' | 'muted' | 'info' {
  switch (status) {
    case 'running':
      return 'info';
    case 'waiting_input':
      return 'warn';
    case 'done':
      return 'ok';
    case 'failed':
      return 'err';
    case 'canceling':
      return 'warn';
    case 'canceled':
      return 'muted';
    default:
      return 'muted';
  }
}

function isLiveStatus(status: string): boolean {
  return status === 'running' || status === 'waiting_input' || status === 'canceling';
}

function formatDuration(startedAt: string, finishedAt: string, nowMs: number): string {
  const s = Date.parse(startedAt);
  if (Number.isNaN(s)) return '—';
  const e = finishedAt ? Date.parse(finishedAt) : nowMs;
  const diffSec = Math.max(0, Math.floor((e - s) / 1000));
  if (diffSec < 60) return `${diffSec}s`;
  const m = Math.floor(diffSec / 60);
  const sec = diffSec % 60;
  if (m < 60) return `${m}m ${sec}s`;
  const h = Math.floor(m / 60);
  return `${h}h ${m % 60}m`;
}

function formatTime(iso: string): string {
  if (!iso) return '—';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toLocaleTimeString('zh-TW', { hour12: false });
}

function formatDateTime(iso: string): string {
  if (!iso) return '—';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  return d.toLocaleString('zh-TW', { hour12: false });
}

interface SSEPayload {
  type: 'job_started' | 'job_updated' | 'job_finished' | 'step';
  job?: AgentJob;
  step?: AgentJobStep;
}

export default function JobsPage() {
  const [jobs, setJobs] = useState<AgentJob[]>([]);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState('');
  const [statusFilter, setStatusFilter] = useState<string>('');
  const [selectedId, setSelectedId] = useState<string | null>(null);
  const [steps, setSteps] = useState<AgentJobStep[]>([]);
  const [stepsLoading, setStepsLoading] = useState(false);
  const [sseState, setSseState] = useState<'connecting' | 'live' | 'reconnecting'>('connecting');
  // Jobs the operator asked to cancel; kept until the job leaves a live status
  // (job_finished), so the button stays disabled and shows「中止中…」.
  const [cancelRequested, setCancelRequested] = useState<Record<string, boolean>>({});
  const [nowMs, setNowMs] = useState(() => Date.now());

  const selectedIdRef = useRef<string | null>(null);
  selectedIdRef.current = selectedId;

  useEffect(() => {
    const t = window.setInterval(() => setNowMs(Date.now()), 1000);
    return () => window.clearInterval(t);
  }, []);

  const loadJobs = useCallback(async () => {
    setError('');
    try {
      const qs = statusFilter ? `?limit=80&status=${encodeURIComponent(statusFilter)}` : '?limit=80';
      const list = await api.get<AgentJob[]>(`/api/jobs${qs}`).then(asArray);
      setJobs(list);
      setSelectedId((prev) => {
        if (prev && list.some((j) => j.id === prev)) return prev;
        const live = list.find((j) => isLiveStatus(j.status));
        return live?.id ?? list[0]?.id ?? null;
      });
    } catch (e) {
      setError(errMsg(e));
    } finally {
      setLoading(false);
    }
  }, [statusFilter]);

  useEffect(() => {
    setLoading(true);
    void loadJobs();
  }, [loadJobs]);

  const loadDetail = useCallback(async (id: string) => {
    setStepsLoading(true);
    try {
      const detail = await api.get<AgentJobDetail>(`/api/jobs/${encodeURIComponent(id)}`);
      if (selectedIdRef.current === id) {
        setSteps(asArray(detail.steps));
        if (detail.job) {
          setJobs((prev) => {
            const idx = prev.findIndex((j) => j.id === detail.job.id);
            if (idx < 0) return [detail.job, ...prev];
            const next = [...prev];
            next[idx] = detail.job;
            return next;
          });
        }
      }
    } catch (e) {
      setError(errMsg(e));
    } finally {
      setStepsLoading(false);
    }
  }, []);

  useEffect(() => {
    if (!selectedId) {
      setSteps([]);
      return;
    }
    void loadDetail(selectedId);
  }, [selectedId, loadDetail]);

  useEffect(() => {
    setSseState('connecting');
    const es = new EventSource('/api/jobs/stream', { withCredentials: true });

    es.onopen = () => setSseState('live');
    es.onerror = () => setSseState('reconnecting');

    const handleJobEvent = (raw: string) => {
      try {
        const ev = JSON.parse(raw) as SSEPayload;
        if (ev.job) {
          const incoming = ev.job;
          setJobs((prev) => {
            const idx = prev.findIndex((j) => j.id === incoming.id);
            if (idx < 0) {
              return [incoming, ...prev].slice(0, 120);
            }
            const next = [...prev];
            next[idx] = incoming;
            return next;
          });
          if (ev.type === 'job_started' && !selectedIdRef.current) {
            setSelectedId(incoming.id);
          }
        }
        if (ev.step && ev.step.job_id === selectedIdRef.current) {
          const incomingStep = ev.step;
          setSteps((prev) => {
            if (prev.some((s) => s.id === incomingStep.id && incomingStep.id > 0)) {
              return prev;
            }
            return [...prev, incomingStep];
          });
        }
      } catch {
        // ignore malformed event payload
      }
    };

    const onEvent = (e: MessageEvent) => handleJobEvent(String(e.data || ''));
    es.addEventListener('job_started', onEvent);
    es.addEventListener('job_updated', onEvent);
    es.addEventListener('job_finished', onEvent);
    es.addEventListener('step', onEvent);

    return () => {
      es.close();
    };
  }, []);

  const cancelJob = async (id: string) => {
    setCancelRequested((prev) => ({ ...prev, [id]: true }));
    setError('');
    try {
      await api.post(`/api/jobs/${encodeURIComponent(id)}/cancel`);
    } catch (e) {
      setError(errMsg(e));
      setCancelRequested((prev) => {
        const next = { ...prev };
        delete next[id];
        return next;
      });
    }
  };

  const isCanceling = (j: AgentJob) =>
    isLiveStatus(j.status) && (j.status === 'canceling' || Boolean(cancelRequested[j.id]));

  const sortedJobs = useMemo(() => {
    const filtered = statusFilter ? jobs.filter((j) => j.status === statusFilter) : jobs;
    return [...filtered].sort((a, b) => {
      const al = isLiveStatus(a.status) ? 0 : 1;
      const bl = isLiveStatus(b.status) ? 0 : 1;
      if (al !== bl) return al - bl;
      return b.started_at.localeCompare(a.started_at);
    });
  }, [jobs, statusFilter]);

  const runningCount = useMemo(() => jobs.filter((j) => isLiveStatus(j.status)).length, [jobs]);
  const selectedJob = useMemo(() => jobs.find((j) => j.id === selectedId) ?? null, [jobs, selectedId]);

  return (
    <div>
      <PageHead
        title="Jobs 任務追蹤"
        desc="即時監控 Agent 每一輪 ReAct Loop 思考、工具呼叫、耗時與狀態，支援手動中止執行中任務。"
        actions={
          <>
            <span className={`sse-pill sse-${sseState}`}>
              <span className="sse-dot" />
              {sseState === 'live' ? 'SSE 即時連線中' : sseState === 'connecting' ? 'SSE 連線中…' : 'SSE 重新連線中…'}
            </span>
            <button className="btn btn-sm" onClick={() => void loadJobs()}>
              重新整理
            </button>
          </>
        }
      />

      <ErrorBox message={error} />

      <div className="toolbar" style={{ marginBottom: 14 }}>
        {[
          { key: '', label: `全部 (${jobs.length})` },
          { key: 'running', label: `執行中 (${runningCount})` },
          { key: 'waiting_input', label: '等待輸入' },
          { key: 'done', label: '已完成' },
          { key: 'failed', label: '失敗' },
          { key: 'canceled', label: '已中止' },
        ].map((f) => (
          <button
            key={f.key || 'all'}
            className={`btn btn-sm${statusFilter === f.key ? ' btn-primary' : ''}`}
            onClick={() => setStatusFilter(f.key)}
          >
            {f.label}
          </button>
        ))}
      </div>

      {loading ? (
        <Loading text="載入任務列表…" />
      ) : sortedJobs.length === 0 ? (
        <Empty text="目前沒有符合條件的任務紀錄。當 Agent 開始處理對話或排程時，這裡會即時顯示每一輪 Loop。" />
      ) : (
        <div className="jobs-split">
          <div className="jobs-list">
            {sortedJobs.map((j) => {
              const live = isLiveStatus(j.status);
              const active = j.id === selectedId;
              return (
                <div
                  key={j.id}
                  className={`job-item${active ? ' active' : ''}${live ? ' live' : ''}`}
                  onClick={() => setSelectedId(j.id)}
                >
                  <div className="job-item-head">
                    <div className="job-item-status">
                      {live && <span className="pulse-dot" />}
                      <Badge tone={statusBadgeTone(j.status)}>{STATUS_LABELS[j.status] ?? j.status}</Badge>
                      <span className="badge">{TRIGGER_LABELS[j.trigger_source] ?? (j.trigger_source || '未知')}</span>
                    </div>
                    <span className="mono small muted">{formatDuration(j.started_at, j.finished_at, nowMs)}</span>
                  </div>
                  <div className="job-item-title">
                    {j.chat_title || (j.chat_id ? `Chat ${j.chat_id}` : j.account_id)}
                  </div>
                  <div className="job-item-prompt">{j.user_prompt || '（無提示詞）'}</div>
                  <div className="job-item-meta">
                    <span>Loop {j.iteration_count} · 工具 {j.tool_call_count}</span>
                    <span>{formatTime(j.started_at)}</span>
                  </div>
                  {live && (
                    <div className="job-item-actions" onClick={(e) => e.stopPropagation()}>
                      <button
                        className="btn btn-sm btn-danger"
                        disabled={isCanceling(j)}
                        onClick={() => void cancelJob(j.id)}
                      >
                        {isCanceling(j) ? '中止中…' : '中止任務'}
                      </button>
                    </div>
                  )}
                </div>
              );
            })}
          </div>

          <div className="jobs-detail">
            {!selectedJob ? (
              <Empty text="請從左側選擇一個任務以檢視每輪 Loop 詳情。" />
            ) : (
              <>
                <div className="card">
                  <div className="job-detail-head">
                    <div>
                      <div className="job-item-status" style={{ marginBottom: 6 }}>
                        {isLiveStatus(selectedJob.status) && <span className="pulse-dot" />}
                        <Badge tone={statusBadgeTone(selectedJob.status)}>
                          {STATUS_LABELS[selectedJob.status] ?? selectedJob.status}
                        </Badge>
                        <span className="badge">
                          {TRIGGER_LABELS[selectedJob.trigger_source] ?? selectedJob.trigger_source}
                        </span>
                        <span className="mono small muted">#{selectedJob.id.slice(0, 12)}</span>
                      </div>
                      <h2>{selectedJob.chat_title || (selectedJob.chat_id ? `Chat ${selectedJob.chat_id}` : selectedJob.account_id)}</h2>
                    </div>
                    <div className="row-actions">
                      {isLiveStatus(selectedJob.status) && (
                        <button
                          className="btn btn-sm btn-danger"
                          disabled={isCanceling(selectedJob)}
                          onClick={() => void cancelJob(selectedJob.id)}
                        >
                          {isCanceling(selectedJob) ? '中止中…' : '中止任務'}
                        </button>
                      )}
                    </div>
                  </div>

                  <div className="job-meta-grid">
                    <div><span className="muted small">開始時間</span><div className="mono small">{formatDateTime(selectedJob.started_at)}</div></div>
                    <div><span className="muted small">耗時</span><div className="mono small">{formatDuration(selectedJob.started_at, selectedJob.finished_at, nowMs)}</div></div>
                    <div><span className="muted small">Loop / 工具</span><div className="mono small">{selectedJob.iteration_count} 輪 / {selectedJob.tool_call_count} 次</div></div>
                    <div><span className="muted small">帳號 / Chat</span><div className="mono small">{selectedJob.account_id} / {selectedJob.chat_id || '—'}</div></div>
                    <div><span className="muted small">記憶編輯 / 上下文 Token</span><div className="mono small">{selectedJob.memory_edits ?? 0} 次 / {(selectedJob.context_tokens ?? 0).toLocaleString()}</div></div>
                  </div>

                  {selectedJob.user_prompt && (
                    <div className="job-box">
                      <div className="muted small" style={{ marginBottom: 4 }}>輸入提示</div>
                      <div className="pre-wrap small">{selectedJob.user_prompt}</div>
                    </div>
                  )}
                  {selectedJob.error_text && (
                    <div className="alert alert-error" style={{ marginTop: 10, marginBottom: 0 }}>
                      <strong>錯誤：</strong> {selectedJob.error_text}
                    </div>
                  )}
                  {selectedJob.final_reply && (
                    <div className="job-box" style={{ marginTop: 10 }}>
                      <div className="muted small" style={{ marginBottom: 4 }}>最終回覆預覽</div>
                      <div className="pre-wrap small">{selectedJob.final_reply}</div>
                    </div>
                  )}
                </div>

                <PlanPanel steps={steps} />

                <div className="card">
                  <div className="page-head" style={{ marginBottom: 12 }}>
                    <h3>Loop 執行時間軸（{steps.length} 步）</h3>
                    <button className="btn btn-sm" onClick={() => void loadDetail(selectedJob.id)}>
                      重載步驟
                    </button>
                  </div>
                  {stepsLoading && steps.length === 0 ? (
                    <Loading text="載入步驟…" />
                  ) : steps.length === 0 ? (
                    <div className="muted small">尚無步驟紀錄。</div>
                  ) : (
                    <div className="step-timeline">
                      {steps.map((st, idx) => {
                        const meta = STEP_KIND_LABELS[st.kind] ?? { label: st.kind, tone: 'muted' as const };
                        const tone = st.is_error ? 'err' : meta.tone;
                        return (
                          <div key={st.id || `${st.seq}-${idx}`} className={`step-row${st.is_error ? ' is-error' : ''}`}>
                            <div className="step-head">
                              <div className="job-item-status">
                                <span className="mono small muted">#{st.seq || idx + 1}</span>
                                {st.iteration > 0 && <span className="badge">Loop {st.iteration}</span>}
                                <Badge tone={tone}>{meta.label}</Badge>
                                {st.tool_name && <code className="step-tool">{st.tool_name}</code>}
                              </div>
                              <div className="mono small muted">
                                {st.duration_ms > 0 ? `${st.duration_ms}ms · ` : ''}
                                {formatTime(st.created_at)}
                              </div>
                            </div>
                            {st.summary && !st.reasoning && <div className="step-summary pre-wrap mono small">{st.summary}</div>}
                            {st.reasoning && (
                              <details className="step-summary" style={{ marginTop: 4 }}>
                                <summary className="small muted" style={{ cursor: 'pointer' }}>展開內心獨白（僅後台除錯可見）</summary>
                                <div className="pre-wrap mono small" style={{ marginTop: 6 }}>{st.reasoning}</div>
                              </details>
                            )}
                          </div>
                        );
                      })}
                    </div>
                  )}
                </div>
              </>
            )}
          </div>
        </div>
      )}
    </div>
  );
}
