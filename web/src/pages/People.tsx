import { useState } from 'react';
import { api, asArray, errMsg } from '../api';
import type { ScopedProps } from './AccountScoped';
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

export interface Person {
  account_id: string;
  tg_user_id: number;
  display_name: string;
  username: string;
  role: string;
  trust_level: string;
  public_notes: string;
  private_notes: string;
  properties?: Record<string, string>;
  source: string;
  first_seen_at: string;
  last_seen_at: string;
  updated_at: string;
}

const TRUST: { value: string; label: string; tone: 'ok' | 'warn' | 'err' | 'muted' | 'info' }[] = [
  { value: 'owner', label: '擁有者 owner', tone: 'info' },
  { value: 'trusted', label: '可信任 trusted', tone: 'ok' },
  { value: 'normal', label: '一般 normal', tone: 'muted' },
  { value: 'restricted', label: '受限 restricted', tone: 'err' },
];

function trustInfo(v: string) {
  return TRUST.find((t) => t.value === v) ?? { value: v, label: v || 'normal', tone: 'muted' as const };
}

/* ---------------- 人物身分 People ---------------- */

// Per-person identity memory keyed by Telegram user id. Auto-recorded
// when people send messages; role/trust/notes are curated here or by
// the operator via Telegram (person_upsert).
export function PeoplePage({ account }: ScopedProps) {
  const accountId = account?.id ?? null;
  const { data, loading, error, reload } = useLoad(
    () =>
      accountId
        ? api.get<Person[]>(`/api/people?account_id=${encodeURIComponent(String(accountId))}`).then(asArray)
        : Promise.resolve([] as Person[]),
    [accountId],
  );
  const [editing, setEditing] = useState<Person | 'new' | null>(null);
  const [filter, setFilter] = useState('');
  const [actionError, setActionError] = useState('');
  const [ok, setOk] = useState('');

  if (!account) {
    return (
      <>
        <PageHead title="人物身分" />
        <Empty text="請先在頂欄選擇一個 TG 帳號（若尚無帳號，請到「帳號」頁新增）。" />
      </>
    );
  }

  const q = filter.trim().toLowerCase();
  const list = (data ?? []).filter(
    (p) =>
      !q ||
      [p.display_name, p.username, p.role, p.public_notes, p.private_notes, String(p.tg_user_id)]
        .join(' ')
        .toLowerCase()
        .includes(q),
  );

  const remove = async (p: Person) => {
    if (!confirmDelete(`人物 ${p.display_name || p.username || p.tg_user_id}`)) return;
    setActionError('');
    setOk('');
    try {
      await api.del(`/api/people/${encodeURIComponent(String(account.id))}/${p.tg_user_id}`);
      setOk('已刪除。');
      await reload();
    } catch (e) {
      setActionError(errMsg(e));
    }
  };

  return (
    <>
      <PageHead
        title="人物身分"
        desc={`目前帳號：${account.name}。以 Telegram User ID 記錄每個人的身分與角色，跨私訊與群組共用。收到訊息時會自動記錄出現過的人；「內部備註」只會在操作者本人的私訊中提供給 Agent，不會出現在群組或其他人的對話。`}
        actions={
          <>
            <button className="btn" onClick={() => void reload()}>
              重新整理
            </button>
            <button className="btn btn-primary" onClick={() => setEditing('new')}>
              新增人物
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
          placeholder="搜尋名稱、username、ID、角色、備註…"
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
        />
      </div>
      {loading && !data ? (
        <Loading />
      ) : list.length === 0 ? (
        <Empty text={q ? '沒有符合的人物。' : '尚無人物紀錄。有人傳訊息後會自動出現，也可手動新增。'} />
      ) : (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>TG User ID</th>
                <th>名稱</th>
                <th>角色</th>
                <th>信任</th>
                <th>公開備註</th>
                <th>內部備註</th>
                <th>最後出現</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              {list.map((p) => {
                const t = trustInfo(p.trust_level);
                return (
                  <tr key={p.tg_user_id}>
                    <td style={{ whiteSpace: 'nowrap' }}>{p.tg_user_id}</td>
                    <td>
                      <strong>{p.display_name || '—'}</strong>
                      {p.username && <div className="muted small">@{p.username}</div>}
                    </td>
                    <td>{p.role || <span className="muted">未設定</span>}</td>
                    <td>
                      <Badge tone={t.tone}>{t.label}</Badge>
                    </td>
                    <td className="pre-wrap">
                      {p.public_notes || '—'}
                      {p.properties && Object.keys(p.properties).length > 0 && (
                        <div className="row-actions" style={{ marginTop: 4, flexWrap: 'wrap' }}>
                          {Object.entries(p.properties).map(([k, v]) => (
                            <span key={k} className="badge mono small">{k}={v}</span>
                          ))}
                        </div>
                      )}
                    </td>
                    <td className="pre-wrap">{p.private_notes || '—'}</td>
                    <td style={{ whiteSpace: 'nowrap' }}>{fmtTime(p.last_seen_at)}</td>
                    <td>
                      <div className="row-actions">
                        <button className="btn btn-sm" onClick={() => setEditing(p)}>
                          編輯
                        </button>
                        <button className="btn btn-sm btn-danger" onClick={() => void remove(p)}>
                          刪除
                        </button>
                      </div>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
      {editing && (
        <PersonModal
          accountId={String(account.id)}
          person={editing === 'new' ? null : editing}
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

function PersonModal({
  accountId,
  person,
  onClose,
  onSaved,
}: {
  accountId: string;
  person: Person | null;
  onClose: () => void;
  onSaved: () => Promise<void>;
}) {
  const [tgUserId, setTgUserId] = useState(person ? String(person.tg_user_id) : '');
  const [displayName, setDisplayName] = useState(person?.display_name ?? '');
  const [username, setUsername] = useState(person?.username ?? '');
  const [role, setRole] = useState(person?.role ?? '');
  const [trust, setTrust] = useState(person?.trust_level || 'normal');
  const [publicNotes, setPublicNotes] = useState(person?.public_notes ?? '');
  const [privateNotes, setPrivateNotes] = useState(person?.private_notes ?? '');
  const [propsText, setPropsText] = useState(() =>
    Object.entries(person?.properties ?? {})
      .map(([k, v]) => `${k}=${v}`)
      .join('\n'),
  );
  const [error, setError] = useState('');
  const [saving, setSaving] = useState(false);

  const save = async () => {
    const id = tgUserId.trim();
    if (!/^-?\d+$/.test(id) || id === '0') {
      setError('請輸入正確的 Telegram User ID（數字）。');
      return;
    }
    setSaving(true);
    setError('');
    const body = {
      account_id: accountId,
      tg_user_id: id,
      display_name: displayName,
      username,
      role,
      trust_level: trust,
      public_notes: publicNotes,
      private_notes: privateNotes,
      properties: Object.fromEntries(
        propsText
          .split(/\r?\n/)
          .map((l) => l.trim())
          .filter((l) => l.includes('='))
          .map((l) => {
            const i = l.indexOf('=');
            return [l.slice(0, i).trim(), l.slice(i + 1).trim()];
          })
          .filter(([k, v]) => k && v),
      ),
    };
    try {
      if (person) {
        await api.put(`/api/people/${encodeURIComponent(accountId)}/${person.tg_user_id}`, body);
      } else {
        await api.post('/api/people', body);
      }
      await onSaved();
    } catch (e) {
      setError(errMsg(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <Modal title={person ? `編輯人物：${person.display_name || person.tg_user_id}` : '新增人物'} onClose={onClose} wide>
      <ErrorBox message={error} />
      <Field label="Telegram User ID" hint="數字 ID（不是 @username）。人物傳過訊息後可在列表直接看到。">
        <input type="text" value={tgUserId} onChange={(e) => setTgUserId(e.target.value)} disabled={!!person} placeholder="例如：123456789" />
      </Field>
      <Field label="顯示名稱">
        <input type="text" value={displayName} onChange={(e) => setDisplayName(e.target.value)} />
      </Field>
      <Field label="Username">
        <input type="text" value={username} onChange={(e) => setUsername(e.target.value)} placeholder="@username" />
      </Field>
      <Field label="角色 / 身分">
        <input
          type="text"
          list="person-role-options"
          value={role}
          onChange={(e) => setRole(e.target.value)}
          placeholder="例如：老闆、工程師、代理、客戶、財務"
        />
        <datalist id="person-role-options">
          {['老闆', '工程師', '代理', '客戶', '財務', '同事', '朋友'].map((r) => (
            <option key={r} value={r} />
          ))}
        </datalist>
      </Field>
      <Field label="信任等級">
        <select value={trust} onChange={(e) => setTrust(e.target.value)}>
          {TRUST.map((t) => (
            <option key={t.value} value={t.value}>
              {t.label}
            </option>
          ))}
        </select>
      </Field>
      <Field label="公開備註" hint="可在私訊與群組中作為背景資料使用。">
        <textarea value={publicNotes} onChange={(e) => setPublicNotes(e.target.value)} />
      </Field>
      <Field label="自訂屬性（KV，每行一組 key=value）" hint="Agent 可自動補充公開屬性（例如：tz=Asia/Taipei、team=後端）。">
        <textarea rows={3} value={propsText} onChange={(e) => setPropsText(e.target.value)} placeholder="tz=Asia/Taipei&#10;prefer=短句" />
      </Field>
      <Field label="內部備註（僅操作者）" hint="只在操作者本人私訊 Agent 時提供，不會出現在群組或其他人的私訊。">
        <textarea value={privateNotes} onChange={(e) => setPrivateNotes(e.target.value)} />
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
