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

export interface ScopeRef {
  scope_type: string;
  scope_id: string;
}

export interface LettaBlock {
  id: string;
  label: string;
  description: string;
  value: string;
  limit: number;
  read_only: boolean;
  hidden: boolean;
  tags?: string[];
  links?: ScopeRef[];
  created_at: string;
  updated_at: string;
  deleted_at?: string;
}

export interface MemoryVersion {
  id: number;
  memory_id: string;
  account_id: string;
  scope: string;
  chat_id: number;
  content: string;
  status: string;
  op: string;
  edited_by: string;
  created_at: string;
}

export interface LettaSleepTimeState {
  account_id: string;
  chat_id: number;
  last_msg_id: number;
  turns_since_run: number;
  last_activity_at: string;
  last_run_at: string;
  last_status: string;
  last_error: string;
  last_edits: number;
  run_count: number;
}

export interface LettaBlockVersion {
  id: number;
  block_id: string;
  version: number;
  label: string;
  description: string;
  value: string;
  limit: number;
  read_only: boolean;
  edited_by: string;
  edit_reason: string;
  created_at: string;
}

export interface LettaEditLog {
  id: number;
  account_id: string;
  chat_id: number;
  job_id: string;
  block_id: string;
  label: string;
  op: string;
  summary: string;
  edited_by: string;
  created_at: string;
}

export interface LettaFolder {
  id: string;
  account_id: string;
  name: string;
  description: string;
  file_count: number;
  created_at: string;
  updated_at: string;
}

export interface LettaFolderFile {
  id: string;
  folder_id: string;
  name: string;
  content?: string;
  mime_type: string;
  char_count: number;
  created_at: string;
  updated_at: string;
}

export interface LettaToolRule {
  type: 'run_first' | 'exit_loop' | 'constrain_child_tools' | 'max_count_per_step' | 'required_before_exit' | string;
  tool_name: string;
  children?: string[];
  max_count_limit?: number;
}

export interface LettaSleepTimeConfig {
  enabled: boolean;
  frequency: number;
  idle_minutes: number;
}

export interface LettaContextOverview {
  model: string;
  context_limit: number;
  warn_threshold: number;
  compaction_threshold: number;
  system_prompt_tokens: number;
  core_memory_tokens: number;
  read_only_blocks_tokens: number;
  mutable_blocks_tokens: number;
  summary_tokens: number;
  history_tokens: number;
  history_messages: number;
  tool_defs_tokens: number;
  archival_count: number;
  folder_files_count: number;
  total_estimated_tokens: number;
  usage_percent: number;
  blocks: { id: string; label: string; read_only: boolean; chars: number; limit: number; tokens: number }[];
}

function NoAccount() {
  return <Empty text="請先在頂欄選擇一個 TG 帳號。" />;
}

/* ---------------- 核心記憶區塊 ---------------- */

