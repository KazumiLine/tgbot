
import { useState } from 'react';
import { api, asArray, errMsg } from '../api';
import type { Account } from '../types';
import {
  Badge,
  Empty,
  ErrorBox,
  Field,
  Loading,
  Modal,
  OkBox,
  PageHead,
  confirmDelete,
  fmtTime,
  useLoad,
} from '../ui';

export interface VaultCredential {
  id: string;
  account_id: string;
  label: string;
  domain: string;
  login_url: string;
  username: string;
  has_password: boolean;
  has_totp: boolean;
  notes: string;
  created_at: string;
  updated_at: string;
}

/* ---------------- 密碼庫 Vault ---------------- */

// Encrypted website logins. Passwords / TOTP secrets are write-only:
// the API never returns them; the agent fills them into the browser via
// browser_fill_credential only when the page domain matches.
export function VaultPage({ accounts }: { accounts: Account[] }) {
  const { data, loading, error, reload } = useLoad(
    () => api.get<VaultCredential[]>('/api/vault').then(asArray),
    [],
  );
  const [editing, setEditing] = useState<VaultCredential | 'new' | null>(null);
  const [filter, setFilter] = useState('');
  const [actionError, setActionError] = useState('');
  const [ok, setOk] = useState('');

  const accountName = (id: string) => {
    if (!id) return '全部帳號共用';
    const a = accounts.find((x) => String(x.id) === id);
    return a ? a.name || '帳號 #' + id : id;
  };

  const q = filter.trim().toLowerCase();
  const list = (data ?? []).filter(
    (c) => !q || [c.label, c.domain, c.username, c.notes, c.login_url].join(' ').toLowerCase().includes(q),
  );

  const remove = async (c: VaultCredential) => {
    if (!confirmDelete('網站登入 ' + (c.label || c.domain))) return;
    setActionError('');
    setOk('');
    try {
      await api.del('/api/vault/' + encodeURIComponent(c.id));
      setOk('已刪除。');
      await reload();
    } catch (e) {
      setActionError(errMsg(e));
    }
  };

  return (
    <>
      <PageHead
        title="密碼庫"
        desc="加密保存網站登入帳密（以 master.key 加密，密碼與 TOTP 密鑰只寫入、不回顯）。Agent 在完整權限對話中可用 vault_list 查看有哪些網站，並用 browser_fill_credential 直接填入瀏覽器；只有目前網頁網域與保存的網域相符（或為其子網域）時才會填入，密碼不會出現在對話或紀錄中。"
        actions={
          <>
            <button className="btn" onClick={() => void reload()}>
              重新整理
            </button>
            <button className="btn btn-primary" onClick={() => setEditing('new')}>
              新增網站登入
            </button>
          </>
        }
      />
      <ErrorBox message={error || actionError} />
      <OkBox message={ok} />
      <div className="toolbar">
        <input
          type="text"
          className="grow"
          placeholder="搜尋名稱、網域、帳號、備註…"
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
        />
      </div>
      {loading && !data ? (
        <Loading />
      ) : list.length === 0 ? (
        <Empty text={q ? '沒有符合的網站登入。' : '尚無保存的網站登入。'} />
      ) : (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>名稱</th>
                <th>網域</th>
                <th>登入帳號</th>
                <th>密碼</th>
                <th>TOTP</th>
                <th>適用範圍</th>
                <th>備註</th>
                <th>更新時間</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              {list.map((c) => (
                <tr key={c.id}>
                  <td>
                    <strong>{c.label || '—'}</strong>
                    <div className="muted small">{c.id}</div>
                  </td>
                  <td>
                    {c.domain}
                    {c.login_url && (
                      <div className="muted small">
                        <a href={c.login_url} target="_blank" rel="noreferrer">
                          登入頁
                        </a>
                      </div>
                    )}
                  </td>
                  <td>{c.username || '—'}</td>
                  <td>
                    <Badge tone={c.has_password ? 'ok' : 'muted'}>{c.has_password ? '已設定' : '未設定'}</Badge>
                  </td>
                  <td>
                    <Badge tone={c.has_totp ? 'ok' : 'muted'}>{c.has_totp ? '已設定' : '—'}</Badge>
                  </td>
                  <td>{accountName(c.account_id)}</td>
                  <td className="pre-wrap">{c.notes || '—'}</td>
                  <td style={{ whiteSpace: 'nowrap' }}>{fmtTime(c.updated_at)}</td>
                  <td>
                    <div className="row-actions">
                      <button className="btn btn-sm" onClick={() => setEditing(c)}>
                        編輯
                      </button>
                      <button className="btn btn-sm btn-danger" onClick={() => void remove(c)}>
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
      {editing && (
        <VaultModal
          accounts={accounts}
          cred={editing === 'new' ? null : editing}
          onClose={() => setEditing(null)}
          onSaved={async () => {
            setEditing(null);
            setOk('已儲存。');
            await reload();
          }}
        />
      )}
    </>
  );
}

function VaultModal({
  accounts,
  cred,
  onClose,
  onSaved,
}: {
  accounts: Account[];
  cred: VaultCredential | null;
  onClose: () => void;
  onSaved: () => Promise<void>;
}) {
  const [label, setLabel] = useState(cred?.label ?? '');
  const [domain, setDomain] = useState(cred?.domain ?? '');
  const [loginUrl, setLoginUrl] = useState(cred?.login_url ?? '');
  const [username, setUsername] = useState(cred?.username ?? '');
  const [password, setPassword] = useState('');
  const [totp, setTotp] = useState('');
  const [clearTotp, setClearTotp] = useState(false);
  const [notes, setNotes] = useState(cred?.notes ?? '');
  const [accountId, setAccountId] = useState(cred?.account_id ?? '');
  const [error, setError] = useState('');
  const [saving, setSaving] = useState(false);

  const save = async () => {
    if (!domain.trim()) {
      setError('請輸入網域（例如 eastx.ai）。');
      return;
    }
    setSaving(true);
    setError('');
    const body: Record<string, unknown> = {
      account_id: accountId,
      label,
      domain,
      login_url: loginUrl,
      username,
      notes,
    };
    if (password) body.password = password;
    if (totp.trim()) body.totp_secret = totp.trim();
    if (cred && clearTotp) body.clear_totp = true;
    try {
      if (cred) {
        await api.put('/api/vault/' + encodeURIComponent(cred.id), body);
      } else {
        await api.post('/api/vault', body);
      }
      setPassword('');
      setTotp('');
      await onSaved();
    } catch (e) {
      setError(errMsg(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <Modal title={cred ? '編輯網站登入：' + (cred.label || cred.domain) : '新增網站登入'} onClose={onClose} wide>
      <ErrorBox message={error} />
      <Field label="名稱">
        <input type="text" value={label} onChange={(e) => setLabel(e.target.value)} placeholder="例如：EastX.AI、COGC Admin" />
      </Field>
      <Field label="網域" hint="只填主機名稱或完整網址皆可，會自動正規化。填入時目前網頁必須是此網域或其子網域。">
        <input type="text" value={domain} onChange={(e) => setDomain(e.target.value)} placeholder="例如：eastx.ai" />
      </Field>
      <Field label="登入網址（選填）">
        <input type="text" value={loginUrl} onChange={(e) => setLoginUrl(e.target.value)} placeholder="https://eastx.ai/en/login" />
      </Field>
      <Field label="登入帳號">
        <input type="text" value={username} onChange={(e) => setUsername(e.target.value)} autoComplete="off" />
      </Field>
      <Field label="密碼" hint="加密保存，不會回顯。">
        <input
          type="password"
          value={password}
          onChange={(e) => setPassword(e.target.value)}
          autoComplete="new-password"
          placeholder={cred ? (cred.has_password ? '留空表示不變更' : '尚未設定') : ''}
        />
      </Field>
      <Field label="TOTP 密鑰（選填）" hint="Base32 密鑰，用於自動產生 6 位數兩步驟驗證碼。">
        <input
          type="password"
          value={totp}
          onChange={(e) => setTotp(e.target.value)}
          autoComplete="new-password"
          placeholder={cred ? (cred.has_totp ? '留空表示不變更' : '尚未設定') : ''}
          disabled={clearTotp}
        />
      </Field>
      {cred?.has_totp && (
        <Field label="">
          <label>
            <input type="checkbox" checked={clearTotp} onChange={(e) => setClearTotp(e.target.checked)} /> 清除已保存的 TOTP 密鑰
          </label>
        </Field>
      )}
      <Field label="適用範圍">
        <select value={accountId} onChange={(e) => setAccountId(e.target.value)}>
          <option value="">全部帳號共用</option>
          {accounts.map((a) => (
            <option key={a.id} value={String(a.id)}>
              僅 {a.name || '帳號 #' + a.id}
            </option>
          ))}
        </select>
      </Field>
      <Field label="備註">
        <textarea value={notes} onChange={(e) => setNotes(e.target.value)} />
      </Field>
      <div className="modal-foot">
        <button className="btn" onClick={onClose}>
          取消
        </button>
        <button className="btn btn-primary" disabled={saving} onClick={() => void save()}>
          {saving ? '儲存中…' : '儲存'}
        </button>
      </div>
    </Modal>
  );
}
