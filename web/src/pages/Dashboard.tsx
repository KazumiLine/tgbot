import { api, asArray } from '../api';
import type { Dashboard as DashboardData } from '../types';
import { Badge, Empty, ErrorBox, Loading, PageHead, fmtNum, fmtPct, fmtTime, statusTone, useLoad } from '../ui';

export default function DashboardPage({ go }: { go: (page: string) => void }) {
  const { data, loading, error, reload } = useLoad(() => api.get<DashboardData>('/api/dashboard'));
  return (
    <>
      <PageHead
        title="儀表板"
        desc="平台目前狀態總覽"
        actions={
          <button className="btn" onClick={() => void reload()}>
            重新整理
          </button>
        }
      />
      <ErrorBox message={error} />
      {loading && !data ? (
        <Loading />
      ) : data ? (
        <>
          <div className="grid-stats">
            <div className="stat">
              <div className="stat-label">TG 帳號</div>
              <div className="stat-value">{fmtNum(data.counts?.accounts)}</div>
            </div>
            <div className="stat">
              <div className="stat-label">排程任務</div>
              <div className="stat-value">{fmtNum(data.counts?.routines)}</div>
            </div>
            <div className="stat">
              <div className="stat-label">錢包</div>
              <div className="stat-value">{fmtNum(data.counts?.wallets)}</div>
            </div>
            <div className="stat">
              <div className="stat-label">待確認付款</div>
              <div className="stat-value">{fmtNum(data.counts?.pending_payments)}</div>
              {(data.counts?.pending_payments ?? 0) > 0 && (
                <button className="btn btn-sm" style={{ marginTop: 6 }} onClick={() => go('wallets')}>
                  前往處理
                </button>
              )}
            </div>
            <div className="stat">
              <div className="stat-label">待審核記憶</div>
              <div className="stat-value">{fmtNum(data.counts?.pending_memories)}</div>
              {(data.counts?.pending_memories ?? 0) > 0 && (
                <button className="btn btn-sm" style={{ marginTop: 6 }} onClick={() => go('memories')}>
                  前往查看（TG 審核）
                </button>
              )}
            </div>
          </div>

          <div className="card">
            <h3>今日模型用量</h3>
            <div className="grid-stats" style={{ marginBottom: 0 }}>
              <div className="stat">
                <div className="stat-label">呼叫次數</div>
                <div className="stat-value">{fmtNum(data.usage_today?.calls)}</div>
              </div>
              <div className="stat">
                <div className="stat-label">Prompt tokens</div>
                <div className="stat-value">{fmtNum(data.usage_today?.prompt_tokens)}</div>
              </div>
              <div className="stat">
                <div className="stat-label">Completion tokens</div>
                <div className="stat-value">{fmtNum(data.usage_today?.completion_tokens)}</div>
              </div>
              <div className="stat">
                <div className="stat-label">Cached tokens</div>
                <div className="stat-value">{fmtNum(data.usage_today?.cached_tokens)}</div>
              </div>
              <div className="stat">
                <div className="stat-label">Cache 命中率</div>
                <div className="stat-value">{fmtPct(data.usage_today?.cache_hit_rate)}</div>
              </div>
            </div>
          </div>

          <h3 style={{ marginTop: 22 }}>帳號狀態</h3>
          {asArray(data.accounts).length === 0 ? (
            <Empty text="尚無 TG 帳號，請到「帳號」頁新增並登入。" />
          ) : (
            <div className="table-wrap">
              <table>
                <thead>
                  <tr>
                    <th>名稱</th>
                    <th>TG User ID</th>
                    <th>狀態</th>
                    <th>啟用</th>
                  </tr>
                </thead>
                <tbody>
                  {asArray(data.accounts).map((a) => (
                    <tr key={a.id}>
                      <td>{a.name || `帳號 #${a.id}`}</td>
                      <td className="mono">{a.tg_user_id || '—'}</td>
                      <td>
                        <Badge tone={statusTone(a.status)}>{a.status || '未知'}</Badge>
                      </td>
                      <td>{a.enabled ? <Badge tone="ok">啟用</Badge> : <Badge>停用</Badge>}</td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}

          <h3 style={{ marginTop: 22 }}>最近工具呼叫（Audit）</h3>
          {asArray(data.recent_audit).length === 0 ? (
            <Empty text="尚無工具呼叫紀錄。" />
          ) : (
            <div className="table-wrap">
              <table>
                <thead>
                  <tr>
                    <th>時間</th>
                    <th>發起者</th>
                    <th>工具</th>
                    <th>結果</th>
                  </tr>
                </thead>
                <tbody>
                  {asArray(data.recent_audit).map((r) => (
                    <tr key={r.id}>
                      <td style={{ whiteSpace: 'nowrap' }}>{fmtTime(r.created_at)}</td>
                      <td>{r.initiator || '—'}</td>
                      <td className="mono">{r.tool}</td>
                      <td>
                        {r.error ? (
                          <span style={{ color: 'var(--err)' }} className="truncate">
                            {r.error}
                          </span>
                        ) : (
                          <span className="truncate">{r.result || '成功'}</span>
                        )}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
        </>
      ) : null}
    </>
  );
}
