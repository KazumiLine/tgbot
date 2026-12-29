import { useState, type ChangeEvent } from 'react';
import { api, errMsg } from '../api';
import type { ChatPolicy, Settings } from '../types';
import { ErrorBox, Field, Loading, OkBox, PageHead, useLoad } from '../ui';

export type SamplingKey = 'sampling_interval_min' | 'debounce_sec' | 'lookback_count' | 'max_concurrent_sessions';
type DefaultKey =
  | 'chat_default_sampling_interval_min'
  | 'chat_default_debounce_sec'
  | 'chat_default_lookback_count'
  | 'chat_default_max_concurrent_sessions';

export const samplingModes: Record<string, string> = {
  realtime: '即時',
  interval: '定時批次',
  mention_only: '僅被標記或回覆',
};

interface NumericSpec {
  key: SamplingKey;
  globalKey: DefaultKey;
  label: string;
  unit: string;
  max: number;
  def: number;
  hint: string;
}

export const samplingSpecs: NumericSpec[] = [
  {
    key: 'sampling_interval_min',
    globalKey: 'chat_default_sampling_interval_min',
    label: '批次間隔（分鐘）',
    unit: '分鐘',
    max: 1440,
    def: 5,
    hint: '定時批次模式下，每隔幾分鐘一次判斷累積的訊息。',
  },
  {
    key: 'debounce_sec',
    globalKey: 'chat_default_debounce_sec',
    label: '合併等待時間（秒）',
    unit: '秒',
    max: 60,
    def: 5,
    hint: '即時模式下，等待連續訊息發送完畢再一起判斷。',
  },
  {
    key: 'lookback_count',
    globalKey: 'chat_default_lookback_count',
    label: '回撈訊息筆數',
    unit: '則',
    max: 200,
    def: 20,
    hint: '開始判斷時，往回讀取的歷史訊息筆數。',
  },
  {
    key: 'max_concurrent_sessions',
    globalKey: 'chat_default_max_concurrent_sessions',
    label: '同時執行的 Session 上限',
    unit: '個',
    max: 10,
    def: 2,
    hint: '每個聊天室最多同時執行幾個 Session，超過的會排隊等待。',
  },
];

function parseIntValue(v: string): number | null {
  const s = v.trim();
  if (!/^[+-]?\d+$/.test(s)) return null;
  const n = Number(s);
  return Number.isSafeInteger(n) ? n : null;
}

export function globalMode(settings: Settings | null): string {
  const m = (settings?.chat_default_sampling_mode ?? '').trim().toLowerCase();
  return m === 'realtime' || m === 'interval' || m === 'mention_only' ? m : 'realtime';
}

function globalNumber(settings: Settings | null, spec: NumericSpec): number {
  const n = parseIntValue(settings?.[spec.globalKey] ?? '');
  return n !== null && n >= 1 && n <= spec.max ? n : spec.def;
}

function effectiveMode(mode: string, selective: boolean, settings: Settings | null): string {
  if (mode) return mode;
  if (!selective) return 'realtime';
  return globalMode(settings);
}

// Invalid number input is exposed by browsers as an empty string; keep it invalid.
function inputValue(e: ChangeEvent<HTMLInputElement>): string {
  return e.target.validity.badInput ? '無效數值' : e.target.value;
}

export type SamplingDraft = Record<SamplingKey, string> & { sampling_mode: string };

export function initialSampling(p: ChatPolicy | null): SamplingDraft {
  const d: SamplingDraft = {
    sampling_mode: p?.sampling_mode ?? '',
    sampling_interval_min: '',
    debounce_sec: '',
    lookback_count: '',
    max_concurrent_sessions: '',
  };
  for (const s of samplingSpecs) {
    const v = p?.[s.key];
    if (v) d[s.key] = String(v);
  }
  return d;
}

export function samplingPayload(
  d: SamplingDraft,
): { error: string; values?: Record<SamplingKey, number> & { sampling_mode: string } } {
  if (!['', 'realtime', 'interval', 'mention_only'].includes(d.sampling_mode)) {
    return { error: '請選擇有效的採樣模式。' };
  }
  const nums = {} as Record<SamplingKey, number>;
  for (const s of samplingSpecs) {
    const raw = d[s.key].trim();
    const n = raw === '' ? 0 : parseIntValue(raw);
    if (n === null || n < 0 || n > s.max) {
      return { error: `${s.label}必須是 0 到 ${s.max} 的整數；0 或留空表示使用通用設定。` };
    }
    nums[s.key] = n;
  }
  return { error: '', values: { sampling_mode: d.sampling_mode, ...nums } };
}

