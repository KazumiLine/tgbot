import { useCallback, useEffect, useLayoutEffect, useState, type ReactNode } from 'react';
import { api, asArray, errMsg, setUnauthorizedHandler } from './api';
import type { Account } from './types';
import { ErrorBox, Field, Loading } from './ui';
import DashboardPage from './pages/Dashboard';
import JobsPage from './pages/Jobs';
import DispatchPage from './pages/Dispatch';
import AccountsPage from './pages/Accounts';
import ModelsPage from './pages/Models';
import { ChatsPage, McpPage, SkillsPage, ToolsPage } from './pages/AccountScoped';
import { ChatDefaultsPage } from './pages/ChatSampling';
import WalletsPage from './pages/Wallets';
import { PeoplePage } from './pages/People';
import { VaultPage } from './pages/Vault';
import { LettaBlocksPage, LettaEditLogPage, LettaFoldersPage, LettaOpsPage } from './pages/Letta';
import { ApprovalGrantsPage, MemoriesPage, ObservabilityPage, RoutinesPage, SettingsPage } from './pages/Ops';

const NAV = [
  { key: 'dashboard', label: '儀表板', icon: '▦' },
  { key: 'jobs', label: 'Jobs 任務追蹤', icon: '⚡' },
  { key: 'dispatch', label: '調度總覽', icon: '⧉' },
  { key: 'accounts', label: 'TG 帳號', icon: '◎' },
  { key: 'models', label: '模型 Profiles', icon: '⬡' },
  { key: 'memory-persona', label: '記憶與人格', icon: '▤' },
  { key: 'mcp-tools', label: 'MCP 與工具權限', icon: '⛓' },
  { key: 'chats', label: '聊天室管理', icon: '✉' },
  { key: 'security', label: '錢包・密碼庫・授權', icon: '◈' },
  { key: 'routines', label: '排程', icon: '◷' },
  { key: 'observability', label: '用量 / Audit / 日誌', icon: '≣' },
  { key: 'settings', label: '設定', icon: '☰' },
] as const;

type PageKey = (typeof NAV)[number]['key'];

const GROUPS = [
  {
    key: 'memory-persona',
    tabs: [
      { key: 'blocks', label: '核心記憶區塊' },
      { key: 'memories', label: '歸檔記憶' },
      { key: 'skills', label: '人格 / Skills' },
      { key: 'folders', label: '知識庫資料夾' },
      { key: 'edit-log', label: '記憶編輯紀錄' },
      { key: 'letta-ops', label: '上下文與設定' },
    ],
  },
  {
    key: 'mcp-tools',
    tabs: [
      { key: 'mcp', label: 'MCP Servers' },
      { key: 'tools', label: '工具權限' },
    ],
  },
  {
    key: 'chats',
    tabs: [
      { key: 'chats', label: 'Accepted Chats' },
      { key: 'people', label: '人物身分' },
      { key: 'defaults', label: '預設值' },
    ],
  },
  {
    key: 'security',
    tabs: [
      { key: 'wallets', label: '錢包' },
      { key: 'vault', label: '密碼庫' },
      { key: 'grants', label: '授權 Grants' },
    ],
  },
] as const;

type TabKey = (typeof GROUPS)[number]['tabs'][number]['key'];

interface Route {
  page: PageKey;
  tab: TabKey | null;
  redirect: string | null;
}

function findGroup(key: string) {
  return GROUPS.find((g) => g.key === key);
}

function resolveRoute(input: string): Route {
  const q = input.indexOf('?');
  const key = q < 0 ? input : input.slice(0, q);
  const params = new URLSearchParams(q < 0 ? '' : input.slice(q + 1));

  for (const g of GROUPS) {
    // The chat group shares its key with its first tab; resolve that route below.
    const legacy = g.tabs.find((item) => item.key === key && item.key !== g.key);
    if (legacy) {
      const rest = q < 0 ? '' : input.slice(q + 1);
      const suffix = rest ? '&' + rest : '';
      return { page: g.key, tab: legacy.key, redirect: '/' + g.key + '?tab=' + legacy.key + suffix };
    }
  }

  const group = findGroup(key);
  if (group) {
    const selected = group.tabs.find((item) => item.key === params.get('tab'));
    const tab = (selected ?? group.tabs[0]).key;
    return { page: group.key, tab, redirect: selected ? null : '/' + group.key + '?tab=' + tab };
  }

  // Preserve existing behavior for ungrouped and unknown pages.
  return { page: (NAV.some((n) => n.key === input) ? input : 'dashboard') as PageKey, tab: null, redirect: null };
}

