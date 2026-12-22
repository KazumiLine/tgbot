import { useCallback, useEffect, useState } from 'react';
import { api, asArray, errMsg, setUnauthorizedHandler } from './api';
import type { Account } from './types';
import { ErrorBox, Field, Loading } from './ui';
import DashboardPage from './pages/Dashboard';
import JobsPage from './pages/Jobs';
import AccountsPage from './pages/Accounts';
import ModelsPage from './pages/Models';
import { ChatsPage, McpPage, SkillsPage, ToolsPage } from './pages/AccountScoped';
import WalletsPage from './pages/Wallets';
import { PeoplePage } from './pages/People';
import { VaultPage } from './pages/Vault';
import { ApprovalGrantsPage, MemoriesPage, ObservabilityPage, RoutinesPage, SettingsPage } from './pages/Ops';

const NAV = [
  { key: 'dashboard', label: '儀表板', icon: '▦' },
  { key: 'jobs', label: 'Jobs 任務追蹤', icon: '⚡' },
  { key: 'accounts', label: 'TG 帳號', icon: '◎' },
  { key: 'models', label: '模型 Profiles', icon: '⬡' },
  { key: 'skills', label: '人格 / Skills', icon: '✎' },
  { key: 'tools', label: '工具權限', icon: '⚙' },
  { key: 'chats', label: 'Accepted Chats', icon: '✉' },
  { key: 'mcp', label: 'MCP Servers', icon: '⛓' },
  { key: 'wallets', label: '錢包', icon: '◈' },
  { key: 'routines', label: '排程', icon: '◷' },
  { key: 'memories', label: '記憶（TG 審核）', icon: '▤' },
  { key: 'people', label: '人物身分', icon: '◉' },
  { key: 'vault', label: '密碼庫', icon: '⚷' },
  { key: 'grants', label: '授權 Grants', icon: '⚿' },
  { key: 'observability', label: '用量 / Audit / 日誌', icon: '≣' },
  { key: 'settings', label: '設定', icon: '☰' },
] as const;

type PageKey = (typeof NAV)[number]['key'];

function pageFromHash(): PageKey {
  const h = window.location.hash.replace('#/', '').replace('#', '');
  return (NAV.some((n) => n.key === h) ? h : 'dashboard') as PageKey;
}

