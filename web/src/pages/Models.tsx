import { useState } from 'react';
import { api, asArray, errMsg } from '../api';
import type { ModelProfile } from '../types';
import { Badge, Empty, ErrorBox, Field, Loading, Modal, OkBox, PageHead, Toggle, confirmDelete, useLoad } from '../ui';

const PROVIDERS = [
  { value: 'openai', label: 'OpenAI（或 OpenAI 相容）' },
  { value: 'anthropic', label: 'Anthropic' },
  { value: 'gemini', label: 'Google Gemini' },
  { value: 'ollama', label: 'Ollama（本機）' },
] as const;

export default function ModelsPage() {
  const { data, loading, error, reload } = useLoad(() => api.get<ModelProfile[]>('/api/model-profiles').then(asArray));
  const [editing, setEditing] = useState<ModelProfile | null>(null);
  const [creating, setCreating] = useState(false);
  const [actionError, setActionError] = useState('');
  const [ok, setOk] = useState('');

  const remove = async (p: ModelProfile) => {
    if (!confirmDelete(p.name)) return;
    setActionError('');
    try {
      await api.del(`/api/model-profiles/${p.id}`);
      setOk('Profile 已刪除。');
      await reload();
    } catch (e) {
      setActionError(errMsg(e));
    }
  };

  return (
    <>
      <PageHead
        title="模型 Profiles"
        desc="BYOK：自帶各家 API Key。Key 只寫不回顯，儲存後不會再顯示。"
        actions={
          <button className="btn btn-primary" onClick={() => setCreating(true)}>
            新增 Profile
          </button>
        }
      />
      <ErrorBox message={error || actionError} />
      <OkBox message={ok} />
      {loading && !data ? (
        <Loading />
      ) : !data || data.length === 0 ? (
        <Empty text="尚無模型 Profile。新增後可在帳號設定中指定主模型與工具模型。" />
      ) : (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>名稱</th>
                <th>供應商</th>
                <th>模型</th>
                <th>Base URL</th>
                <th>API Key</th>
                <th>Temperature</th>
                <th>Max Tokens</th>
                <th>思考</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              {data.map((p) => (
                <tr key={p.id}>
                  <td>
                    <strong>{p.name}</strong>
                  </td>
                  <td>
                    <Badge tone="info">{p.provider}</Badge>
                  </td>
                  <td className="mono">{p.model}</td>
                  <td className="mono truncate">{p.base_url || '（預設）'}</td>
                  <td>{p.has_key ? <Badge tone="ok">已設定</Badge> : <Badge tone="warn">未設定</Badge>}</td>
                  <td>{p.temperature}</td>
                  <td>{p.max_tokens || '—'}</td>
                  <td>{p.thinking === undefined || Number(p.thinking) !== 0 ? <Badge tone="ok">開</Badge> : <Badge>關</Badge>}</td>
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
              ))}
            </tbody>
          </table>
        </div>
      )}
      {(creating || editing) && (
        <ProfileForm
          profile={editing}
          onClose={() => {
            setCreating(false);
            setEditing(null);
          }}
          onSaved={async () => {
            setCreating(false);
            setEditing(null);
            setOk('Profile 已儲存。');
            await reload();
          }}
        />
      )}
    </>
  );
}

function ProfileForm({
  profile,
  onClose,
  onSaved,
}: {
  profile: ModelProfile | null;
  onClose: () => void;
  onSaved: () => Promise<void>;
}) {
  const [name, setName] = useState(profile?.name ?? '');
  const [provider, setProvider] = useState<ModelProfile['provider']>(profile?.provider ?? 'openai');
  const [baseUrl, setBaseUrl] = useState(profile?.base_url ?? '');
  const [model, setModel] = useState(profile?.model ?? '');
  const [apiKey, setApiKey] = useState('');
  const [temperature, setTemperature] = useState(String(profile?.temperature ?? 0.7));
  const [maxTokens, setMaxTokens] = useState(String(profile?.max_tokens ?? 4096));
  const [thinking, setThinking] = useState(profile ? !(profile.thinking !== undefined && Number(profile.thinking) === 0) : true);
  const [error, setError] = useState('');
  const [saving, setSaving] = useState(false);

  const save = async () => {
    if (!name.trim() || !model.trim()) {
      setError('名稱與模型為必填。');
      return;
    }
    setSaving(true);
    setError('');
    const body: Record<string, unknown> = {
      name: name.trim(),
      provider,
      base_url: baseUrl.trim(),
      model: model.trim(),
      temperature: Number(temperature) || 0,
      max_tokens: Number(maxTokens) || 0,
      thinking,
    };
    if (apiKey.trim()) body.api_key = apiKey.trim();
    try {
      if (profile) await api.put(`/api/model-profiles/${profile.id}`, body);
      else await api.post('/api/model-profiles', body);
      await onSaved();
    } catch (e) {
      setError(errMsg(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <Modal title={profile ? `編輯 Profile：${profile.name}` : '新增模型 Profile'} onClose={onClose}>
      <ErrorBox message={error} />
      <div className="form-row">
        <Field label="名稱">
          <input type="text" value={name} onChange={(e) => setName(e.target.value)} placeholder="例如：主力 GPT" />
        </Field>
        <Field label="供應商">
          <select value={provider} onChange={(e) => setProvider(e.target.value as ModelProfile['provider'])}>
            {PROVIDERS.map((p) => (
              <option key={p.value} value={p.value}>
                {p.label}
              </option>
            ))}
          </select>
        </Field>
      </div>
      <Field label="模型名稱" hint="例如 gpt-4o、claude-sonnet-4-5、gemini-2.5-flash、llama3.1">
        <input type="text" value={model} onChange={(e) => setModel(e.target.value)} placeholder="模型 ID" />
      </Field>
      <Field label="Base URL（選填）" hint="自訂端點或 OpenAI 相容服務時填寫；留空用供應商預設。Ollama 預設 http://localhost:11434">
        <input type="url" value={baseUrl} onChange={(e) => setBaseUrl(e.target.value)} placeholder="https://api.example.com/v1" />
      </Field>
      <Field
        label="API Key"
        hint={profile?.has_key ? '已設定；留空表示不變更，填入新值將覆蓋。' : '儲存後不回顯。Ollama 本機通常不需填。'}
      >
        <input
          type="password"
          value={apiKey}
          onChange={(e) => setApiKey(e.target.value)}
          placeholder={profile?.has_key ? '••••••••（留空不變更）' : 'sk-…'}
          autoComplete="off"
        />
      </Field>
      <div className="form-row">
        <Field label="Temperature">
          <input type="number" step="0.1" min="0" max="2" value={temperature} onChange={(e) => setTemperature(e.target.value)} />
        </Field>
        <Field label="Max Tokens">
          <input type="number" step="1" min="0" value={maxTokens} onChange={(e) => setMaxTokens(e.target.value)} />
        </Field>
      </div>
      <div className="check-row">
        <Toggle checked={thinking} onChange={setThinking} label="開啟思考（預設）" />
      </div>
      <p className="muted small">開啟時不送 reasoning_effort，由模型自己決定是否思考。關閉時，使用這個 Profile 的 OpenAI 相容請求會加上 "reasoning_effort": "none"。</p>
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