export function LettaBlocksPage({ account }: ScopedProps) {
  const accountId = account?.id ?? null;
  const { data, loading, error, reload } = useLoad(
    () =>
      accountId
        ? api.get<LettaBlock[]>(`/api/letta/blocks?account_id=${encodeURIComponent(String(accountId))}`).then(asArray)
        : Promise.resolve([] as LettaBlock[]),
    [accountId],
  );
  const { data: deletedData, reload: reloadDeleted } = useLoad(
    () => (accountId ? api.get<LettaBlock[]>('/api/letta/blocks/deleted').then(asArray) : Promise.resolve([] as LettaBlock[])),
    [accountId],
  );
  const [showDeleted, setShowDeleted] = useState(false);
  const [editing, setEditing] = useState<LettaBlock | 'new' | null>(null);
  const [verBlock, setVerBlock] = useState<LettaBlock | null>(null);
  const [linkBlock, setLinkBlock] = useState<LettaBlock | null>(null);
  const [memfsFiles, setMemfsFiles] = useState<Record<string, string> | null>(null);
  const [actionError, setActionError] = useState('');
  const [ok, setOk] = useState('');

  if (!account) return <NoAccount />;
  const list = data ?? [];

  const remove = async (b: LettaBlock) => {
    if (!confirmDelete(`記憶區塊「${b.label}」`)) return;
    setActionError('');
    setOk('');
    try {
      await api.del(`/api/letta/blocks/${encodeURIComponent(b.id)}`);
      setOk('已軟刪除記憶區塊（版本紀錄已保留，可隨時還原）。');
      await Promise.all([reload(), reloadDeleted()]);
    } catch (e) {
      setActionError(errMsg(e));
    }
  };

  const restoreBlock = async (b: LettaBlock) => {
    setActionError('');
    setOk('');
    try {
      await api.post(`/api/letta/blocks/${encodeURIComponent(b.id)}/restore`, {});
      setOk(`已還原記憶區塊「${b.label}」。`);
      await Promise.all([reload(), reloadDeleted()]);
    } catch (e) {
      setActionError(errMsg(e));
    }
  };

  const exportMemFS = async () => {
    setActionError('');
    try {
      const res = await api.get<{ files: Record<string, string> }>(
        `/api/letta/blocks/export-memfs?account_id=${encodeURIComponent(String(account.id))}`,
      );
      setMemfsFiles(res.files ?? {});
    } catch (e) {
      setActionError(errMsg(e));
    }
  };

  return (
    <>
      <PageHead
        title="核心記憶區塊（Core Memory Blocks）"
        desc="常駐上下文區塊（含可由 Agent 自行微調的 persona 與共享工作區塊），支援版本歷史回滾與 Markdown memfs 匯出。"
        actions={
          <>
            <button className="btn btn-sm" onClick={() => setShowDeleted((v) => !v)}>
              {showDeleted ? '隱藏已刪除' : `已刪除（${(deletedData ?? []).length}）`}
            </button>
            <button className="btn btn-sm" onClick={() => void exportMemFS()}>
              匯出 Markdown
            </button>
            <button className="btn btn-primary" onClick={() => setEditing('new')}>
              + 新增記憶區塊
            </button>
          </>
        }
      />
      <ErrorBox message={error || actionError} />
      <OkBox message={ok} />
      {loading ? (
        <Loading />
      ) : list.length === 0 ? (
        <Empty text="尚無核心記憶區塊。" />
      ) : (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>標籤 Label</th>
                <th>說明與內容</th>
                <th>字數</th>
                <th>屬性</th>
                <th>共享範圍</th>
                <th>更新時間</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {list.map((b) => {
                const chars = Array.from(b.value || '').length;
                return (
                  <tr key={b.id}>
                    <td>
                      <strong>{b.label}</strong>
                      <div className="mono small muted">{b.id}</div>
                    </td>
                    <td style={{ maxWidth: 420 }}>
                      {b.description && <div className="muted small" style={{ marginBottom: 4 }}>{b.description}</div>}
                      <div className="pre-wrap small">{b.value || '（空）'}</div>
                    </td>
                    <td className="mono small" style={{ whiteSpace: 'nowrap' }}>
                      {chars} / {b.limit}
                    </td>
                    <td>
                      <div className="row-actions">
                        <Badge tone={b.read_only ? 'info' : 'ok'}>{b.read_only ? '唯讀（快取前綴）' : '可寫'}</Badge>
                        {b.hidden && <Badge tone="muted">隱藏</Badge>}
                      </div>
                    </td>
                    <td>
                      {(b.links ?? []).length === 0 ? (
                        <span className="muted small">—</span>
                      ) : (
                        (b.links ?? []).map((l, i) => (
                          <div key={i} className="mono small">
                            {l.scope_type}:{l.scope_id}
                          </div>
                        ))
                      )}
                    </td>
                    <td style={{ whiteSpace: 'nowrap' }}>{fmtTime(b.updated_at)}</td>
                    <td>
                      <div className="row-actions">
                        <button className="btn btn-sm" onClick={() => setEditing(b)}>
                          編輯
                        </button>
                        <button className="btn btn-sm" onClick={() => setLinkBlock(b)}>
                          共享
                        </button>
                        <button className="btn btn-sm" onClick={() => setVerBlock(b)}>
                          版本
                        </button>
                        <button className="btn btn-sm btn-danger" onClick={() => void remove(b)}>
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

      {showDeleted && (
        <div className="card" style={{ marginTop: 14 }}>
          <h3>已刪除的記憶區塊（可還原）</h3>
          {(deletedData ?? []).length === 0 ? (
            <div className="muted small">目前沒有已刪除的記憶區塊。</div>
          ) : (
            <div className="table-wrap">
              <table>
                <thead>
                  <tr><th>標籤</th><th>最後內容</th><th>刪除時間</th><th /></tr>
                </thead>
                <tbody>
                  {(deletedData ?? []).map((b) => (
                    <tr key={b.id}>
                      <td><strong>{b.label}</strong><div className="mono small muted">{b.id}</div></td>
                      <td className="pre-wrap small">{b.value || '（空）'}</td>
                      <td style={{ whiteSpace: 'nowrap' }}>{b.deleted_at ? fmtTime(b.deleted_at) : '—'}</td>
                      <td>
                        <div className="row-actions">
                          <button className="btn btn-sm" onClick={() => setVerBlock(b)}>版本</button>
                          <button className="btn btn-primary btn-sm" onClick={() => void restoreBlock(b)}>還原</button>
                        </div>
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </div>
      )}

      {editing && (
        <BlockModal
          accountId={String(account.id)}
          block={editing === 'new' ? null : editing}
          onClose={() => setEditing(null)}
          onSaved={async () => {
            setEditing(null);
            setOk('已儲存記憶區塊。');
            await reload();
          }}
        />
      )}

      {verBlock && (
        <BlockVersionsModal
          block={verBlock}
          onClose={() => setVerBlock(null)}
          onRolledBack={async () => {
            setVerBlock(null);
            setOk('已回滾至指定版本。');
            await reload();
          }}
        />
      )}

      {linkBlock && (
        <BlockLinksModal
          block={linkBlock}
          accountId={String(account.id)}
          onClose={() => setLinkBlock(null)}
          onChanged={async () => {
            await reload();
            setLinkBlock(null);
          }}
        />
      )}

      {memfsFiles && (
        <Modal title="Markdown + YAML 記憶備份（memfs）" onClose={() => setMemfsFiles(null)} wide>
          {Object.entries(memfsFiles).map(([fname, content]) => (
            <div key={fname} className="card" style={{ marginBottom: 10 }}>
              <div className="mono small" style={{ fontWeight: 600, marginBottom: 4 }}>{fname}</div>
              <pre className="pre-wrap mono small" style={{ margin: 0 }}>{content}</pre>
            </div>
          ))}
          <div className="modal-foot">
            <button className="btn" onClick={() => setMemfsFiles(null)}>關閉</button>
          </div>
        </Modal>
      )}
    </>
  );
}

function BlockModal({
  accountId,
  block,
  onClose,
  onSaved,
}: {
  accountId: string;
  block: LettaBlock | null;
  onClose: () => void;
  onSaved: () => Promise<void>;
}) {
  const [label, setLabel] = useState(block?.label ?? '');
  const [description, setDescription] = useState(block?.description ?? '');
  const [value, setValue] = useState(block?.value ?? '');
  const [limit, setLimit] = useState(String(block?.limit ?? 4000));
  const [readOnly, setReadOnly] = useState(block?.read_only ?? false);
  const [hidden, setHidden] = useState(block?.hidden ?? false);
  const [scopeType, setScopeType] = useState('account');
  const [scopeId, setScopeId] = useState(accountId);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState('');

  const save = async () => {
    if (!label.trim()) {
      setError('請輸入區塊標籤 Label。');
      return;
    }
    setSaving(true);
    setError('');
    try {
      const lim = Math.max(100, Number(limit) || 4000);
      if (block) {
        await api.put(`/api/letta/blocks/${encodeURIComponent(block.id)}`, {
          label: label.trim(),
          description,
          value,
          limit: lim,
          read_only: readOnly,
          hidden,
        });
      } else {
        await api.post('/api/letta/blocks', {
          label: label.trim(),
          description,
          value,
          limit: lim,
          read_only: readOnly,
          hidden,
          scope_type: scopeType,
          scope_id: scopeType === 'global' ? 'default' : scopeId.trim() || accountId,
        });
      }
      await onSaved();
    } catch (e) {
      setError(errMsg(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <Modal title={block ? `編輯記憶區塊：${block.label}` : '新增記憶區塊'} onClose={onClose} wide>
      <ErrorBox message={error} />
      <Field label="標籤 Label" hint="例如：persona、working_notes、project_state">
        <input type="text" value={label} onChange={(e) => setLabel(e.target.value)} />
      </Field>
      <Field label="說明 Description" hint="告訴 Agent 這個區塊的用途與維護原則。">
        <input type="text" value={description} onChange={(e) => setDescription(e.target.value)} />
      </Field>
      <Field label="字數上限（字元）">
        <input type="number" min={100} max={50000} value={limit} onChange={(e) => setLimit(e.target.value)} />
      </Field>
      {!block && (
        <div className="form-row">
          <Field label="初始掛載範圍">
            <select value={scopeType} onChange={(e) => setScopeType(e.target.value)}>
              <option value="account">帳號專用（account）</option>
              <option value="global">全平台共用（global）</option>
              <option value="chat">單一聊天室（chat）</option>
            </select>
          </Field>
          {scopeType !== 'global' && (
            <Field label="Scope ID" hint={scopeType === 'chat' ? '格式：accountID:chatID' : '帳號 ID'}>
              <input type="text" value={scopeId} onChange={(e) => setScopeId(e.target.value)} />
            </Field>
          )}
        </div>
      )}
      <div className="form-row">
        <label className="check">
          <input type="checkbox" checked={readOnly} onChange={(e) => setReadOnly(e.target.checked)} />
          <span>唯讀（read_only，放入穩定 Prompt 快取前綴，Agent 不可改寫）</span>
        </label>
        <label className="check">
          <input type="checkbox" checked={hidden} onChange={(e) => setHidden(e.target.checked)} />
          <span>隱藏（暫停注入上下文）</span>
        </label>
      </div>
      <Field label="內容 Value">
        <textarea rows={8} value={value} onChange={(e) => setValue(e.target.value)} />
      </Field>
      <div className="modal-foot">
        <button className="btn" onClick={onClose}>取消</button>
        <button className="btn btn-primary" disabled={saving} onClick={() => void save()}>
          {saving ? '儲存中…' : '儲存'}
        </button>
      </div>
    </Modal>
  );
}

function BlockVersionsModal({
  block,
  onClose,
  onRolledBack,
}: {
  block: LettaBlock;
  onClose: () => void;
  onRolledBack: () => Promise<void>;
}) {
  const { data, loading, error } = useLoad(
    () => api.get<LettaBlockVersion[]>(`/api/letta/blocks/${encodeURIComponent(block.id)}/versions`).then(asArray),
    [block.id],
  );
  const [busy, setBusy] = useState(false);
  const [actErr, setActErr] = useState('');

  const rollback = async (version: number) => {
    if (!window.confirm(`確定要將「${block.label}」回滾到 v${version} 嗎？`)) return;
    setBusy(true);
    setActErr('');
    try {
      await api.post(`/api/letta/blocks/${encodeURIComponent(block.id)}/rollback`, { version });
      await onRolledBack();
    } catch (e) {
      setActErr(errMsg(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Modal title={`版本歷史：${block.label}`} onClose={onClose} wide>
      <ErrorBox message={error || actErr} />
      {loading ? (
        <Loading />
      ) : (data ?? []).length === 0 ? (
        <Empty text="尚無版本快照。" />
      ) : (
        (data ?? []).map((v) => (
          <div key={v.id} className="card" style={{ marginBottom: 10 }}>
            <div className="row-actions" style={{ justifyContent: 'space-between', marginBottom: 6 }}>
              <div>
                <Badge tone="info">v{v.version}</Badge>{' '}
                <span className="small muted">操作者：{v.edited_by || '—'} · {v.edit_reason} · {fmtTime(v.created_at)}</span>
              </div>
              <button className="btn btn-sm" disabled={busy} onClick={() => void rollback(v.version)}>
                回滾到此版本
              </button>
            </div>
            <div className="pre-wrap small">{v.value || '（空）'}</div>
          </div>
        ))
      )}
      <div className="modal-foot">
        <button className="btn" onClick={onClose}>關閉</button>
      </div>
    </Modal>
  );
}

function BlockLinksModal({
  block,
  accountId,
  onClose,
  onChanged,
}: {
  block: LettaBlock;
  accountId: string;
  onClose: () => void;
  onChanged: () => Promise<void>;
}) {
  const [scopeType, setScopeType] = useState('chat');
  const [scopeId, setScopeId] = useState(`${accountId}:`);
  const [err, setErr] = useState('');
  const [busy, setBusy] = useState(false);

  const addLink = async () => {
    setBusy(true);
    setErr('');
    try {
      const sid = scopeType === 'global' ? 'default' : scopeId.trim();
      await api.post(`/api/letta/blocks/${encodeURIComponent(block.id)}/links`, { scope_type: scopeType, scope_id: sid });
      await onChanged();
    } catch (e) {
      setErr(errMsg(e));
    } finally {
      setBusy(false);
    }
  };

  const delLink = async (l: ScopeRef) => {
    setBusy(true);
    setErr('');
    try {
      await api.del(
        `/api/letta/blocks/${encodeURIComponent(block.id)}/links?scope_type=${encodeURIComponent(l.scope_type)}&scope_id=${encodeURIComponent(l.scope_id)}`,
      );
      await onChanged();
    } catch (e) {
      setErr(errMsg(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <Modal title={`共享區塊範圍：${block.label}`} onClose={onClose}>
      <ErrorBox message={err} />
      <div style={{ marginBottom: 12 }}>
        <div className="small muted" style={{ marginBottom: 6 }}>目前已掛載範圍</div>
        {(block.links ?? []).map((l, i) => (
          <div key={i} className="row-actions" style={{ justifyContent: 'space-between', marginBottom: 6 }}>
            <span className="mono small">{l.scope_type}:{l.scope_id}</span>
            <button className="btn btn-sm btn-danger" disabled={busy} onClick={() => void delLink(l)}>解除</button>
          </div>
        ))}
      </div>
      <Field label="新增共享範圍">
        <select value={scopeType} onChange={(e) => setScopeType(e.target.value)}>
          <option value="global">全平台共用（global）</option>
          <option value="account">帳號（account）</option>
          <option value="chat">聊天室（chat）</option>
        </select>
      </Field>
      {scopeType !== 'global' && (
        <Field label="Scope ID" hint={scopeType === 'chat' ? '格式：accountID:chatID' : '帳號 ID'}>
          <input type="text" value={scopeId} onChange={(e) => setScopeId(e.target.value)} />
        </Field>
      )}
      <div className="modal-foot">
        <button className="btn" onClick={onClose}>關閉</button>
        <button className="btn btn-primary" disabled={busy} onClick={() => void addLink()}>新增連結</button>
      </div>
    </Modal>
  );
}

/* ---------------- 知識庫資料夾 ---------------- */

export function LettaFoldersPage({ account }: ScopedProps) {
  const accountId = account?.id ?? null;
  const { data, loading, error, reload } = useLoad(
    () =>
      accountId
        ? api.get<LettaFolder[]>(`/api/letta/folders?account_id=${encodeURIComponent(String(accountId))}`).then(asArray)
        : Promise.resolve([] as LettaFolder[]),
    [accountId],
  );
  const [selectedFolder, setSelectedFolder] = useState<LettaFolder | null>(null);
  const { data: files, reload: reloadFiles } = useLoad(
    () =>
      selectedFolder
        ? api.get<LettaFolderFile[]>(`/api/letta/folders/${encodeURIComponent(selectedFolder.id)}/files`).then(asArray)
        : Promise.resolve([] as LettaFolderFile[]),
    [selectedFolder?.id],
  );
  const [newName, setNewName] = useState('');
  const [newDesc, setNewDesc] = useState('');
  const [fileName, setFileName] = useState('');
  const [fileContent, setFileContent] = useState('');
  const [busy, setBusy] = useState(false);
  const [actErr, setActErr] = useState('');
  const [ok, setOk] = useState('');

  if (!account) return <NoAccount />;
  const folders = data ?? [];

  const createFolder = async () => {
    if (!newName.trim()) return;
    setBusy(true);
    setActErr('');
    setOk('');
    try {
      const f = await api.post<LettaFolder>('/api/letta/folders', {
        account_id: String(account.id),
        name: newName.trim(),
        description: newDesc.trim(),
      });
      setNewName('');
      setNewDesc('');
      setSelectedFolder(f);
      setOk('已建立知識庫資料夾。');
      await reload();
    } catch (e) {
      setActErr(errMsg(e));
    } finally {
      setBusy(false);
    }
  };

  const deleteFolder = async (f: LettaFolder) => {
    if (!confirmDelete(`資料夾「${f.name}」`)) return;
    try {
      await api.del(`/api/letta/folders/${encodeURIComponent(f.id)}`);
      if (selectedFolder?.id === f.id) setSelectedFolder(null);
      await reload();
    } catch (e) {
      setActErr(errMsg(e));
    }
  };

  const importFile = async () => {
    if (!selectedFolder || !fileName.trim() || !fileContent.trim()) return;
    setBusy(true);
    setActErr('');
    setOk('');
    try {
      await api.post(`/api/letta/folders/${encodeURIComponent(selectedFolder.id)}/files`, {
        name: fileName.trim(),
        content: fileContent,
        mime_type: 'text/plain',
      });
      setFileName('');
      setFileContent('');
      setOk('已匯入並切塊索引。');
      await reloadFiles();
      await reload();
    } catch (e) {
      setActErr(errMsg(e));
    } finally {
      setBusy(false);
    }
  };

  const deleteFile = async (ff: LettaFolderFile) => {
    if (!selectedFolder || !confirmDelete(`檔案「${ff.name}」`)) return;
    try {
      await api.del(`/api/letta/folders/${encodeURIComponent(selectedFolder.id)}/files/${encodeURIComponent(ff.id)}`);
      await reloadFiles();
      await reload();
    } catch (e) {
      setActErr(errMsg(e));
    }
  };

  return (
    <>
      <PageHead
        title="知識庫資料夾（Sources / Folders）"
        desc="匯入文字或 Markdown 文件，自動切塊與向量索引，讓 Agent 可透過 open_files / grep_files / semantic_search_files 查詢。"
      />
      <ErrorBox message={error || actErr} />
      <OkBox message={ok} />
      <div className="card" style={{ marginBottom: 14 }}>
        <h3>建立新資料夾</h3>
        <div className="form-row">
          <Field label="資料夾名稱">
            <input type="text" value={newName} onChange={(e) => setNewName(e.target.value)} placeholder="例如：runbooks、specs" />
          </Field>
          <Field label="說明">
            <input type="text" value={newDesc} onChange={(e) => setNewDesc(e.target.value)} placeholder="用途簡述" />
          </Field>
        </div>
        <button className="btn btn-primary btn-sm" disabled={busy} onClick={() => void createFolder()}>建立資料夾</button>
      </div>

      {loading ? (
        <Loading />
      ) : folders.length === 0 ? (
        <Empty text="尚無知識庫資料夾。" />
      ) : (
        <div className="table-wrap" style={{ marginBottom: 14 }}>
          <table>
            <thead>
              <tr><th>名稱</th><th>說明</th><th>檔案數</th><th>建立時間</th><th /></tr>
            </thead>
            <tbody>
              {folders.map((f) => (
                <tr key={f.id}>
                  <td><strong>{f.name}</strong></td>
                  <td>{f.description || '—'}</td>
                  <td className="mono">{f.file_count}</td>
                  <td>{fmtTime(f.created_at)}</td>
                  <td>
                    <div className="row-actions">
                      <button className="btn btn-sm" onClick={() => setSelectedFolder(f)}>管理檔案</button>
                      <button className="btn btn-sm btn-danger" onClick={() => void deleteFolder(f)}>刪除</button>
                    </div>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}

      {selectedFolder && (
        <div className="card">
          <h3>資料夾「{selectedFolder.name}」的檔案</h3>
          <div className="form-row">
            <Field label="檔名">
              <input type="text" value={fileName} onChange={(e) => setFileName(e.target.value)} placeholder="例如：deploy.md" />
            </Field>
            <Field label="或從本機選檔匯入">
              <input
                type="file"
                accept=".txt,.md,.json,.csv,.yaml,.yml,.log"
                onChange={(e) => {
                  const f = e.target.files?.[0];
                  if (!f) return;
                  setFileName(f.name);
                  void f.text().then((t) => setFileContent(t));
                }}
              />
            </Field>
          </div>
          <Field label="檔案內容">
            <textarea rows={5} value={fileContent} onChange={(e) => setFileContent(e.target.value)} placeholder="貼上文件純文字或 Markdown 內容…" />
          </Field>
          <button className="btn btn-primary btn-sm" disabled={busy} onClick={() => void importFile()}>匯入檔案</button>
          <div style={{ marginTop: 12 }}>
            {(files ?? []).length === 0 ? (
              <div className="muted small">此資料夾尚無檔案。</div>
            ) : (
              <table>
                <thead><tr><th>檔名</th><th>字元數</th><th>匯入時間</th><th /></tr></thead>
                <tbody>
                  {(files ?? []).map((ff) => (
                    <tr key={ff.id}>
                      <td className="mono">{ff.name}</td>
                      <td className="mono">{ff.char_count}</td>
                      <td>{fmtTime(ff.created_at)}</td>
                      <td><button className="btn btn-sm btn-danger" onClick={() => void deleteFile(ff)}>刪除</button></td>
                    </tr>
                  ))}
                </tbody>
              </table>
            )}
          </div>
        </div>
      )}
    </>
  );
}

/* ---------------- 記憶編輯紀錄 ---------------- */

export function LettaEditLogPage({ account }: ScopedProps) {
  const accountId = account?.id ?? null;
  const { data, loading, error, reload } = useLoad(
    () =>
      accountId
        ? api.get<LettaEditLog[]>(`/api/letta/edit-log?account_id=${encodeURIComponent(String(accountId))}&limit=100`).then(asArray)
        : Promise.resolve([] as LettaEditLog[]),
    [accountId],
  );
  const [verMemId, setVerMemId] = useState<string | null>(null);
  const [memVers, setMemVers] = useState<MemoryVersion[]>([]);
  const [actionErr, setActionErr] = useState('');
  const [ok, setOk] = useState('');

  if (!account) return <NoAccount />;
  const list = data ?? [];

  const openMemVersions = async (memoryId: string) => {
    setActionErr('');
    setOk('');
    setVerMemId(memoryId);
    try {
      const vs = await api.get<MemoryVersion[]>(`/api/memories/${encodeURIComponent(memoryId)}/versions`).then(asArray);
      setMemVers(vs);
    } catch (e) {
      setActionErr(errMsg(e));
    }
  };

  const restoreMemVersion = async (v: MemoryVersion) => {
    setActionErr('');
    try {
      await api.post(`/api/memories/${encodeURIComponent(v.memory_id)}/restore`, { version_id: v.id });
      setOk(`已還原長期記憶 ${v.memory_id} 至快照 #${v.id}。`);
      setVerMemId(null);
      await reload();
    } catch (e) {
      setActionErr(errMsg(e));
    }
  };

  return (
    <>
      <PageHead
        title="記憶編輯紀錄"
        desc="所有核心記憶區塊、歸檔記憶與人物公開筆記的即時寫入紀錄，支援檢視與還原歷史版本。"
        actions={<button className="btn btn-sm" onClick={() => void reload()}>重新整理</button>}
      />
      <ErrorBox message={error || actionErr} />
      <OkBox message={ok} />
      {loading ? (
        <Loading />
      ) : list.length === 0 ? (
        <Empty text="尚無記憶編輯紀錄。" />
      ) : (
        <div className="table-wrap">
          <table>
            <thead>
              <tr><th>時間</th><th>操作者</th><th>操作</th><th>區塊 / 目標</th><th>內容摘要</th><th /></tr>
            </thead>
            <tbody>
              {list.map((e) => (
                <tr key={e.id}>
                  <td style={{ whiteSpace: 'nowrap' }}>{fmtTime(e.created_at)}</td>
                  <td><Badge tone={e.edited_by === 'admin' ? 'info' : e.edited_by === 'sleeptime' ? 'warn' : 'ok'}>{e.edited_by || 'agent'}</Badge></td>
                  <td className="mono small">{e.op}</td>
                  <td className="mono small">{e.label}</td>
                  <td className="pre-wrap small">{e.summary}</td>
                  <td>
                    {e.label === 'archival' && e.block_id && (
                      <button className="btn btn-sm" onClick={() => void openMemVersions(e.block_id)}>版本</button>
                    )}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
      {verMemId && (
        <Modal title={`長期記憶版本歷史：${verMemId}`} onClose={() => setVerMemId(null)}>
          {memVers.length === 0 ? (
            <div className="muted small">此記憶尚無版本快照。</div>
          ) : (
            <div className="table-wrap">
              <table>
                <thead><tr><th>#</th><th>操作</th><th>狀態</th><th>內容</th><th>時間</th><th /></tr></thead>
                <tbody>
                  {memVers.map((v) => (
                    <tr key={v.id}>
                      <td className="mono small">{v.id}</td>
                      <td className="mono small">{v.op}</td>
                      <td><Badge tone={v.status === 'approved' ? 'ok' : 'muted'}>{v.status}</Badge></td>
                      <td className="pre-wrap small">{v.content}</td>
                      <td style={{ whiteSpace: 'nowrap' }}>{fmtTime(v.created_at)}</td>
                      <td><button className="btn btn-sm btn-primary" onClick={() => void restoreMemVersion(v)}>還原</button></td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </Modal>
      )}
    </>
  );
}

/* ---------------- 上下文用量・睡眠整理・工具規則・Agent File ---------------- */

export function LettaOpsPage({ account }: ScopedProps) {
  const accountId = account?.id ?? null;
  const [chatId, setChatId] = useState('');
  const { data: overview, reload: reloadOverview } = useLoad(
    () =>
      accountId
        ? api.get<LettaContextOverview>(`/api/letta/context-overview?account_id=${encodeURIComponent(String(accountId))}&chat_id=${encodeURIComponent(chatId.trim())}`)
        : Promise.resolve(null),
    [accountId, chatId],
  );
  const { data: stCfg, setData: setStCfg } = useLoad(
    () => api.get<LettaSleepTimeConfig>('/api/letta/sleeptime'),
    [],
  );
  const { data: stStates, reload: reloadStStates } = useLoad(
    () =>
      accountId
        ? api.get<LettaSleepTimeState[]>(`/api/letta/sleeptime/states?account_id=${encodeURIComponent(String(accountId))}`).then(asArray)
        : Promise.resolve([] as LettaSleepTimeState[]),
    [accountId],
  );
  const { data: rules, setData: setRules } = useLoad(
    () =>
      accountId
        ? api.get<LettaToolRule[]>(`/api/letta/tool-rules?account_id=${encodeURIComponent(String(accountId))}`).then(asArray)
        : Promise.resolve([] as LettaToolRule[]),
    [accountId],
  );
  const [newRuleType, setNewRuleType] = useState<string>('exit_loop');
  const [newRuleTool, setNewRuleTool] = useState('');
  const [newRuleExtra, setNewRuleExtra] = useState('');
  const [afText, setAfText] = useState('');
  const [err, setErr] = useState('');
  const [ok, setOk] = useState('');
  const [busy, setBusy] = useState(false);

  if (!account) return <NoAccount />;

  const saveSleepTime = async () => {
    if (!stCfg) return;
    setBusy(true); setErr(''); setOk('');
    try {
      const saved = await api.put<LettaSleepTimeConfig>('/api/letta/sleeptime', stCfg);
      setStCfg(saved);
      setOk('已儲存背景記憶整理設定。');
    } catch (e) { setErr(errMsg(e)); } finally { setBusy(false); }
  };

  const runSleepTimeNow = async () => {
    if (!chatId.trim()) { setErr('請先輸入目標 Chat ID 再手動觸發整理。'); return; }
    setBusy(true); setErr(''); setOk('');
    try {
      await api.post('/api/letta/sleeptime/run', { account_id: String(account.id), chat_id: Number(chatId.trim()) });
      setOk('已完成一次背景記憶整理。');
    } catch (e) { setErr(errMsg(e)); } finally { setBusy(false); }
  };

  const addRule = () => {
    if (!newRuleTool.trim()) return;
    const r: LettaToolRule = { type: newRuleType, tool_name: newRuleTool.trim() };
    if (newRuleType === 'max_count_per_step') r.max_count_limit = Math.max(1, Number(newRuleExtra) || 3);
    if (newRuleType === 'constrain_child_tools') r.children = newRuleExtra.split(',').map((s) => s.trim()).filter(Boolean);
    setRules([...(rules ?? []), r]);
    setNewRuleTool('');
    setNewRuleExtra('');
  };

  const saveRules = async () => {
    setBusy(true); setErr(''); setOk('');
    try {
      await api.put('/api/letta/tool-rules', { account_id: String(account.id), rules: rules ?? [] });
      setOk('已儲存工具規則。');
    } catch (e) { setErr(errMsg(e)); } finally { setBusy(false); }
  };

  const importAgentFile = async () => {
    if (!afText.trim()) return;
    setBusy(true); setErr(''); setOk('');
    try {
      const parsed = JSON.parse(afText);
      const res = await api.post<{ blocks: number; memories: number; skills: number; folders: number }>(
        `/api/letta/agentfile/import?account_id=${encodeURIComponent(String(account.id))}`,
        parsed,
      );
      setOk(`匯入完成：區塊 ${res.blocks}、記憶 ${res.memories}、Skills ${res.skills}、資料夾 ${res.folders}。`);
      setAfText('');
    } catch (e) { setErr(errMsg(e)); } finally { setBusy(false); }
  };

  return (
    <>
      <PageHead title="上下文用量與 Letta 設定" desc="檢視上下文視窗佔用、背景睡眠記憶整理頻率、宣告式工具規則與 .af 單檔備份匯出入。" />
      <ErrorBox message={err} />
      <OkBox message={ok} />

      <div className="card" style={{ marginBottom: 14 }}>
        <div className="row-actions" style={{ justifyContent: 'space-between', marginBottom: 8 }}>
          <h3>上下文視窗用量（Context Window Overview）</h3>
          <div className="row-actions">
            <input type="text" style={{ width: 160 }} placeholder="可選 Chat ID" value={chatId} onChange={(e) => setChatId(e.target.value)} />
            <button className="btn btn-sm" onClick={() => void reloadOverview()}>重新計算</button>
          </div>
        </div>
        {overview && (
          <>
            <div className="job-meta-grid" style={{ marginBottom: 10 }}>
              <div><span className="muted small">模型 / 視窗上限</span><div className="mono small">{overview.model || '預設'} / {overview.context_limit.toLocaleString()}</div></div>
              <div><span className="muted small">預估總 Token</span><div className="mono small">{overview.total_estimated_tokens.toLocaleString()} ({overview.usage_percent.toFixed(1)}%)</div></div>
              <div><span className="muted small">警告 / 壓縮閾值</span><div className="mono small">{overview.warn_threshold.toLocaleString()} / {overview.compaction_threshold.toLocaleString()}</div></div>
              <div><span className="muted small">歸檔記憶 / 知識檔</span><div className="mono small">{overview.archival_count} 則 / {overview.folder_files_count} 檔</div></div>
            </div>
            <div className="small muted">
              系統指令 {overview.system_prompt_tokens} · 核心區塊 {overview.core_memory_tokens}（唯讀 {overview.read_only_blocks_tokens} / 可寫 {overview.mutable_blocks_tokens}）· 摘要 {overview.summary_tokens} · 歷史 {overview.history_tokens}（{overview.history_messages} 則）· 工具定義 {overview.tool_defs_tokens}
            </div>
          </>
        )}
      </div>

      <div className="card" style={{ marginBottom: 14 }}>
        <h3>背景記憶整理（Sleep-time Agent）</h3>
        {stCfg && (
          <>
            <label className="check" style={{ marginBottom: 10 }}>
              <input type="checkbox" checked={stCfg.enabled} onChange={(e) => setStCfg({ ...stCfg, enabled: e.target.checked })} />
              <span>啟用背景睡眠整理（取代每輪即時抽記憶，降低主回覆延遲）</span>
            </label>
            <div className="form-row">
              <Field label="每隔幾輪整理一次">
                <input type="number" min={1} max={100} value={stCfg.frequency} onChange={(e) => setStCfg({ ...stCfg, frequency: Number(e.target.value) || 5 })} />
              </Field>
              <Field label="聊天室閒置幾分鐘後整理">
                <input type="number" min={1} max={1440} value={stCfg.idle_minutes} onChange={(e) => setStCfg({ ...stCfg, idle_minutes: Number(e.target.value) || 5 })} />
              </Field>
            </div>
            <div className="row-actions">
              <button className="btn btn-primary btn-sm" disabled={busy} onClick={() => void saveSleepTime()}>儲存設定</button>
              <button className="btn btn-sm" disabled={busy} onClick={() => void runSleepTimeNow()}>對上方 Chat ID 立即整理</button>
              <button className="btn btn-sm" onClick={() => void reloadStStates()}>更新執行紀錄</button>
            </div>
            {(stStates ?? []).length > 0 && (
              <div className="table-wrap" style={{ marginTop: 12 }}>
                <table>
                  <thead>
                    <tr><th>Chat ID</th><th>狀態</th><th>次數</th><th>上次異動</th><th>上次執行</th><th>錯誤訊息</th></tr>
                  </thead>
                  <tbody>
                    {(stStates ?? []).map((st) => (
                      <tr key={`${st.account_id}:${st.chat_id}`}>
                        <td className="mono small">{st.chat_id}</td>
                        <td><Badge tone={st.last_status === 'error' ? 'err' : st.last_status === 'ok' ? 'ok' : 'muted'}>{st.last_status || 'pending'}</Badge></td>
                        <td className="mono small">{st.run_count}</td>
                        <td className="mono small">{st.last_edits}</td>
                        <td style={{ whiteSpace: 'nowrap' }}>{st.last_run_at ? fmtTime(st.last_run_at) : '—'}</td>
                        <td className="small muted">{st.last_error || '—'}</td>
                      </tr>
                    ))}
                  </tbody>
                </table>
              </div>
            )}
          </>
        )}
      </div>

      <div className="card" style={{ marginBottom: 14 }}>
        <h3>宣告式工具規則（Tool Rules）</h3>
        <div style={{ marginBottom: 10 }}>
          {(rules ?? []).map((r, idx) => (
            <div key={idx} className="row-actions" style={{ justifyContent: 'space-between', marginBottom: 6 }}>
              <span className="mono small">
                [{r.type}] {r.tool_name}
                {r.max_count_limit ? ` (max=${r.max_count_limit})` : ''}
                {r.children && r.children.length > 0 ? ` -> ${r.children.join(', ')}` : ''}
              </span>
              <button className="btn btn-sm btn-danger" onClick={() => setRules((rules ?? []).filter((_, i) => i !== idx))}>移除</button>
            </div>
          ))}
        </div>
        <div className="form-row">
          <Field label="規則類型">
            <select value={newRuleType} onChange={(e) => setNewRuleType(e.target.value)}>
              <option value="exit_loop">結束本輪（exit_loop）</option>
              <option value="max_count_per_step">單輪上限（max_count_per_step）</option>
              <option value="run_first">必先呼叫（run_first）</option>
              <option value="constrain_child_tools">後續限定（constrain_child_tools）</option>
              <option value="required_before_exit">結束前必呼（required_before_exit）</option>
            </select>
          </Field>
          <Field label="工具名稱">
            <input type="text" value={newRuleTool} onChange={(e) => setNewRuleTool(e.target.value)} placeholder="例如：browser_handoff" />
          </Field>
          {(newRuleType === 'max_count_per_step' || newRuleType === 'constrain_child_tools') && (
            <Field label={newRuleType === 'max_count_per_step' ? '次數上限' : '允許的子工具（逗號分隔）'}>
              <input type="text" value={newRuleExtra} onChange={(e) => setNewRuleExtra(e.target.value)} />
            </Field>
          )}
        </div>
        <div className="row-actions">
          <button className="btn btn-sm" onClick={addRule}>+ 加入規則</button>
          <button className="btn btn-primary btn-sm" disabled={busy} onClick={() => void saveRules()}>儲存工具規則</button>
        </div>
      </div>

      <div className="card">
        <h3>Agent File（.af）備份匯出 / 匯入</h3>
        <p className="small muted">將本帳號的人格、核心記憶區塊、工具規則、Skills、歸檔記憶與知識庫資料夾打包為單一 JSON 檔（不含任何密碼、API Key、Session 或內部備註）。</p>
        <div className="row-actions" style={{ marginBottom: 10 }}>
          <a className="btn btn-sm" href={`/api/letta/agentfile/export?account_id=${encodeURIComponent(String(account.id))}`} download>
            下載 .af 備份檔
          </a>
          <input
            type="file"
            accept=".af,.json"
            onChange={(e) => {
              const f = e.target.files?.[0];
              if (f) void f.text().then((t) => setAfText(t));
            }}
          />
        </div>
        <Field label="貼上或載入 .af JSON 內容以匯入本帳號">
          <textarea rows={4} value={afText} onChange={(e) => setAfText(e.target.value)} placeholder='{"version":"tgbot-af/1.0",...}' />
        </Field>
        <button className="btn btn-primary btn-sm" disabled={busy || !afText.trim()} onClick={() => void importAgentFile()}>匯入 .af</button>
      </div>
    </>
  );
}