function modeDescription(mode: string, interval: number): string {
  return mode === 'interval' ? `定時批次，每 ${interval} 分鐘` : samplingModes[mode] ?? mode;
}

export function SamplingFields({
  policy,
  draft,
  setDraft,
  selective,
  settings,
  settingsError,
}: {
  policy: ChatPolicy | null;
  draft: SamplingDraft;
  setDraft: (d: SamplingDraft) => void;
  selective: boolean;
  settings: Settings | null;
  settingsError?: string;
}) {
  const mode = effectiveMode(draft.sampling_mode, selective, settings);
  const intervalSpec = samplingSpecs[0];
  const inherited = modeDescription(effectiveMode('', selective, settings), globalNumber(settings, intervalSpec));
  const intervalRaw = draft.sampling_interval_min.trim();
  const intervalValue = intervalRaw === '' ? 0 : parseIntValue(intervalRaw);
  const intervalInvalid = intervalValue === null || intervalValue < 0 || intervalValue > 1440;
  const visible = samplingSpecs.filter(
    (s) => s.key !== 'sampling_interval_min' || mode === 'interval' || intervalInvalid,
  );

  return (
    <section style={{ borderTop: '1px solid var(--border)', margin: '16px 0', paddingTop: 14 }}>
      <h3 style={{ marginTop: 0 }}>採樣與 Session</h3>
      <p className="muted small" style={{ marginBottom: 12 }}>
        數值填 0 或留空表示使用通用設定。被標記、被回覆或按下按鈕時，無論採樣模式為何都會立即處理。
      </p>
      {settingsError && <ErrorBox message={`無法載入聊天室通用設定：${settingsError}`} />}
      <Field
        label="採樣模式"
        hint={
          !draft.sampling_mode && !selective
            ? '目前未啟用選擇性回覆，沿用舊有行為使用即時模式；可在上方明確選擇其他模式。'
            : '選擇「用通用設定」會套用「聊天室管理 → 預設值」中的設定。'
        }
      >
        <select
          value={draft.sampling_mode}
          onChange={(e) => setDraft({ ...draft, sampling_mode: e.target.value })}
        >
          <option value="">用通用設定（目前：{inherited}）</option>
          <option value="realtime">即時</option>
          <option value="interval">定時批次</option>
          <option value="mention_only">僅被標記或回覆</option>
        </select>
      </Field>
      <div className="form-row">
        {visible.map((s) => (
          <Field
            key={s.key}
            label={s.label}
            hint={`${s.hint}範圍 0–${s.max}；0 或留空＝通用設定（${globalNumber(settings, s)}${s.unit}）。`}
          >
            <input
              type="number"
              min={0}
              max={s.max}
              step={1}
              value={draft[s.key]}
              placeholder={`通用設定：${globalNumber(settings, s)}${s.unit}`}
              onChange={(e) => setDraft({ ...draft, [s.key]: inputValue(e) })}
            />
          </Field>
        ))}
      </div>
      <Field label="最後處理的訊息 ID" hint="唯讀，由系統自動記錄。">
        <input
          type="text"
          readOnly
          value={policy?.last_processed_msg_id ? String(policy.last_processed_msg_id) : ''}
          placeholder="尚無已處理的訊息"
          style={{ opacity: 0.7 }}
        />
      </Field>
    </section>
  );
}

export function SamplingSummary({ policy: p, settings }: { policy: ChatPolicy; settings: Settings | null }) {
  const mode = effectiveMode(p.sampling_mode ?? '', Boolean(p.selective), settings);
  const interval = p.sampling_interval_min || globalNumber(settings, samplingSpecs[0]);
  const lookback = p.lookback_count || globalNumber(settings, samplingSpecs[2]);
  return (
    <div style={{ whiteSpace: 'nowrap' }}>
      <div>
        {modeDescription(mode, interval)}
        {!p.sampling_mode && <span className="muted small">{p.selective ? '（通用）' : '（未指定）'}</span>}
      </div>
      <div className="muted small">
        回撈 {lookback} 則{!p.lookback_count ? '（通用）' : ''}
      </div>
    </div>
  );
}

type GlobalDraft = {
  chat_default_sampling_mode: string;
  chat_default_sampling_interval_min: string;
  chat_default_debounce_sec: string;
  chat_default_lookback_count: string;
  chat_default_max_concurrent_sessions: string;
  chat_default_reply_strategy: string;
};

