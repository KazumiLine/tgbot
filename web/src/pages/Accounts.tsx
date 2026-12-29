import { useEffect, useRef, useState } from 'react';
import QRCode from 'qrcode';
import { api, asArray, errMsg } from '../api';
import type { Account, LoginState, ModelProfile } from '../types';
import {
  Badge,
  Empty,
  ErrorBox,
  Field,
  Loading,
  Modal,
  OkBox,
  PageHead,
  Toggle,
  confirmDelete,
  statusTone,
  useLoad,
} from '../ui';

interface Props {
  accounts: Account[];
  reloadAccounts: () => Promise<void>;
}

export default function AccountsPage({ accounts, reloadAccounts }: Props) {
  const [error, setError] = useState('');
  const [ok, setOk] = useState('');
  const [busyId, setBusyId] = useState<number | null>(null);
  const [editing, setEditing] = useState<Account | null>(null);
  const [creating, setCreating] = useState(false);
  const [loginFor, setLoginFor] = useState<Account | null>(null);
  const profiles = useLoad(() => api.get<ModelProfile[]>('/api/model-profiles').then(asArray));

  const act = async (a: Account, action: 'start' | 'stop') => {
    setBusyId(a.id);
    setError('');
    setOk('');
    try {
      await api.post(`/api/accounts/${a.id}/${action}`);
      setOk(`帳號「${a.name}」已${action === 'start' ? '啟動' : '停止'}。`);
      await reloadAccounts();
    } catch (e) {
      setError(errMsg(e));
    } finally {
      setBusyId(null);
    }
  };

  const remove = async (a: Account) => {
    if (!confirmDelete(a.name || `帳號 #${a.id}`)) return;
    setBusyId(a.id);
    setError('');
    try {
      await api.del(`/api/accounts/${a.id}`);
      setOk('帳號已刪除。');
      await reloadAccounts();
    } catch (e) {
      setError(errMsg(e));
    } finally {
      setBusyId(null);
    }
  };

  const profileName = (id: string | number) => profiles.data?.find((p) => String(p.id) === String(id))?.name ?? (id ? `#${id}` : '未設定');

  return (
    <>
      <PageHead
        title="TG 帳號"
        desc="管理 Telegram 帳號、人格與模型設定；登入後帳號即為 Agent 本人。"
        actions={
          <>
            <button className="btn" onClick={() => void reloadAccounts()}>
              重新整理
            </button>
            <button className="btn btn-primary" onClick={() => setCreating(true)}>
              新增帳號
            </button>
          </>
        }
      />
      <ErrorBox message={error} />
      <OkBox message={ok} />
      {accounts.length === 0 ? (
        <Empty text="尚無帳號。點「新增帳號」建立後，再進行 TG 登入（QR 或手機驗證碼）。" />
      ) : (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>名稱</th>
                <th>狀態</th>
                <th>TG User ID / 電話</th>
                <th>主模型</th>
                <th>工具模型</th>
                <th>Session</th>
                <th>啟用</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              {accounts.map((a) => (
                <tr key={a.id}>
                  <td>
                    <strong>{a.name || `帳號 #${a.id}`}</strong>
                    <div className="muted small">#{a.id}</div>
                  </td>
                  <td>
                    <Badge tone={statusTone(a.status)}>{a.status || '未知'}</Badge>
                  </td>
                  <td className="mono">
                    {a.tg_user_id || '—'}
                    {a.phone && <div>{a.phone}</div>}
                  </td>
                  <td>{profileName(a.model_profile_id)}</td>
                  <td>{profileName(a.utility_profile_id)}</td>
                  <td>{a.has_session ? <Badge tone="ok">已登入</Badge> : <Badge tone="warn">未登入</Badge>}</td>
                  <td>{a.enabled ? <Badge tone="ok">啟用</Badge> : <Badge>停用</Badge>}</td>
                  <td>
                    <div className="row-actions">
                      <button className="btn btn-sm" disabled={busyId === a.id} onClick={() => void act(a, 'start')}>
                        啟動
                      </button>
                      <button className="btn btn-sm" disabled={busyId === a.id} onClick={() => void act(a, 'stop')}>
                        停止
                      </button>
                      <button className="btn btn-sm" onClick={() => setLoginFor(a)}>
                        TG 登入
                      </button>
                      <button className="btn btn-sm" onClick={() => setEditing(a)}>
                        編輯
                      </button>
                      <button className="btn btn-sm btn-danger" disabled={busyId === a.id} onClick={() => void remove(a)}>
                        刪除
                      </button>
                    </div>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}

      {(creating || editing) && (
        <AccountForm
          account={editing}
          profiles={profiles.data ?? []}
          onClose={() => {
            setCreating(false);
            setEditing(null);
          }}
          onSaved={async (saved, isNew) => {
            setCreating(false);
            setEditing(null);
            setOk(isNew ? '帳號已建立，接著進行 TG 登入。' : '帳號設定已儲存。');
            await reloadAccounts();
            if (isNew && saved) setLoginFor(saved);
          }}
        />
      )}
      {loginFor && (
        <LoginWizard
          account={loginFor}
          onClose={() => setLoginFor(null)}
          onDone={async () => {
            await reloadAccounts();
          }}
        />
      )}
    </>
  );
}

// 模型 Profile id 是文字；舊資料未設定時可能是空字串、0 或 "0"，一律當成未設定。
const normProfileId = (v: unknown) => {
  const s = v === undefined || v === null ? '' : String(v);
  return s === '0' ? '' : s;
};

function AccountForm({
  account,
  profiles,
  onClose,
  onSaved,
}: {
  account: Account | null;
  profiles: ModelProfile[];
  onClose: () => void;
  onSaved: (saved: Account | null, isNew: boolean) => Promise<void>;
}) {
  const [name, setName] = useState(account?.name ?? '');
  const [phone, setPhone] = useState(account?.phone ?? '');
  const [persona, setPersona] = useState(account?.persona ?? '');
  const [operatorId, setOperatorId] = useState(account?.operator_user_id ? String(account.operator_user_id) : '');
  const [modelId, setModelId] = useState(normProfileId(account?.model_profile_id));
  const [utilityId, setUtilityId] = useState(normProfileId(account?.utility_profile_id));
  const [selectorId, setSelectorId] = useState(String(account?.tool_selector_profile_id || ''));
  const [selectorFallbackId, setSelectorFallbackId] = useState(String(account?.tool_selector_fallback_profile_id || ''));
  const [enabled, setEnabled] = useState(account?.enabled ?? true);
  const [autoBio, setAutoBio] = useState(account ? Boolean(Number(account.auto_bio ?? 0)) : false);
  const [dailyBudget, setDailyBudget] = useState(account?.daily_token_budget ? String(account.daily_token_budget) : '');
  const [error, setError] = useState('');
  const [saving, setSaving] = useState(false);

  const save = async () => {
    if (!name.trim()) {
      setError('請輸入帳號名稱。');
      return;
    }
    setSaving(true);
    setError('');
    const body = {
      name: name.trim(),
      phone: phone.trim(),
      persona,
      operator_user_id: operatorId.trim() ? Number(operatorId) : 0,
      model_profile_id: modelId,
      utility_profile_id: utilityId,
      tool_selector_profile_id: selectorId,
      tool_selector_fallback_profile_id: selectorFallbackId,
      enabled,
      auto_bio: autoBio,
      daily_token_budget: dailyBudget.trim() ? Number(dailyBudget) : 0,
    };
    try {
      if (account) {
        const saved = await api.put<Account>(`/api/accounts/${account.id}`, body);
        await onSaved(saved, false);
      } else {
        const saved = await api.post<Account>('/api/accounts', body);
        await onSaved(saved, true);
      }
    } catch (e) {
      setError(errMsg(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <Modal title={account ? `編輯帳號：${account.name}` : '新增帳號'} onClose={onClose} wide>
      <ErrorBox message={error} />
      <div className="form-row">
        <Field label="名稱">
          <input type="text" value={name} onChange={(e) => setName(e.target.value)} placeholder="例如：助理小明" />
        </Field>
        <Field label="電話（選填）" hint="國際格式，例如 +886912345678">
          <input type="text" value={phone} onChange={(e) => setPhone(e.target.value)} placeholder="+886…" />
        </Field>
      </div>
      <Field label="人格 Persona" hint="這個帳號的身份、語氣與行為準則，會注入系統提示。">
        <textarea
          className="tall"
          value={persona}
          onChange={(e) => setPersona(e.target.value)}
          placeholder="你是…，說話風格…，遇到…時…"
        />
      </Field>
      <div className="form-row-3">
        <Field label="操作者 TG User ID" hint="付款確認等敏感操作只接受此用戶私訊。">
          <input type="number" value={operatorId} onChange={(e) => setOperatorId(e.target.value)} placeholder="例如 123456789" />
        </Field>
        <Field label="主模型 Profile">
          <select value={modelId} onChange={(e) => setModelId(e.target.value)}>
            <option value="">未設定</option>
            {profiles.map((p) => (
              <option key={p.id} value={p.id}>
                {p.name}（{p.model}）
              </option>
            ))}
          </select>
        </Field>
        <Field label="工具/輕量模型 Profile">
          <select value={utilityId} onChange={(e) => setUtilityId(e.target.value)}>
            <option value="">未設定（用主模型）</option>
            {profiles.map((p) => (
              <option key={p.id} value={p.id}>
                {p.name}（{p.model}）
              </option>
            ))}
          </select>
        </Field>
      </div>
      <div className="form-row">
        <Field label="選工具模型（主選）" hint="挑選本輪要載入的工具時優先使用的模型。未設定時沿用工具/輕量模型。">
          <select value={selectorId} onChange={(e) => setSelectorId(e.target.value)}>
            <option value="">未設定（用工具/輕量模型）</option>
            {profiles.map((p) => (
              <option key={p.id} value={String(p.id)}>
                {p.name}（{p.model}）
              </option>
            ))}
          </select>
        </Field>
        <Field label="選工具模型（備選）" hint="主選連不上、逾時或輸出無效時改用這個模型；備選也失敗時，再改用工具/輕量模型，最後才用關鍵字比對。">
          <select value={selectorFallbackId} onChange={(e) => setSelectorFallbackId(e.target.value)}>
            <option value="">未設定</option>
            {profiles.map((p) => (
              <option key={p.id} value={String(p.id)}>
                {p.name}（{p.model}）
              </option>
            ))}
          </select>
        </Field>
      </div>
      {profiles.length === 0 && <div className="alert alert-info">尚無模型 Profile，請先到「模型 Profiles」頁建立。</div>}
      <div className="form-row">
        <Field label="每日 Token 預算" hint="此帳號每日模型用量上限；留空或 0 表示未設定/不限。">
          <input
            type="number"
            min="0"
            step="1"
            value={dailyBudget}
            onChange={(e) => setDailyBudget(e.target.value)}
            placeholder="例如 200000"
          />
        </Field>
      </div>
      <div className="check-row">
        <Toggle checked={enabled} onChange={setEnabled} label="啟用此帳號" />
        <Toggle checked={autoBio} onChange={setAutoBio} label="自動在 bio 標明 AI 助理" />
      </div>
      <p className="muted small">預設關閉。開啟時，帳號登入/連線後會自動確保 Telegram bio 含「AI 助理」標示（附加在原有文案後，不覆蓋）；關閉時，連線後會移除先前自動加上的「AI 助理」標示（保留原本自訂文字）。</p>
      <div className="modal-foot">
        <button className="btn" onClick={onClose}>
          取消
        </button>
        <button className="btn btn-primary" disabled={saving} onClick={() => void save()}>
          {saving ? '儲存中…' : account ? '儲存' : '建立並前往 TG 登入'}
        </button>
      </div>
    </Modal>
  );
}

function LoginWizard({
  account,
  onClose,
  onDone,
}: {
  account: Account;
  onClose: () => void;
  onDone: () => Promise<void>;
}) {
  const [method, setMethod] = useState<'qr' | 'phone'>('qr');
  const [apiId, setApiId] = useState(account.api_id ? String(account.api_id) : '');
  const [apiHash, setApiHash] = useState('');
  const [phone, setPhone] = useState(account.phone ?? '');
  const [code, setCode] = useState('');
  const [password, setPassword] = useState('');
  const [state, setState] = useState<LoginState | null>(null);
  const [qrImg, setQrImg] = useState('');
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);
  const doneNotified = useRef(false);

  const fetchState = async () => {
    try {
      const s = await api.get<LoginState>(`/api/accounts/${account.id}/login/state`);
      setState(s);
      return s;
    } catch {
      return null;
    }
  };

  useEffect(() => {
    void fetchState();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [account.id]);

  const stage = state?.stage ?? 'idle';
  const waiting = stage === 'waiting_qr' || stage === 'waiting_code' || stage === 'waiting_2fa';

  useEffect(() => {
    if (!waiting) return;
    const t = setInterval(() => void fetchState(), 2000);
    return () => clearInterval(t);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [waiting, account.id]);

  useEffect(() => {
    if (stage === 'done' && !doneNotified.current) {
      doneNotified.current = true;
      void onDone();
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [stage]);

  useEffect(() => {
    if (state?.qr_url) {
      QRCode.toDataURL(state.qr_url, { width: 464, margin: 1 })
        .then(setQrImg)
        .catch(() => setQrImg(''));
    } else {
      setQrImg('');
    }
  }, [state?.qr_url]);

  const run = async (fn: () => Promise<unknown>) => {
    setBusy(true);
    setError('');
    try {
      await fn();
      await fetchState();
    } catch (e) {
      setError(errMsg(e));
      await fetchState();
    } finally {
      setBusy(false);
    }
  };

  const startQr = () =>
    run(async () => {
      if (!apiId.trim() || !apiHash.trim()) throw new Error('請輸入 api_id 與 api_hash（於 my.telegram.org 申請）。');
      await api.post(`/api/accounts/${account.id}/login/qr`, { api_id: Number(apiId), api_hash: apiHash.trim() });
    });

  const startPhone = () =>
    run(async () => {
      if (!apiId.trim() || !apiHash.trim()) throw new Error('請輸入 api_id 與 api_hash（於 my.telegram.org 申請）。');
      if (!phone.trim()) throw new Error('請輸入電話號碼（國際格式）。');
      await api.post(`/api/accounts/${account.id}/login/phone`, {
        api_id: Number(apiId),
        api_hash: apiHash.trim(),
        phone: phone.trim(),
      });
    });

  const stepIdx = stage === 'done' ? 3 : stage === 'waiting_2fa' ? 2 : waiting ? 1 : 0;

  return (
    <Modal title={`TG 登入：${account.name}`} onClose={onClose}>
      <div className="steps">
        <div className={`step${stepIdx === 0 ? ' active' : ' done'}`}>1. 填寫 API 資訊</div>
        <div className={`step${stepIdx === 1 ? ' active' : stepIdx > 1 ? ' done' : ''}`}>2. 掃碼 / 驗證碼</div>
        <div className={`step${stepIdx === 2 ? ' active' : stepIdx > 2 ? ' done' : ''}`}>3. 兩步驟驗證</div>
        <div className={`step${stepIdx === 3 ? ' done' : ''}`}>完成</div>
      </div>
      <ErrorBox message={error} />
      {state?.error && stage === 'error' && <ErrorBox message={`登入失敗：${state.error}`} />}

      {stage === 'done' ? (
        <>
          <div className="alert alert-ok">
            登入成功{state?.first_name ? `：${state.first_name}` : ''}
            {state?.username ? `（@${state.username}）` : ''}
            {state?.user_id ? `，User ID ${state.user_id}` : ''}。
          </div>
          <div className="modal-foot">
            <button className="btn btn-primary" onClick={onClose}>
              完成
            </button>
          </div>
        </>
      ) : stage === 'waiting_qr' ? (
        <>
          <p className="muted">
            用 Telegram App 開啟「設定 → 裝置 → 連結桌面裝置」，掃描下方 QR Code。QR 會自動更新，登入完成後自動跳轉。
          </p>
          <div className="qr-box">
            {qrImg ? <img src={qrImg} alt="Telegram 登入 QR Code" /> : <Loading text="產生 QR Code 中…" />}
          </div>
          {state?.qr_url && (
            <p className="small muted" style={{ textAlign: 'center' }}>
              無法掃碼時可複製連結：<span className="mono">{state.qr_url}</span>
            </p>
          )}
          <div className="modal-foot">
            <button className="btn" disabled={busy} onClick={() => void startQr()}>
              重新產生 QR
            </button>
            <button className="btn" onClick={onClose}>
              關閉
            </button>
          </div>
        </>
      ) : stage === 'waiting_code' ? (
        <>
          <p className="muted">驗證碼已送出{state?.phone ? `至 ${state.phone}` : ''}，請輸入 Telegram 傳來的驗證碼。</p>
          <Field label="驗證碼">
            <input
              type="text"
              inputMode="numeric"
              autoComplete="one-time-code"
              value={code}
              onChange={(e) => setCode(e.target.value)}
              placeholder="例如 12345"
            />
          </Field>
          <div className="modal-foot">
            <button className="btn" onClick={onClose}>
              取消
            </button>
            <button
              className="btn btn-primary"
              disabled={busy || !code.trim()}
              onClick={() => void run(() => api.post(`/api/accounts/${account.id}/login/code`, { code: code.trim() }))}
            >
              {busy ? '送出中…' : '送出驗證碼'}
            </button>
          </div>
        </>
      ) : stage === 'waiting_2fa' ? (
        <>
          <p className="muted">此帳號啟用了兩步驟驗證，請輸入雲端密碼。</p>
          <Field label="兩步驟驗證密碼">
            <input type="password" value={password} onChange={(e) => setPassword(e.target.value)} autoComplete="current-password" />
          </Field>
          <div className="modal-foot">
            <button className="btn" onClick={onClose}>
              取消
            </button>
            <button
              className="btn btn-primary"
              disabled={busy || !password}
              onClick={() => void run(() => api.post(`/api/accounts/${account.id}/login/2fa`, { password }))}
            >
              {busy ? '送出中…' : '送出密碼'}
            </button>
          </div>
        </>
      ) : (
        <>
          <div className="tabs">
            <button className={`tab${method === 'qr' ? ' active' : ''}`} onClick={() => setMethod('qr')}>
              QR Code 掃碼登入
            </button>
            <button className={`tab${method === 'phone' ? ' active' : ''}`} onClick={() => setMethod('phone')}>
              手機驗證碼登入
            </button>
          </div>
          <div className="form-row">
            <Field label="api_id" hint="於 my.telegram.org → API development tools 申請">
              <input type="number" value={apiId} onChange={(e) => setApiId(e.target.value)} placeholder="例如 12345678" />
            </Field>
            <Field label="api_hash">
              <input type="password" value={apiHash} onChange={(e) => setApiHash(e.target.value)} placeholder="32 位十六進位字串" />
            </Field>
          </div>
          {method === 'phone' && (
            <Field label="電話號碼" hint="國際格式，例如 +886912345678">
              <input type="text" value={phone} onChange={(e) => setPhone(e.target.value)} placeholder="+886…" />
            </Field>
          )}
          <div className="modal-foot">
            <button className="btn" onClick={onClose}>
              取消
            </button>
            <button className="btn btn-primary" disabled={busy} onClick={() => void (method === 'qr' ? startQr() : startPhone())}>
              {busy ? '處理中…' : method === 'qr' ? '產生 QR Code' : '發送驗證碼'}
            </button>
          </div>
        </>
      )}
    </Modal>
  );
}