function routeFromHash(): Route {
  const h = window.location.hash.replace('#/', '').replace('#', '');
  return resolveRoute(h);
}

function syncRoute(): Route {
  const route = routeFromHash();
  if (route.redirect) {
    window.history.replaceState(
      window.history.state,
      '',
      window.location.pathname + window.location.search + '#' + route.redirect,
    );
    return { ...route, redirect: null };
  }
  return route;
}

function SectionPanel({ tab, children }: { tab: TabKey | null; children: ReactNode }) {
  if (!tab) return <>{children}</>;
  return (
    <div id="section-tabpanel" role="tabpanel" aria-labelledby={'section-tab-' + tab} className="section-panel">
      {children}
    </div>
  );
}

export default function App() {
  const [authChecked, setAuthChecked] = useState(false);
  const [username, setUsername] = useState<string | null>(null);
  const [route, setRoute] = useState<Route>(() => routeFromHash());
  const page = route.page;
  const view: PageKey | TabKey = route.tab ?? route.page;
  const group = findGroup(page);

  useLayoutEffect(() => {
    setRoute(syncRoute());
  }, []);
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
    const onHash = () => setRoute(syncRoute());
    window.addEventListener('hashchange', onHash);
    return () => window.removeEventListener('hashchange', onHash);
  }, []);

  const go = useCallback((key: string) => {
    const next = resolveRoute(key);
    const target = next.redirect ?? (next.tab ? '/' + next.page + '?tab=' + next.tab : '/' + key);
    if (window.location.hash !== '#' + target) window.location.hash = target;
    setRoute({ ...next, redirect: null });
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
        <header className={group ? 'topbar topbar-grouped' : 'topbar'}>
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
          {group && (
            <div
              className="tabs section-tabs"
              role="tablist"
              aria-label={NAV.find((n) => n.key === page)?.label}
              onKeyDown={(e) => {
                const index = group.tabs.findIndex((item) => item.key === route.tab);
                let next = -1;
                if (e.key === 'ArrowRight') next = (index + 1) % group.tabs.length;
                else if (e.key === 'ArrowLeft') next = (index - 1 + group.tabs.length) % group.tabs.length;
                else if (e.key === 'Home') next = 0;
                else if (e.key === 'End') next = group.tabs.length - 1;
                if (next < 0) return;
                e.preventDefault();
                const tab = group.tabs[next];
                go(`${group.key}?tab=${tab.key}`);
                document.getElementById(`section-tab-${tab.key}`)?.focus();
              }}
            >
              {group.tabs.map((item) => (
                <button
                  key={item.key}
                  type="button"
                  role="tab"
                  id={`section-tab-${item.key}`}
                  aria-selected={route.tab === item.key}
                  aria-controls="section-tabpanel"
                  tabIndex={route.tab === item.key ? 0 : -1}
                  className={`tab${item.key === route.tab ? ' active' : ''}`}
                  onClick={() => go(`${group.key}?tab=${item.key}`)}
                >
                  {item.label}
                </button>
              ))}
            </div>
          )}
          <SectionPanel tab={route.tab}>
            {view === 'dashboard' && <DashboardPage go={go} />}
            {view === 'jobs' && <JobsPage />}
            {view === 'dispatch' && <DispatchPage />}
            {view === 'accounts' && <AccountsPage accounts={accounts} reloadAccounts={reloadAccounts} />}
            {view === 'models' && <ModelsPage />}
            {view === 'skills' && <SkillsPage {...scoped} />}
            {view === 'tools' && <ToolsPage {...scoped} />}
            {view === 'chats' && <ChatsPage {...scoped} />}
            {view === 'defaults' && <ChatDefaultsPage />}
            {view === 'mcp' && <McpPage {...scoped} />}
            {view === 'wallets' && <WalletsPage />}
            {view === 'routines' && <RoutinesPage {...scoped} />}
            {view === 'blocks' && <LettaBlocksPage {...scoped} />}
            {view === 'memories' && <MemoriesPage {...scoped} />}
            {view === 'folders' && <LettaFoldersPage {...scoped} />}
            {view === 'edit-log' && <LettaEditLogPage {...scoped} />}
            {view === 'letta-ops' && <LettaOpsPage {...scoped} />}
            {view === 'people' && <PeoplePage {...scoped} />}
            {view === 'vault' && <VaultPage accounts={accounts} />}
            {view === 'grants' && <ApprovalGrantsPage />}
            {view === 'observability' && <ObservabilityPage />}
            {view === 'settings' && <SettingsPage />}
          </SectionPanel>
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
