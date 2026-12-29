import type { AgentJobStep } from './types';

export type PlanStepState = 'pending' | 'running' | 'done' | 'failed' | 'dropped';

export interface PlanStepView {
  key: string;
  label: string;
  text: string;
  state: PlanStepState;
  result: string;
  toolCalls: string;
  error: string;
  stop: string;
  addedByReplan: number; // 0 = original plan
  time: string;
}

export interface PlanRevision {
  count: number;
  reason: string;
  steps: string[];
  time: string;
}

export interface PlanNote {
  kind: string;
  text: string;
  time: string;
}

export interface PlanView {
  hasPlan: boolean;
  directReason: string;
  initialSteps: string[];
  steps: PlanStepView[];
  revisions: PlanRevision[];
  notes: PlanNote[];
  finished: boolean;
  finishSummary: string;
  earlyFinish: string;
  cursorHandoff: boolean;
  replans: number;
}

export const PLAN_STATE_LABELS: Record<PlanStepState, string> = {
  pending: '待執行',
  running: '執行中',
  done: '已完成',
  failed: '失敗',
  dropped: '重新規劃時移除',
};

function numbered(detail: string): string[] {
  const out: string[] = [];
  for (const line of detail.split('\n').slice(1)) {
    const m = /^\d+\.\s?(.*)$/.exec(line);
    if (m) out.push(m[1]);
    else if (out.length > 0 && line.trim() !== '') out[out.length - 1] += '\n' + line;
  }
  if (out.length === 0) {
    // Older format: "steps=3 list=a -> b -> c" or "steps=a -> b -> c".
    const m = /(?:list|steps)=(.*)$/s.exec(detail.split('\n')[0] ?? '');
    if (m) {
      const body = m[1].replace(/^\d+\s+list=/, '');
      if (body.trim()) return body.split(' -> ').map((s) => s.trim());
    }
  }
  return out;
}

function field(detail: string, name: string): string {
  const re = new RegExp('(?:^|\\s)' + name + '=([^\\s]*)');
  const m = re.exec(detail.split('\n')[0] ?? '');
  return m ? m[1] : '';
}

function reasonOf(detail: string): string {
  const first = detail.split('\n')[0] ?? '';
  const i = first.indexOf('reason=');
  return i >= 0 ? first.slice(i + 'reason='.length).trim() : first.trim();
}

function resultOf(detail: string): string {
  const marker = '\nresult:\n';
  const i = detail.indexOf(marker);
  return i >= 0 ? detail.slice(i + marker.length).trim() : '';
}

// buildPlanView reconstructs the plan, its progress, every executed step
// with its result, and replans from the recorded plan_* job steps.
export function buildPlanView(steps: AgentJobStep[]): PlanView {
  const view: PlanView = {
    hasPlan: false,
    directReason: '',
    initialSteps: [],
    steps: [],
    revisions: [],
    notes: [],
    finished: false,
    finishSummary: '',
    earlyFinish: '',
    cursorHandoff: false,
    replans: 0,
  };
  let queue: PlanStepView[] = [];
  let current: PlanStepView | null = null;
  let replanNo = 0;
  let counter = 0;

  const makeStep = (text: string, addedByReplan: number): PlanStepView => ({
    key: `p${counter++}`,
    label: '',
    text,
    state: 'pending',
    result: '',
    toolCalls: '',
    error: '',
    stop: '',
    addedByReplan,
    time: '',
  });

  for (const st of steps) {
    if (!st.kind.startsWith('plan_')) continue;
    const d = st.summary ?? '';
    switch (st.kind) {
      case 'plan_created':
        view.hasPlan = true;
        view.initialSteps = numbered(d);
        queue = view.initialSteps.map((t) => makeStep(t, 0));
        view.steps.push(...queue);
        break;
      case 'plan_step_start': {
        const m = /^step=(\d+)\/(\d+)\s?([\s\S]*)$/.exec(d);
        const text = m ? m[3].trim() : d;
        let next: PlanStepView | undefined = queue.shift();
        if (!next || (text && next.text !== text)) {
          if (next) queue.unshift(next);
          next = view.steps.find((s) => s.state === 'pending' && s.text === text);
          if (next) queue = queue.filter((s) => s !== next);
        }
        if (!next) {
          next = makeStep(text, replanNo);
          view.steps.push(next);
        }
        next.state = 'running';
        next.time = st.created_at;
        current = next;
        break;
      }
      case 'plan_step_end': {
        const target: PlanStepView | null = current ?? [...view.steps].reverse().find((s) => s.state === 'running') ?? null;
        if (target) {
          target.result = resultOf(d);
          target.toolCalls = field(d, 'tool_calls');
          target.error = field(d, 'err');
          target.stop = field(d, 'stop');
          target.state = target.error || st.is_error ? 'failed' : 'done';
        }
        current = null;
        break;
      }
      case 'plan_replan': {
        replanNo++;
        const revised = numbered(d);
        view.revisions.push({ count: Number(field(d, 'count')) || replanNo, reason: reasonOf(d), steps: revised, time: st.created_at });
        for (const s of queue) s.state = 'dropped';
        queue = revised.map((t) => makeStep(t, replanNo));
        view.steps.push(...queue);
        break;
      }
      case 'plan_early_finish':
        view.earlyFinish = d.trim() || '已有答案';
        for (const s of queue) s.state = 'dropped';
        queue = [];
        break;
      case 'plan_finish':
        view.finished = true;
        view.finishSummary = d.trim();
        view.replans = Number(field(d, 'replans')) || replanNo;
        break;
      case 'plan_cursor_handoff':
        view.cursorHandoff = true;
        view.notes.push({ kind: st.kind, text: d, time: st.created_at });
        break;
      case 'plan_skip':
      case 'plan_fallback':
        if (!view.hasPlan) view.directReason = `${st.kind === 'plan_skip' ? '直接回覆' : '改用直接處理'}（${d.trim()}）`;
        break;
      default:
        view.notes.push({ kind: st.kind, text: d, time: st.created_at });
    }
  }
  let n = 0;
  for (const s of view.steps) {
    if (s.state !== 'dropped') s.label = String(++n);
  }
  return view;
}

export function planProgressText(v: PlanView): string {
  const active = v.steps.filter((s) => s.state !== 'dropped');
  const done = active.filter((s) => s.state === 'done' || s.state === 'failed').length;
  const running = active.find((s) => s.state === 'running');
  let t = `已完成 ${done} / ${active.length} 步`;
  if (running) t += `，正在執行第 ${running.label} 步`;
  else if (v.finished) t += '，計劃已結束';
  else if (v.earlyFinish) t += '，提早結束';
  else if (v.cursorHandoff) t += '，已交給 Cursor';
  if (v.revisions.length > 0) t += `，重新規劃 ${v.revisions.length} 次`;
  return t;
}
