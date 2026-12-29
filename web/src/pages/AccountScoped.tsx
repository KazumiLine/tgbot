import { useEffect, useState } from 'react';
import { api, asArray, errMsg } from '../api';
import type { Account, ChatPolicy, Dialog, McpServer, Settings, Skill, ToolPermission } from '../types';
import { initialSampling, SamplingFields, samplingPayload, SamplingSummary } from './ChatSampling';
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
  useLoad,
} from '../ui';

export interface ScopedProps {
  account: Account | null;
  reloadAccounts: () => Promise<void>;
}

function NoAccount() {
  return <Empty text="請先在頂欄選擇一個 TG 帳號（若尚無帳號，請到「帳號」頁新增）。" />;
}

/* ---------------- 人格 / Skills ---------------- */

export function SkillsPage({ account, reloadAccounts }: ScopedProps) {
  const accountId = account?.id ?? null;
  const { data, loading, error, reload } = useLoad(
    () =>
      accountId
        ? api.get<Skill[]>(`/api/skills?account_id=${accountId}`).then(asArray)
        : Promise.resolve([] as Skill[]),
    [accountId],
  );
  const [editing, setEditing] = useState<Skill | null>(null);
  const [creating, setCreating] = useState(false);
  const [actionError, setActionError] = useState('');
  const [ok, setOk] = useState('');
  const [persona, setPersona] = useState('');
  const [savingPersona, setSavingPersona] = useState(false);

  useEffect(() => {
    setPersona(account?.persona ?? '');
  }, [account?.id, account?.persona]);

  if (!account) {
    return (
      <>
        <PageHead title="人格 / Skills" />
        <NoAccount />
      </>
    );
  }

  const savePersona = async () => {
    setSavingPersona(true);
    setActionError('');
    setOk('');
    try {
      await api.put(`/api/accounts/${account.id}`, {
        name: account.name,
        phone: account.phone,
        persona,
        operator_user_id: account.operator_user_id,
        model_profile_id: account.model_profile_id,
        utility_profile_id: account.utility_profile_id,
        enabled: account.enabled,
      });
      setOk('人格已儲存。');
      await reloadAccounts();
    } catch (e) {
      setActionError(errMsg(e));
    } finally {
      setSavingPersona(false);
    }
  };

  const remove = async (s: Skill) => {
    if (!confirmDelete(s.name)) return;
    setActionError('');
    try {
      await api.del(`/api/skills/${s.id}`);
      setOk('Skill 已刪除。');
      await reload();
    } catch (e) {
      setActionError(errMsg(e));
    }
  };

  const toggleEnabled = async (s: Skill, enabled: boolean) => {
    setActionError('');
    try {
      await api.put(`/api/skills/${s.id}`, { ...s, enabled });
      await reload();
    } catch (e) {
      setActionError(errMsg(e));
    }
  };

  return (
    <>
      <PageHead title="人格 / Skills" desc={`目前帳號：${account.name}`} />
      <ErrorBox message={error || actionError} />
      <OkBox message={ok} />

      <div className="card">
        <h3>人格 Persona</h3>
        <Field label="系統提示人格" hint="身份、語氣、行為準則。儲存後即時生效於新對話。">
          <textarea className="tall" value={persona} onChange={(e) => setPersona(e.target.value)} placeholder="你是…" />
        </Field>
        <button className="btn btn-primary" disabled={savingPersona} onClick={() => void savePersona()}>
          {savingPersona ? '儲存中…' : '儲存人格'}
        </button>
      </div>

      <div className="page-head" style={{ marginTop: 8 }}>
        <h2>Skills</h2>
        <button className="btn btn-primary" onClick={() => setCreating(true)}>
          新增 Skill
        </button>
      </div>
      {loading && !data ? (
        <Loading />
      ) : !data || data.length === 0 ? (
        <Empty text="尚無 Skill。Skill 是給 Agent 的專門知識/流程說明，會依摘要決定是否載入全文。" />
      ) : (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>名稱</th>
                <th>摘要</th>
                <th>啟用</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              {data.map((s) => (
                <tr key={s.id}>
                  <td>
                    <strong>{s.name}</strong>
                  </td>
                  <td className="truncate">{s.summary}</td>
                  <td>
                    <Toggle checked={s.enabled} onChange={(v) => void toggleEnabled(s, v)} />
                  </td>
                  <td>
                    <div className="row-actions">
                      <button className="btn btn-sm" onClick={() => setEditing(s)}>
                        編輯
                      </button>
                      <button className="btn btn-sm btn-danger" onClick={() => void remove(s)}>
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
        <SkillForm
          skill={editing}
          accountId={account.id}
          onClose={() => {
            setCreating(false);
            setEditing(null);
          }}
          onSaved={async () => {
            setCreating(false);
            setEditing(null);
            setOk('Skill 已儲存。');
            await reload();
          }}
        />
      )}
    </>
  );
}

function SkillForm({
  skill,
  accountId,
  onClose,
  onSaved,
}: {
  skill: Skill | null;
  accountId: number;
  onClose: () => void;
  onSaved: () => Promise<void>;
}) {
  const [name, setName] = useState(skill?.name ?? '');
  const [summary, setSummary] = useState(skill?.summary ?? '');
  const [content, setContent] = useState(skill?.content ?? '');
  const [enabled, setEnabled] = useState(skill?.enabled ?? true);
  const [error, setError] = useState('');
  const [saving, setSaving] = useState(false);

  const save = async () => {
    if (!name.trim()) {
      setError('請輸入 Skill 名稱。');
      return;
    }
    setSaving(true);
    setError('');
    const body = { account_id: accountId, name: name.trim(), summary: summary.trim(), content, enabled };
    try {
      if (skill) await api.put(`/api/skills/${skill.id}`, body);
      else await api.post('/api/skills', body);
      await onSaved();
    } catch (e) {
      setError(errMsg(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <Modal title={skill ? `編輯 Skill：${skill.name}` : '新增 Skill'} onClose={onClose} wide>
      <ErrorBox message={error} />
      <Field label="名稱">
        <input type="text" value={name} onChange={(e) => setName(e.target.value)} placeholder="例如：報價流程" />
      </Field>
      <Field label="摘要" hint="一句話說明何時該用這個 Skill，Agent 靠摘要判斷是否載入。">
        <input type="text" value={summary} onChange={(e) => setSummary(e.target.value)} placeholder="當用戶詢問價格時使用" />
      </Field>
      <Field label="內容">
        <textarea className="tall" value={content} onChange={(e) => setContent(e.target.value)} placeholder="詳細知識、流程、注意事項…" />
      </Field>
      <div className="check-row">
        <Toggle checked={enabled} onChange={setEnabled} label="啟用" />
      </div>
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

/* ---------------- 工具權限 ---------------- */

export function ToolsPage({ account }: ScopedProps) {
  const accountId = account?.id ?? null;
  const { data, loading, error, reload, setData } = useLoad(
    () =>
      accountId
        ? api.get<ToolPermission[]>(`/api/tool-permissions?account_id=${accountId}`).then(asArray)
        : Promise.resolve([] as ToolPermission[]),
    [accountId],
  );
  const [dirty, setDirty] = useState(false);
  const [saving, setSaving] = useState(false);
  const [actionError, setActionError] = useState('');
  const [ok, setOk] = useState('');

  if (!account) {
    return (
      <>
        <PageHead title="工具權限" />
        <NoAccount />
      </>
    );
  }

  const toggle = (toolName: string, enabled: boolean) => {
    setData((prev) => (prev ?? []).map((t) => (t.tool_name === toolName ? { ...t, enabled } : t)));
    setDirty(true);
    setOk('');
  };

  const save = async () => {
    if (!data) return;
    setSaving(true);
    setActionError('');
    try {
      await api.put(`/api/tool-permissions?account_id=${account.id}`, data);
      setDirty(false);
      setOk('工具權限已儲存。');
      await reload();
    } catch (e) {
      setActionError(errMsg(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <>
      <PageHead
        title="工具權限"
        desc={`目前帳號：${account.name}。停用的工具不會提供給 Agent。`}
        actions={
          <button className="btn btn-primary" disabled={!dirty || saving} onClick={() => void save()}>
            {saving ? '儲存中…' : dirty ? '儲存變更' : '已儲存'}
          </button>
        }
      />
      <ErrorBox message={error || actionError} />
      <OkBox message={ok} />
      {loading && !data ? (
        <Loading />
      ) : !data || data.length === 0 ? (
        <Empty text="後端未回傳任何工具。請確認帳號已啟動，或稍後重新整理。" />
      ) : (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>工具</th>
                <th>說明</th>
                <th>啟用</th>
              </tr>
            </thead>
            <tbody>
              {data.map((t) => (
                <tr key={t.tool_name}>
                  <td className="mono">{t.tool_name}</td>
                  <td>{t.description || '—'}</td>
                  <td>
                    <Toggle checked={t.enabled} onChange={(v) => toggle(t.tool_name, v)} />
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

/* ---------------- Accepted Chats ---------------- */

export function ChatsPage({ account }: ScopedProps) {
  const accountId = account?.id ?? null;
  const policies = useLoad(
    () =>
      accountId
        ? api.get<ChatPolicy[]>(`/api/chat-policies?account_id=${accountId}`).then(asArray).then((list) =>
          list.map((p) => ({
            ...p,
            // SQLite returns these flags as 0/1; the API only accepts booleans.
            accepted: Boolean(p.accepted),
            full_access: Boolean(p.full_access),
            selective: Boolean(p.selective),
          })),
        )
        : Promise.resolve([] as ChatPolicy[]),
    [accountId],
  );
  const chatDefaults = useLoad(() => api.get<Settings>('/api/settings'));
  const [editing, setEditing] = useState<ChatPolicy | null>(null);
  const [creating, setCreating] = useState(false);
  const [showDialogs, setShowDialogs] = useState(false);
  const [actionError, setActionError] = useState('');
  const [ok, setOk] = useState('');

  if (!account) {
    return (
      <>
        <PageHead title="Accepted Chats" />
        <NoAccount />
      </>
    );
  }

  const remove = async (p: ChatPolicy) => {
    if (!confirmDelete(p.title || String(p.chat_id))) return;
    setActionError('');
    try {
      await api.del(`/api/chat-policies/${p.id}`);
      setOk('已移除。');
      await policies.reload();
    } catch (e) {
      setActionError(errMsg(e));
    }
  };

  const quickToggle = async (p: ChatPolicy, patch: Partial<ChatPolicy>) => {
    setActionError('');
    try {
      await api.put(`/api/chat-policies/${p.id}`, {
        account_id: p.account_id,
        chat_id: p.chat_id,
        chat_type: p.chat_type,
        title: p.title,
        accepted: p.accepted,
        full_access: p.full_access,
        selective: p.selective,
        rules: p.rules,
        ...(p.selective_conditions !== undefined && p.selective_conditions !== null
          ? { selective_conditions: p.selective_conditions }
          : {}),
        ...patch,
      });
      await policies.reload();
    } catch (e) {
      setActionError(errMsg(e));
    }
  };

  return (
    <>
      <PageHead
        title="Accepted Chats"
        desc={`目前帳號：${account.name}。只有 accepted 的聊天能指揮 Agent；full_access 可操作完整本機（付款仍需操作者確認）。`}
        actions={
          <>
            <button className="btn" onClick={() => setShowDialogs(true)}>
              從對話清單加入
            </button>
            <button className="btn btn-primary" onClick={() => setCreating(true)}>
              手動新增
            </button>
          </>
        }
      />
      <ErrorBox message={policies.error || actionError} />
      <OkBox message={ok} />
      {policies.loading && !policies.data ? (
        <Loading />
      ) : !policies.data || policies.data.length === 0 ? (
        <Empty text="尚無聊天政策。從對話清單一鍵加入，或手動填入 chat_id。" />
      ) : (
        <div className="table-wrap chat-table-wrap">
          <table>
            <thead>
              <tr>
                <th>聊天</th>
                <th>類型</th>
                <th>Accepted</th>
                <th>Full Access</th>
                <th>選擇性回覆</th>
                <th>回覆策略</th>
                <th>選擇性回覆條件</th>
                <th>採樣與上下文</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              {policies.data.map((p) => (
                <tr key={p.id}>
                  <td>
                    <strong>{p.title || '（無標題）'}</strong>
                    <div className="mono muted">{p.chat_id}</div>
                    <button className="btn btn-sm btn-primary chat-settings-mobile" onClick={() => setEditing(p)}>
                      設定
                    </button>
                  </td>
                  <td>{p.chat_type || '—'}</td>
                  <td>
                    <Toggle checked={p.accepted} onChange={(v) => void quickToggle(p, { accepted: v })} />
                  </td>
                  <td>
                    <Toggle checked={p.full_access} onChange={(v) => void quickToggle(p, { full_access: v })} />
                  </td>
                  <td>
                    <Toggle checked={p.selective} onChange={(v) => void quickToggle(p, { selective: v })} />
                  </td>
                  <td className="truncate">{p.rules || '—'}</td>
                  <td className="truncate">{p.selective_conditions || '—'}</td>
                  <td>
                    <SamplingSummary policy={p} settings={chatDefaults.data} />
                  </td>
                  <td>
                    <div className="row-actions">
                      <button className="btn btn-sm btn-primary chat-settings-desktop" onClick={() => setEditing(p)}>
                        設定
                      </button>
                      <button className="btn btn-sm btn-danger" onClick={() => void remove(p)}>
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

      {showDialogs && (
        <DialogsPicker
          account={account}
          existing={new Set((policies.data ?? []).map((p) => p.chat_id))}
          onClose={() => setShowDialogs(false)}
          onAdded={async (title) => {
            setOk(`已加入「${title}」。`);
            await policies.reload();
          }}
        />
      )}
      {(creating || editing) && (
        <ChatPolicyForm
          policy={editing}
          accountId={account.id}
          settings={chatDefaults.data}
          settingsError={chatDefaults.error}
          onClose={() => {
            setCreating(false);
            setEditing(null);
          }}
          onSaved={async () => {
            setCreating(false);
            setEditing(null);
            setOk('聊天室設定已儲存。');
            await policies.reload();
          }}
        />
      )}
    </>
  );
}

function DialogsPicker({
  account,
  existing,
  onClose,
  onAdded,
}: {
  account: Account;
  existing: Set<number>;
  onClose: () => void;
  onAdded: (title: string) => Promise<void>;
}) {
  const { data, loading, error } = useLoad(() =>
    api.get<Dialog[]>(`/api/accounts/${account.id}/dialogs`).then(asArray),
  );
  const [filter, setFilter] = useState('');
  const [addingId, setAddingId] = useState<number | null>(null);
  const [actionError, setActionError] = useState('');
  const [added, setAdded] = useState<Set<number>>(new Set());

  const add = async (d: Dialog) => {
    setAddingId(d.chat_id);
    setActionError('');
    try {
      await api.post('/api/chat-policies', {
        account_id: account.id,
        chat_id: d.chat_id,
        chat_type: d.chat_type,
        title: d.title,
        accepted: true,
        full_access: false,
        selective: true,
        rules: '',
      });
      setAdded((prev) => new Set(prev).add(d.chat_id));
      await onAdded(d.title || String(d.chat_id));
    } catch (e) {
      setActionError(errMsg(e));
    } finally {
      setAddingId(null);
    }
  };

  const list = (data ?? []).filter(
    (d) => !filter.trim() || (d.title || '').toLowerCase().includes(filter.trim().toLowerCase()),
  );

  return (
    <Modal title="從對話清單加入" onClose={onClose} wide>
      <ErrorBox message={error || actionError} />
      <div className="toolbar">
        <input
          type="text"
          className="grow"
          placeholder="搜尋對話標題…"
          value={filter}
          onChange={(e) => setFilter(e.target.value)}
        />
      </div>
      {loading && !data ? (
        <Loading text="載入對話清單中…（帳號需已登入）" />
      ) : list.length === 0 ? (
        <Empty text="沒有對話。請確認帳號已登入並啟動。" />
      ) : (
        <div className="table-wrap" style={{ marginBottom: 0 }}>
          <table>
            <thead>
              <tr>
                <th>對話</th>
                <th>類型</th>
                <th>未讀</th>
                <th>最後訊息</th>
                <th></th>
              </tr>
            </thead>
            <tbody>
              {list.map((d) => {
                const already = existing.has(d.chat_id) || added.has(d.chat_id);
                return (
                  <tr key={d.chat_id}>
                    <td>
                      <strong>{d.title || '（無標題）'}</strong>
                      <div className="mono muted">{d.chat_id}</div>
                    </td>
                    <td>{d.chat_type || '—'}</td>
                    <td>{d.unread > 0 ? <Badge tone="info">{d.unread}</Badge> : '—'}</td>
                    <td className="truncate">{d.last_text || '—'}</td>
                    <td>
                      <button
                        className="btn btn-sm btn-primary"
                        disabled={already || addingId === d.chat_id}
                        onClick={() => void add(d)}
                      >
                        {already ? '已加入' : addingId === d.chat_id ? '加入中…' : '加入'}
                      </button>
                    </td>
                  </tr>
                );
              })}
            </tbody>
          </table>
        </div>
      )}
      <div className="modal-foot">
        <button className="btn" onClick={onClose}>
          關閉
        </button>
      </div>
    </Modal>
  );
}

function ChatPolicyForm({
  policy,
  accountId,
  settings,
  settingsError,
  onClose,
  onSaved,
}: {
  policy: ChatPolicy | null;
  accountId: number;
  settings: Settings | null;
  settingsError?: string;
  onClose: () => void;
  onSaved: () => Promise<void>;
}) {
  const [chatId, setChatId] = useState(policy ? String(policy.chat_id) : '');
  const [chatType, setChatType] = useState(policy?.chat_type ?? 'private');
  const [title, setTitle] = useState(policy?.title ?? '');
  const [accepted, setAccepted] = useState(policy?.accepted ?? true);
  const [fullAccess, setFullAccess] = useState(policy?.full_access ?? false);
  const [selective, setSelective] = useState(policy?.selective ?? true);
  const [rules, setRules] = useState(policy?.rules ?? '');
  const [selectiveConditions, setSelectiveConditions] = useState(policy?.selective_conditions ?? '');
  const [sampling, setSampling] = useState(() => initialSampling(policy));
  const [error, setError] = useState('');
  const [saving, setSaving] = useState(false);

  const save = async () => {
    if (!chatId.trim() || Number.isNaN(Number(chatId))) {
      setError('請輸入有效的 chat_id（數字）。');
      return;
    }
    const checked = samplingPayload(sampling);
    if (!checked.values) {
      setError(checked.error);
      return;
    }
    const samplingValues: Partial<typeof checked.values> = { ...checked.values };
    if (policy) {
      const original = samplingPayload(initialSampling(policy)).values;
      for (const key of Object.keys(checked.values) as (keyof typeof checked.values)[]) {
        // Preserve current stored values for fields the user did not edit.
        if (original && original[key] === checked.values[key]) delete samplingValues[key];
      }
    }
    setSaving(true);
    setError('');
    const body = {
      account_id: accountId,
      chat_id: Number(chatId),
      chat_type: chatType,
      title: title.trim(),
      accepted,
      full_access: fullAccess,
      selective,
      rules,
      selective_conditions: selectiveConditions,
      ...samplingValues,
    };
    try {
      if (policy) await api.put(`/api/chat-policies/${policy.id}`, body);
      else await api.post('/api/chat-policies', body);
      await onSaved();
    } catch (e) {
      setError(errMsg(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <Modal title={policy ? `聊天室設定：${policy.title || policy.chat_id}` : '手動新增聊天政策'} onClose={onClose} wide>
      <ErrorBox message={error} />
      <div className="form-row">
        <Field label="chat_id">
          <input type="number" value={chatId} onChange={(e) => setChatId(e.target.value)} placeholder="例如 -1001234567890" />
        </Field>
        <Field label="類型">
          <select value={chatType} onChange={(e) => setChatType(e.target.value)}>
            <option value="private">private（私訊）</option>
            <option value="group">group（群組）</option>
            <option value="supergroup">supergroup（超級群組）</option>
            <option value="channel">channel（頻道）</option>
          </select>
        </Field>
      </div>
      <Field label="標題（顯示用）">
        <input type="text" value={title} onChange={(e) => setTitle(e.target.value)} />
      </Field>
      <Field
        label="回覆策略（此聊天室）"
        hint="只套用到這個聊天室。例如：只回答訂單問題、不要主動發言…。留空表示使用「聊天室管理 → 預設值」中的通用回覆策略。"
      >
        <textarea
          value={rules}
          onChange={(e) => setRules(e.target.value)}
          placeholder={settings?.chat_default_reply_strategy || '例如：只回答與這個聊天室有關的問題'}
        />
      </Field>
      <Field
        label="選擇性回覆條件（沒有 @ 也沒有回覆助理時）"
        hint="只用於選擇性回覆的群組。沒有 @ 助理、也沒有回覆助理訊息的群組訊息，預設不回。這裡用自然語言寫下例外條件（一行一條），只有訊息明確符合其中一條時才會回覆。留空＝一律不回。@ 助理或回覆助理的訊息不受影響。"
      >
        <textarea
          value={selectiveConditions}
          onChange={(e) => setSelectiveConditions(e.target.value)}
          placeholder={'例如：\n有人詢問 COGC 系統的狀況或進度\n有人請「助理」幫忙'}
        />
      </Field>
      <SamplingFields
        policy={policy}
        draft={sampling}
        setDraft={setSampling}
        selective={Boolean(selective)}
        settings={settings}
        settingsError={settingsError}
      />
      <div className="check-row">
        <Toggle checked={accepted} onChange={setAccepted} label="Accepted（可指揮 Agent）" />
        <Toggle checked={fullAccess} onChange={setFullAccess} label="Full Access（完整本機）" />
        <Toggle checked={selective} onChange={setSelective} label="選擇性回覆" />
      </div>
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

/* ---------------- MCP ---------------- */

export function McpPage({ account }: ScopedProps) {
  const accountId = account?.id ?? null;
  const { data, loading, error, reload } = useLoad(
    () =>
      accountId
        ? api.get<McpServer[]>(`/api/mcp-servers?account_id=${accountId}`).then(asArray)
        : Promise.resolve([] as McpServer[]),
    [accountId],
  );
  const [editing, setEditing] = useState<McpServer | null>(null);
  const [creating, setCreating] = useState(false);
  const [actionError, setActionError] = useState('');
  const [ok, setOk] = useState('');

  if (!account) {
    return (
      <>
        <PageHead title="MCP Servers" />
        <NoAccount />
      </>
    );
  }

  const remove = async (m: McpServer) => {
    if (!confirmDelete(m.name)) return;
    setActionError('');
    try {
      await api.del(`/api/mcp-servers/${m.id}`);
      setOk('MCP Server 已刪除。');
      await reload();
    } catch (e) {
      setActionError(errMsg(e));
    }
  };

  const argsText = (m: McpServer) => (Array.isArray(m.args) ? m.args.join(' ') : m.args || '');

  return (
    <>
      <PageHead
        title="MCP Servers"
        desc={`目前帳號：${account.name}。外部工具伺服器（stdio 子程序或 HTTP）。`}
        actions={
          <button className="btn btn-primary" onClick={() => setCreating(true)}>
            新增 MCP Server
          </button>
        }
      />
      <ErrorBox message={error || actionError} />
      <OkBox message={ok} />
      {loading && !data ? (
        <Loading />
      ) : !data || data.length === 0 ? (
        <Empty text="尚無 MCP Server。" />
      ) : (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>名稱</th>
                <th>傳輸</th>
                <th>指令 / URL</th>
                <th>參數</th>
                <th>啟用</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              {data.map((m) => (
                <tr key={m.id}>
                  <td>
                    <strong>{m.name}</strong>
                  </td>
                  <td>
                    <Badge tone="info">{m.transport}</Badge>
                  </td>
                  <td className="mono truncate">{m.transport === 'http' ? m.url : m.command}</td>
                  <td className="mono truncate">{argsText(m) || '—'}</td>
                  <td>{m.enabled ? <Badge tone="ok">啟用</Badge> : <Badge>停用</Badge>}</td>
                  <td>
                    <div className="row-actions">
                      <button className="btn btn-sm" onClick={() => setEditing(m)}>
                        編輯
                      </button>
                      <button className="btn btn-sm btn-danger" onClick={() => void remove(m)}>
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
        <McpForm
          server={editing}
          accountId={account.id}
          onClose={() => {
            setCreating(false);
            setEditing(null);
          }}
          onSaved={async () => {
            setCreating(false);
            setEditing(null);
            setOk('MCP Server 已儲存。');
            await reload();
          }}
        />
      )}
    </>
  );
}

function McpForm({
  server,
  accountId,
  onClose,
  onSaved,
}: {
  server: McpServer | null;
  accountId: number;
  onClose: () => void;
  onSaved: () => Promise<void>;
}) {
  const [name, setName] = useState(server?.name ?? '');
  const [transport, setTransport] = useState<McpServer['transport']>(server?.transport ?? 'stdio');
  const [command, setCommand] = useState(server?.command ?? '');
  const [args, setArgs] = useState(
    server ? (Array.isArray(server.args) ? server.args.join('\n') : server.args || '') : '',
  );
  const [url, setUrl] = useState(server?.url ?? '');
  const [enabled, setEnabled] = useState(server?.enabled ?? true);
  const [error, setError] = useState('');
  const [saving, setSaving] = useState(false);

  const save = async () => {
    if (!name.trim()) {
      setError('請輸入名稱。');
      return;
    }
    if (transport === 'stdio' && !command.trim()) {
      setError('stdio 傳輸需填寫指令。');
      return;
    }
    if (transport === 'http' && !url.trim()) {
      setError('http 傳輸需填寫 URL。');
      return;
    }
    setSaving(true);
    setError('');
    const body = {
      account_id: accountId,
      name: name.trim(),
      transport,
      command: transport === 'stdio' ? command.trim() : '',
      args: args
        .split('\n')
        .map((s) => s.trim())
        .filter(Boolean),
      url: transport === 'http' ? url.trim() : '',
      enabled,
    };
    try {
      if (server) await api.put(`/api/mcp-servers/${server.id}`, body);
      else await api.post('/api/mcp-servers', body);
      await onSaved();
    } catch (e) {
      setError(errMsg(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <Modal title={server ? `編輯 MCP Server：${server.name}` : '新增 MCP Server'} onClose={onClose}>
      <ErrorBox message={error} />
      <div className="form-row">
        <Field label="名稱">
          <input type="text" value={name} onChange={(e) => setName(e.target.value)} placeholder="例如：filesystem" />
        </Field>
        <Field label="傳輸方式">
          <select value={transport} onChange={(e) => setTransport(e.target.value as McpServer['transport'])}>
            <option value="stdio">stdio（本機子程序）</option>
            <option value="http">http（遠端）</option>
          </select>
        </Field>
      </div>
      {transport === 'stdio' ? (
        <>
          <Field label="指令">
            <input type="text" value={command} onChange={(e) => setCommand(e.target.value)} placeholder="例如 npx" />
          </Field>
          <Field label="參數（每行一個）">
            <textarea
              value={args}
              onChange={(e) => setArgs(e.target.value)}
              placeholder={'-y\n@modelcontextprotocol/server-filesystem\n/data'}
            />
          </Field>
        </>
      ) : (
        <Field label="URL">
          <input type="url" value={url} onChange={(e) => setUrl(e.target.value)} placeholder="https://example.com/mcp" />
        </Field>
      )}
      <div className="check-row">
        <Toggle checked={enabled} onChange={setEnabled} label="啟用" />
      </div>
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
