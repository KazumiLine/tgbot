import { useMemo } from 'react';
import type { AgentJobStep } from '../types';
import { Badge } from '../ui';
import { buildPlanView, PLAN_STATE_LABELS, planProgressText, type PlanStepState } from '../planView';

function stateTone(s: PlanStepState): 'ok' | 'warn' | 'err' | 'muted' | 'info' {
  switch (s) {
    case 'done':
      return 'ok';
    case 'running':
      return 'info';
    case 'failed':
      return 'err';
    case 'dropped':
      return 'muted';
    default:
      return 'warn';
  }
}

const NOTE_LABELS: Record<string, string> = {
  plan_carry_first_pass: '帶入規劃前查到的結果',
  plan_signal_text: '模型以文字提出計劃',
  plan_replan_err: '重新規劃檢查失敗',
  plan_replan_retry: '重新規劃重試',
  plan_replan_capped: '重新規劃已達上限',
  plan_continue: '照原計劃繼續',
  plan_synth_retry: '整理回覆重試',
};

export default function PlanPanel({ steps }: { steps: AgentJobStep[] }) {
  const view = useMemo(() => buildPlanView(steps), [steps]);
  const anyPlanEvent = steps.some((s) => s.kind.startsWith('plan_'));
  if (!anyPlanEvent) return null;
  if (!view.hasPlan) {
    return (
      <div className="card plan-panel">
        <h3 style={{ marginBottom: 8 }}>計劃（Plan）</h3>
        <div className="muted small">這次沒有規劃，直接處理。{view.directReason}</div>
      </div>
    );
  }
  return (
    <div className="card plan-panel">
      <div className="page-head" style={{ marginBottom: 8 }}>
        <h3>計劃（Plan）</h3>
        <span className="small">{planProgressText(view)}</span>
      </div>

      <div className="job-box">
        <div className="muted small" style={{ marginBottom: 4 }}>原始計劃（共 {view.initialSteps.length} 步）</div>
        <ol className="plan-list">
          {view.initialSteps.map((t, i) => (
            <li key={i} className="pre-wrap small">{t}</li>
          ))}
        </ol>
      </div>

      {view.revisions.map((r, i) => (
        <div className="job-box" key={i} style={{ marginTop: 8 }}>
          <div className="muted small" style={{ marginBottom: 4 }}>
            第 {r.count} 次重新規劃{r.reason ? `：${r.reason}` : ''}
          </div>
          <div className="muted small">修改後的剩餘步驟：</div>
          <ol className="plan-list">
            {r.steps.map((t, j) => (
              <li key={j} className="pre-wrap small">{t}</li>
            ))}
          </ol>
        </div>
      ))}

      <div className="muted small" style={{ margin: '10px 0 6px' }}>每一步的執行與結果</div>
      <div className="step-timeline">
        {view.steps.map((s) => (
          <div key={s.key} className={`step-row plan-step${s.state === 'failed' ? ' is-error' : ''}${s.state === 'dropped' ? ' is-dropped' : ''}`}>
            <div className="step-head">
              <div className="job-item-status">
                <span className="mono small muted">{s.label ? `第 ${s.label} 步` : '—'}</span>
                <Badge tone={stateTone(s.state)}>{PLAN_STATE_LABELS[s.state]}</Badge>
                {s.addedByReplan > 0 && <span className="badge">第 {s.addedByReplan} 次重新規劃加入</span>}
                {s.toolCalls && <span className="mono small muted">工具 {s.toolCalls} 次</span>}
              </div>
            </div>
            <div className="pre-wrap small" style={{ marginTop: 4 }}>{s.text}</div>
            {s.error && <div className="small" style={{ marginTop: 4 }}>錯誤：{s.error}</div>}
            {s.stop && <div className="muted small" style={{ marginTop: 4 }}>停止原因：{s.stop}</div>}
            {s.result && (
              <div className="step-summary pre-wrap small">
                <div className="muted small">這一步的結果</div>
                {s.result}
              </div>
            )}
            {s.state === 'done' && !s.result && <div className="muted small" style={{ marginTop: 4 }}>（沒有記錄結果）</div>}
          </div>
        ))}
      </div>

      {(view.earlyFinish || view.cursorHandoff || view.finished || view.notes.length > 0) && (
        <div className="job-box" style={{ marginTop: 8 }}>
          {view.earlyFinish && <div className="small">提早結束：{view.earlyFinish}</div>}
          {view.cursorHandoff && <div className="small">計劃中途交給 Cursor，計劃在此結束。</div>}
          {view.finished && <div className="small">計劃結束{view.finishSummary ? `（${view.finishSummary}）` : ''}</div>}
          {view.notes
            .filter((n) => n.kind !== 'plan_cursor_handoff')
            .map((n, i) => (
              <div key={i} className="muted small">
                {NOTE_LABELS[n.kind] ?? n.kind}：{n.text}
              </div>
            ))}
        </div>
      )}
    </div>
  );
}