export function ChatDefaultSettings({ data }: { data: Settings }) {
  const [draft, setDraft] = useState<GlobalDraft>(() => ({
    chat_default_sampling_mode: data.chat_default_sampling_mode ?? '',
    chat_default_sampling_interval_min: data.chat_default_sampling_interval_min ?? '',
    chat_default_debounce_sec: data.chat_default_debounce_sec ?? '',
    chat_default_lookback_count: data.chat_default_lookback_count ?? '',
    chat_default_max_concurrent_sessions: data.chat_default_max_concurrent_sessions ?? '',
    chat_default_reply_strategy: data.chat_default_reply_strategy ?? '',
  }));
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState('');
  const [ok, setOk] = useState('');

  const save = async () => {
    setError('');
    setOk('');
    if (!['', 'realtime', 'interval', 'mention_only'].includes(draft.chat_default_sampling_mode)) {
      setError('請選擇有效的採樣模式。');
      return;
    }
    for (const s of samplingSpecs) {
      const raw = draft[s.globalKey].trim();
      if (raw === '') continue;
      const n = parseIntValue(raw);
      if (n === null || n < 1 || n > s.max) {
        setError(`${s.label}必須是 1 到 ${s.max} 的整數；留空表示使用系統預設值。`);
        return;
      }
    }
    const body: GlobalDraft = {
      ...draft,
      chat_default_sampling_interval_min: draft.chat_default_sampling_interval_min.trim(),
      chat_default_debounce_sec: draft.chat_default_debounce_sec.trim(),
      chat_default_lookback_count: draft.chat_default_lookback_count.trim(),
      chat_default_max_concurrent_sessions: draft.chat_default_max_concurrent_sessions.trim(),
      chat_default_reply_strategy: draft.chat_default_reply_strategy.trim(),
    };
    setSaving(true);
    try {
      await api.put('/api/settings', body);
      setDraft(body);
      setOk('聊天室通用設定已儲存。');
    } catch (e) {
      setError(errMsg(e));
    } finally {
      setSaving(false);
    }
  };

  const mode = draft.chat_default_sampling_mode;
  return (
    <div className="card" id="chat-default-settings">
      <h3>聊天室通用設定</h3>
      <p className="muted small" style={{ marginBottom: 12 }}>
        這裡的預設值只套用到沒有自己設定的聊天室（或該聊天室未設定的項目）；聊天室有自己的設定時，以聊天室設定為準。留空表示使用系統預設值。
      </p>
      <ErrorBox message={error} />
      <OkBox message={ok} />
      <div className="form-row">
        <Field label="採樣模式" hint="被標記、被回覆或按下按鈕時都會立即處理。">
          <select
            value={mode}
            onChange={(e) => setDraft({ ...draft, chat_default_sampling_mode: e.target.value })}
          >
            <option value="">系統預設（即時）</option>
            <option value="realtime">即時</option>
            <option value="interval">定時批次</option>
            <option value="mention_only">僅被標記或回覆</option>
          </select>
        </Field>
        {mode === 'interval' ? null : <div />}
        {samplingSpecs
          .filter((s) => s.key !== 'sampling_interval_min' || mode === 'interval')
          .map((s) => (
            <Field
              key={s.key}
              label={s.label}
              hint={`${s.hint}範圍 1–${s.max}；留空使用系統預設值 ${s.def}${s.unit}。`}
            >
              <input
                type="number"
                min={1}
                max={s.max}
                step={1}
                value={draft[s.globalKey]}
                placeholder={`系統預設：${s.def}${s.unit}`}
                onChange={(e) => setDraft({ ...draft, [s.globalKey]: inputValue(e) })}
              />
            </Field>
          ))}
      </div>
      <Field label="通用回覆策略" hint="當聊天室沒有設定專屬規則時，套用這段回覆策略。">
        <textarea
          value={draft.chat_default_reply_strategy}
          onChange={(e) => setDraft({ ...draft, chat_default_reply_strategy: e.target.value })}
          placeholder="例如：只回答與專案有關的問題，回覆保持簡潔"
        />
      </Field>
      <button className="btn btn-primary" disabled={saving} onClick={() => void save()}>
        {saving ? '儲存中…' : '儲存聊天室通用設定'}
      </button>
    </div>
  );
}

export function ChatDefaultsPage() {
  const { data, loading, error } = useLoad(() => api.get<Settings>('/api/settings'));
  return (
    <>
      <PageHead title="預設值" desc="所有 TG 帳號共用的聊天室預設值。個別聊天室請到「Accepted Chats」點選「設定」調整。" />
      <ErrorBox message={error} />
      {loading && !data ? <Loading /> : data ? <ChatDefaultSettings data={data} /> : null}
    </>
  );
}