export default function App() {
  const [authChecked, setAuthChecked] = useState(false);
  const [username, setUsername] = useState<string | null>(null);
  const [page, setPage] = useState<PageKey>(() => pageFromHash());
  const [sidebarOpen, setSidebarOpen] = useState(false);
  const [accounts, setAccounts] = useState<Account[]>([]);
  const [selectedAccountId, setSelectedAccountId] = useState<number | null>(() => {
    const saved = Number(localStorage.getItem('selectedAccountId'));
    return saved > 0 ? saved : null;
  });

  useEffect(() => {
    setUnauthorizedHandler(() => setUsername(null));
  }, []);

  useEffect(() => {
    api
      .get<{ username: string }>('/api/me')
      .then((me) => setUsername(me.username))
      .catch(() => setUsername(null))
      .finally(() => setAuthChecked(true));
  }, []);

  const reloadAccounts = useCallback(async () => {
    try {
      const list = await api.get<Account[]>('/api/accounts').then(asArray);
      setAccounts(list);
      setSelectedAccountId((prev) => {
        if (prev && list.some((a) => a.id === prev)) return prev;
        return list[0]?.id ?? null;
      });
    } catch {
      // 401 已由 unauthorized handler 處理；其他錯誤讓各頁面自行呈現
    }
  }, []);

  useEffect(() => {
    if (username) void reloadAccounts();
  }, [username, reloadAccounts]);

  useEffect(() => {
    if (selectedAccountId) localStorage.setItem('selectedAccountId', String(selectedAccountId));
  }, [selectedAccountId]);

  useEffect(() => {
    const onHash = () => setPage(pageFromHash());
    window.addEventListener('hashchange', onHash);
    return () => window.removeEventListener('hashchange', onHash);
  }, []);

  const go = useCallback((key: string) => {
    window.location.hash = `/${key}`;
    setPage(key as PageKey);
    setSidebarOpen(false);
  }, []);

  const logout = async () => {
    try {
      await api.post('/api/logout');
    } catch {
      // 即使後端失敗也清掉本地狀態
    }
    setUsername(null);
    setAccounts([]);
  };

  if (!authChecked) {
    return (
      <div className="login-wrap">
        <Loading text="載入中…" />
      </div>
    );
  }

  if (!username) {
    return (
      <LoginPage
        onLogin={(name) => {
          setUsername(name);
        }}
      />
    );
  }

  const selectedAccount = accounts.find((a) => a.id === selectedAccountId) ?? null;
  const scoped = { account: selectedAccount, reloadAccounts };

  return (
    <div className="layout">
      {sidebarOpen && <div className="sidebar-backdrop" onClick={() => setSidebarOpen(false)} />}
      <aside className={`sidebar${sidebarOpen ? ' open' : ''}`}>
        <div className="brand">
          <div className="brand-name">Telegram Agent 平台</div>
          <div className="brand-sub">後台設定 · TG 為唯一交互界面</div>
        </div>
        <nav className="nav">
          {NAV.map((n) => (
            <button key={n.key} className={`nav-item${page === n.key ? ' active' : ''}`} onClick={() => go(n.key)}>
              <span className="nav-icon">{n.icon}</span>
              {n.label}
            </button>
          ))}
        </nav>
        <div className="sidebar-foot">操作者：{username}</div>
      </aside>

      <div className="main">
        <header className="topbar">
          <button className="btn btn-ghost hamburger" onClick={() => setSidebarOpen(true)} aria-label="開啟選單">
            ☰
          </button>
          <strong>{NAV.find((n) => n.key === page)?.label}</strong>
          <div className="topbar-spacer" />
          <label className="account-picker">
            <span>目前帳號</span>
            <select
              value={selectedAccountId ?? ''}
              onChange={(e) => setSelectedAccountId(e.target.value ? Number(e.target.value) : null)}
            >
              {accounts.length === 0 && <option value="">（尚無帳號）</option>}
              {accounts.map((a) => (
                <option key={a.id} value={a.id}>
                  {a.name || `帳號 #${a.id}`}
                  {a.status ? ` · ${a.status}` : ''}
                </option>
              ))}
            </select>
          </label>
          <span className="topbar-user muted small">{username}</span>
          <button className="btn btn-sm" onClick={() => void logout()}>
            登出
          </button>
        </header>

        <main className="content">
          {page === 'dashboard' && <DashboardPage go={go} />}
          {page === 'jobs' && <JobsPage />}
          {page === 'accounts' && <AccountsPage accounts={accounts} reloadAccounts={reloadAccounts} />}
          {page === 'models' && <ModelsPage />}
          {page === 'skills' && <SkillsPage {...scoped} />}
          {page === 'tools' && <ToolsPage {...scoped} />}
          {page === 'chats' && <ChatsPage {...scoped} />}
          {page === 'mcp' && <McpPage {...scoped} />}
          {page === 'wallets' && <WalletsPage />}
          {page === 'routines' && <RoutinesPage {...scoped} />}
          {page === 'memories' && <MemoriesPage {...scoped} />}
          {page === 'people' && <PeoplePage {...scoped} />}
          {page === 'vault' && <VaultPage accounts={accounts} />}
          {page === 'grants' && <ApprovalGrantsPage />}
          {page === 'observability' && <ObservabilityPage />}
          {page === 'settings' && <SettingsPage />}
        </main>
      </div>
    </div>
  );
}

function LoginPage({ onLogin }: { onLogin: (username: string) => void }) {
  const [username, setUsername] = useState('');
  const [password, setPassword] = useState('');
  const [error, setError] = useState('');
  const [busy, setBusy] = useState(false);

  const submit = async () => {
    if (!username.trim() || !password) {
      setError('請輸入帳號與密碼。');
      return;
    }
    setBusy(true);
    setError('');
    try {
      await api.post('/api/login', { username: username.trim(), password });
      let name = username.trim();
      try {
        const me = await api.get<{ username: string }>('/api/me');
        if (me.username) name = me.username;
      } catch {
        // login 成功即可，me 失敗不擋
      }
      onLogin(name);
    } catch (e) {
      setError(errMsg(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="login-wrap">
      <form
        className="login-card"
        onSubmit={(e) => {
          e.preventDefault();
          void submit();
        }}
      >
        <h1>Telegram Agent 平台</h1>
        <p className="muted">操作者登入</p>
        <ErrorBox message={error} />
        <Field label="帳號">
          <input type="text" value={username} onChange={(e) => setUsername(e.target.value)} autoComplete="username" autoFocus />
        </Field>
        <Field label="密碼">
          <input type="password" value={password} onChange={(e) => setPassword(e.target.value)} autoComplete="current-password" />
        </Field>
        <button type="submit" className="btn btn-primary btn-block" disabled={busy}>
          {busy ? '登入中…' : '登入'}
        </button>
      </form>
    </div>
  );
}
