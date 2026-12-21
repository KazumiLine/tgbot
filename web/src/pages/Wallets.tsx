import { useState } from 'react';
import { api, asArray, errMsg } from '../api';
import type { AddressBookEntry, Balance, PaymentIntent, WCPaymentRequest, Wallet } from '../types';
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
  statusTone,
  useLoad,
} from '../ui';

export default function WalletsPage() {
  const wallets = useLoad(() => api.get<Wallet[]>('/api/wallets').then(asArray));
  const addressBook = useLoad(() => api.get<AddressBookEntry[]>('/api/address-book').then(asArray));
  const intents = useLoad(() => api.get<PaymentIntent[]>('/api/payment-intents').then(asArray));
  const wcPayments = useLoad(() => api.get<WCPaymentRequest[]>('/api/wc-payments').then(asArray));
  const [creatingWC, setCreatingWC] = useState(false);
  const [activeWC, setActiveWC] = useState<WCPaymentRequest | null>(null);
  const [editing, setEditing] = useState<Wallet | null>(null);
  const [creating, setCreating] = useState(false);
  const [editingAddr, setEditingAddr] = useState<AddressBookEntry | null>(null);
  const [creatingAddr, setCreatingAddr] = useState(false);
  const [actionError, setActionError] = useState('');
  const [ok, setOk] = useState('');
  const [balances, setBalances] = useState<Record<number, Balance[] | 'loading' | string>>({});

  const loadBalances = async (w: Wallet) => {
    setBalances((prev) => ({ ...prev, [w.id]: 'loading' }));
    try {
      const b = await api.get<Balance[]>(`/api/wallets/${w.id}/balances`).then(asArray);
      setBalances((prev) => ({ ...prev, [w.id]: b }));
    } catch (e) {
      setBalances((prev) => ({ ...prev, [w.id]: errMsg(e) }));
    }
  };

  const removeWallet = async (w: Wallet) => {
    if (!confirmDelete(w.label)) return;
    setActionError('');
    try {
      await api.del(`/api/wallets/${w.id}`);
      setOk('錢包已刪除。');
      await wallets.reload();
    } catch (e) {
      setActionError(errMsg(e));
    }
  };

  const removeAddr = async (a: AddressBookEntry) => {
    if (!confirmDelete(a.label)) return;
    setActionError('');
    try {
      await api.del(`/api/address-book/${a.id}`);
      setOk('地址已刪除。');
      await addressBook.reload();
    } catch (e) {
      setActionError(errMsg(e));
    }
  };

  return (
    <>
      <PageHead
        title="錢包"
        desc="TRON / ETH 錢包、地址簿與付款紀錄。轉帳一律需操作者在 TG 私訊確認。"
        actions={
          <button className="btn btn-primary" onClick={() => setCreating(true)}>
            新增錢包
          </button>
        }
      />
      <ErrorBox message={wallets.error || actionError} />
      <OkBox message={ok} />

      {wallets.loading && !wallets.data ? (
        <Loading />
      ) : !wallets.data || wallets.data.length === 0 ? (
        <Empty text="尚無錢包。新增時可匯入私鑰（只寫不回顯，由後端加密保存）。" />
      ) : (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>標籤</th>
                <th>鏈</th>
                <th>地址</th>
                <th>單筆上限</th>
                <th>每日上限</th>
                <th>餘額</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              {wallets.data.map((w) => {
                const b = balances[w.id];
                return (
                  <tr key={w.id}>
                    <td>
                      <strong>{w.label}</strong>
                    </td>
                    <td>
                      <Badge tone="info">{w.chain.toUpperCase()}</Badge>
                    </td>
                    <td className="mono truncate">{w.address || '—'}</td>
                    <td>{w.limit_single || '—'}</td>
                    <td>{w.limit_daily || '—'}</td>
                    <td>
                      {b === undefined ? (
                        <button className="btn btn-sm" onClick={() => void loadBalances(w)}>
                          查詢餘額
                        </button>
                      ) : b === 'loading' ? (
                        <span className="muted">查詢中…</span>
                      ) : typeof b === 'string' ? (
                        <span style={{ color: 'var(--err)' }} className="small">
                          {b}
                        </span>
                      ) : b.length === 0 ? (
                        <span className="muted">無餘額資料</span>
                      ) : (
                        <div>
                          {b.map((x) => (
                            <div key={x.asset} className="mono">
                              {x.asset}: {x.amount}
                            </div>
                          ))}
                          <button className="btn btn-sm btn-ghost" onClick={() => void loadBalances(w)}>
                            重新查詢
                          </button>
                        </div>
                      )}
                    </td>
                    <td>
                      <div className="row-actions">
                        <button className="btn btn-sm" onClick={() => setEditing(w)}>
                          編輯
                        </button>
                        <button className="btn btn-sm btn-danger" onClick={() => void removeWallet(w)}>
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

      <div className="page-head" style={{ marginTop: 10 }}>
        <h2>地址簿</h2>
        <button className="btn btn-primary" onClick={() => setCreatingAddr(true)}>
          新增地址
        </button>
      </div>
      <ErrorBox message={addressBook.error} />
      {addressBook.loading && !addressBook.data ? (
        <Loading />
      ) : !addressBook.data || addressBook.data.length === 0 ? (
        <Empty text="地址簿是空的。常用收款地址先存好，轉帳時指名即可，減少貼錯地址風險。" />
      ) : (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>標籤</th>
                <th>鏈</th>
                <th>地址</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              {addressBook.data.map((a) => (
                <tr key={a.id}>
                  <td>
                    <strong>{a.label}</strong>
                  </td>
                  <td>
                    <Badge tone="info">{(a.chain || '').toUpperCase()}</Badge>
                  </td>
                  <td className="mono">{a.address}</td>
                  <td>
                    <div className="row-actions">
                      <button className="btn btn-sm" onClick={() => setEditingAddr(a)}>
                        編輯
                      </button>
                      <button className="btn btn-sm btn-danger" onClick={() => void removeAddr(a)}>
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

      <div className="page-head" style={{ marginTop: 10 }}>
        <h2>付款紀錄（Payment Intents）</h2>
        <button className="btn" onClick={() => void intents.reload()}>
          重新整理
        </button>
      </div>
      <ErrorBox message={intents.error} />
      {intents.loading && !intents.data ? (
        <Loading />
      ) : !intents.data || intents.data.length === 0 ? (
        <Empty text="尚無付款紀錄。" />
      ) : (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>時間</th>
                <th>錢包</th>
                <th>資產</th>
                <th>金額</th>
                <th>收款地址</th>
                <th>狀態</th>
                <th>Tx Hash</th>
              </tr>
            </thead>
            <tbody>
              {intents.data.map((p) => (
                <tr key={p.id}>
                  <td style={{ whiteSpace: 'nowrap' }}>{fmtTime(p.created_at)}</td>
                  <td>
                    {p.wallet_label}
                    <div className="muted small">{(p.chain || '').toUpperCase()}</div>
                  </td>
                  <td>{p.asset}</td>
                  <td className="mono">{p.amount}</td>
                  <td className="mono truncate">{p.to_address}</td>
                  <td>
                    <Badge tone={statusTone(p.status)}>{p.status}</Badge>
                  </td>
                  <td className="mono truncate">{p.tx_hash || '—'}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}

      <div className="page-head" style={{ marginTop: 18 }}>
        <h2>WalletConnect 付款請求（免本機熱私鑰）</h2>
        <div className="toolbar" style={{ margin: 0 }}>
          <button className="btn" onClick={() => void wcPayments.reload()}>
            重新整理
          </button>
          <button className="btn btn-primary" onClick={() => setCreatingWC(true)}>
            + 發起 WalletConnect 付款
          </button>
        </div>
      </div>
      <ErrorBox message={wcPayments.error} />
      {wcPayments.loading && !wcPayments.data ? (
        <Loading />
      ) : !wcPayments.data || wcPayments.data.length === 0 ? (
        <Empty text="尚無 WalletConnect 付款請求。可直接在 Telegram 請 Bot 發起，或按上方按鈕建立。" />
      ) : (
        <div className="table-wrap">
          <table>
            <thead>
              <tr>
                <th>時間</th>
                <th>鏈 / 代幣</th>
                <th>金額</th>
                <th>收款地址</th>
                <th>狀態</th>
                <th>Tx Hash</th>
                <th>操作</th>
              </tr>
            </thead>
            <tbody>
              {wcPayments.data.map((r) => (
                <tr key={r.id}>
                  <td style={{ whiteSpace: 'nowrap' }}>{fmtTime(r.created_at)}</td>
                  <td>
                    <strong>{r.token}</strong>
                    <div className="muted small">{r.chain.toUpperCase()}</div>
                  </td>
                  <td className="mono">{r.amount}</td>
                  <td className="mono truncate">
                    {r.to_address}
                    {r.memo && <div className="muted small">{r.memo}</div>}
                  </td>
                  <td>
                    <Badge tone={statusTone(r.status)}>{r.status}</Badge>
                    {r.error && <div className="small" style={{ color: 'var(--err)' }}>{r.error}</div>}
                  </td>
                  <td className="mono truncate">
                    {r.tx_hash ? (
                      r.explorer_url ? (
                        <a href={r.explorer_url} target="_blank" rel="noreferrer">{r.tx_hash.slice(0, 14)}…</a>
                      ) : r.tx_hash
                    ) : '—'}
                  </td>
                  <td>
                    <div className="toolbar" style={{ margin: 0 }}>
                      <button className="btn btn-sm" onClick={() => setActiveWC(r)}>
                        QR / 連結
                      </button>
                      {(r.status === 'pending' || r.status === 'connected') && (
                        <button
                          className="btn btn-sm btn-danger"
                          onClick={async () => {
                            try {
                              await api.post(`/api/wc-payments/${r.id}/cancel`, {});
                              await wcPayments.reload();
                            } catch (e) {
                              setActionError(errMsg(e));
                            }
                          }}
                        >
                          取消
                        </button>
                      )}
                    </div>
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}

      {creatingWC && (
        <WCPaymentForm
          onClose={() => setCreatingWC(false)}
          onCreated={async (req) => {
            setCreatingWC(false);
            setActiveWC(req);
            setOk('已建立 WalletConnect 付款請求，請掃描 QR Code 或點連結授權。');
            await wcPayments.reload();
          }}
        />
      )}
      {activeWC && (
        <WCPaymentModal
          req={activeWC}
          onClose={() => setActiveWC(null)}
          onRefresh={async () => {
            const fresh = await api.get<WCPaymentRequest>(`/api/wc-payments/${activeWC.id}`);
            setActiveWC(fresh);
            await wcPayments.reload();
          }}
        />
      )}

      {(creating || editing) && (
        <WalletForm
          wallet={editing}
          onClose={() => {
            setCreating(false);
            setEditing(null);
          }}
          onSaved={async () => {
            setCreating(false);
            setEditing(null);
            setOk('錢包已儲存。');
            await wallets.reload();
          }}
        />
      )}
      {(creatingAddr || editingAddr) && (
        <AddressForm
          entry={editingAddr}
          onClose={() => {
            setCreatingAddr(false);
            setEditingAddr(null);
          }}
          onSaved={async () => {
            setCreatingAddr(false);
            setEditingAddr(null);
            setOk('地址已儲存。');
            await addressBook.reload();
          }}
        />
      )}
    </>
  );
}

function WalletForm({
  wallet,
  onClose,
  onSaved,
}: {
  wallet: Wallet | null;
  onClose: () => void;
  onSaved: () => Promise<void>;
}) {
  const [label, setLabel] = useState(wallet?.label ?? '');
  const [chain, setChain] = useState<Wallet['chain']>(wallet?.chain ?? 'tron');
  const [address, setAddress] = useState(wallet?.address ?? '');
  const [privateKey, setPrivateKey] = useState('');
  const [limitSingle, setLimitSingle] = useState(wallet ? String(wallet.limit_single ?? '') : '');
  const [limitDaily, setLimitDaily] = useState(wallet ? String(wallet.limit_daily ?? '') : '');
  const [error, setError] = useState('');
  const [saving, setSaving] = useState(false);

  const save = async () => {
    if (!label.trim()) {
      setError('請輸入錢包標籤。');
      return;
    }
    setSaving(true);
    setError('');
    const body: Record<string, unknown> = {
      label: label.trim(),
      chain,
      address: address.trim(),
      limit_single: limitSingle.trim() ? Number(limitSingle) : 0,
      limit_daily: limitDaily.trim() ? Number(limitDaily) : 0,
    };
    if (privateKey.trim()) body.private_key = privateKey.trim();
    try {
      if (wallet) await api.put(`/api/wallets/${wallet.id}`, body);
      else await api.post('/api/wallets', body);
      await onSaved();
    } catch (e) {
      setError(errMsg(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <Modal title={wallet ? `編輯錢包：${wallet.label}` : '新增錢包'} onClose={onClose}>
      <ErrorBox message={error} />
      <div className="form-row">
        <Field label="標籤">
          <input type="text" value={label} onChange={(e) => setLabel(e.target.value)} placeholder="例如：營運錢包" />
        </Field>
        <Field label="鏈">
          <select value={chain} onChange={(e) => setChain(e.target.value as Wallet['chain'])}>
            <option value="tron">TRON（TRX / USDT-TRC20）</option>
            <option value="eth">Ethereum（ETH / ERC20）</option>
          </select>
        </Field>
      </div>
      <Field label="地址" hint="匯入私鑰時可留空，由後端推導地址。">
        <input type="text" value={address} onChange={(e) => setAddress(e.target.value)} placeholder={chain === 'tron' ? 'T…' : '0x…'} />
      </Field>
      <Field
        label="私鑰（選填，只寫不回顯）"
        hint={wallet ? '留空表示不變更。私鑰由後端加密保存，signer 隔離簽名。' : '不填則為觀察錢包（只能查餘額，不能轉帳）。'}
      >
        <input type="password" value={privateKey} onChange={(e) => setPrivateKey(e.target.value)} autoComplete="off" placeholder="••••••••" />
      </Field>
      <div className="form-row">
        <Field label="單筆上限" hint="以主要資產計；0 或留空表示不設限（仍需操作者確認）。">
          <input type="number" step="any" min="0" value={limitSingle} onChange={(e) => setLimitSingle(e.target.value)} />
        </Field>
        <Field label="每日上限">
          <input type="number" step="any" min="0" value={limitDaily} onChange={(e) => setLimitDaily(e.target.value)} />
        </Field>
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

function AddressForm({
  entry,
  onClose,
  onSaved,
}: {
  entry: AddressBookEntry | null;
  onClose: () => void;
  onSaved: () => Promise<void>;
}) {
  const [label, setLabel] = useState(entry?.label ?? '');
  const [chain, setChain] = useState(entry?.chain ?? 'tron');
  const [address, setAddress] = useState(entry?.address ?? '');
  const [error, setError] = useState('');
  const [saving, setSaving] = useState(false);

  const save = async () => {
    if (!label.trim() || !address.trim()) {
      setError('標籤與地址為必填。');
      return;
    }
    setSaving(true);
    setError('');
    const body = { label: label.trim(), chain, address: address.trim() };
    try {
      if (entry) await api.put(`/api/address-book/${entry.id}`, body);
      else await api.post('/api/address-book', body);
      await onSaved();
    } catch (e) {
      setError(errMsg(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <Modal title={entry ? `編輯地址：${entry.label}` : '新增地址'} onClose={onClose}>
      <ErrorBox message={error} />
      <div className="form-row">
        <Field label="標籤">
          <input type="text" value={label} onChange={(e) => setLabel(e.target.value)} placeholder="例如：供應商 A" />
        </Field>
        <Field label="鏈">
          <select value={chain} onChange={(e) => setChain(e.target.value)}>
            <option value="tron">TRON</option>
            <option value="eth">Ethereum</option>
          </select>
        </Field>
      </div>
      <Field label="地址">
        <input type="text" value={address} onChange={(e) => setAddress(e.target.value)} placeholder={chain === 'tron' ? 'T…' : '0x…'} />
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


function WCPaymentForm({
  onClose,
  onCreated,
}: {
  onClose: () => void;
  onCreated: (req: WCPaymentRequest) => Promise<void>;
}) {
  const [chain, setChain] = useState('eth');
  const [token, setToken] = useState('USDT');
  const [toAddress, setToAddress] = useState('');
  const [amount, setAmount] = useState('');
  const [memo, setMemo] = useState('');
  const [error, setError] = useState('');
  const [saving, setSaving] = useState(false);

  const submit = async () => {
    if (!toAddress.trim() || !amount.trim()) {
      setError('請填寫收款地址與金額。');
      return;
    }
    setSaving(true);
    setError('');
    try {
      const req = await api.post<WCPaymentRequest>('/api/wc-payments', {
        chain,
        token: token.trim().toUpperCase(),
        to_address: toAddress.trim(),
        amount: amount.trim(),
        memo: memo.trim(),
      });
      await onCreated(req);
    } catch (e) {
      setError(errMsg(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <Modal title="發起 WalletConnect 付款請求" onClose={onClose}>
      <ErrorBox message={error} />
      <div className="form-row">
        <Field label="區塊鏈">
          <select value={chain} onChange={(e) => setChain(e.target.value)}>
            <option value="eth">Ethereum (eip155:1)</option>
            <option value="bsc">BSC (eip155:56)</option>
            <option value="polygon">Polygon (eip155:137)</option>
            <option value="arbitrum">Arbitrum (eip155:42161)</option>
            <option value="base">Base (eip155:8453)</option>
            <option value="optimism">Optimism (eip155:10)</option>
            <option value="tron">TRON (TRC-20 / TRX)</option>
            <option value="sepolia">Sepolia Testnet</option>
          </select>
        </Field>
        <Field label="代幣">
          <input type="text" value={token} onChange={(e) => setToken(e.target.value)} placeholder="USDT / USDC / ETH / BNB / TRX" />
        </Field>
      </div>
      <Field label="收款地址">
        <input type="text" value={toAddress} onChange={(e) => setToAddress(e.target.value)} placeholder={chain === 'tron' ? 'T…' : '0x…'} />
      </Field>
      <div className="form-row">
        <Field label="金額">
          <input type="text" value={amount} onChange={(e) => setAmount(e.target.value)} placeholder="例如：10.5" />
        </Field>
        <Field label="備註（選填）">
          <input type="text" value={memo} onChange={(e) => setMemo(e.target.value)} placeholder="用途說明" />
        </Field>
      </div>
      <div className="modal-foot">
        <button className="btn" onClick={onClose}>取消</button>
        <button className="btn btn-primary" disabled={saving} onClick={() => void submit()}>
          {saving ? '建立中…' : '產生 WalletConnect QR'}
        </button>
      </div>
    </Modal>
  );
}

function WCPaymentModal({
  req,
  onClose,
  onRefresh,
}: {
  req: WCPaymentRequest;
  onClose: () => void;
  onRefresh: () => Promise<void>;
}) {
  return (
    <Modal title={`WalletConnect 付款請求 #${req.id}`} onClose={onClose}>
      <div style={{ display: 'grid', gap: 12 }}>
        <div className="toolbar" style={{ margin: 0 }}>
          <Badge tone={statusTone(req.status)}>{req.status}</Badge>
          <strong>{req.amount} {req.token}</strong>
          <span className="muted">({req.chain.toUpperCase()})</span>
          <span className="grow" />
          <button className="btn btn-sm" onClick={() => void onRefresh()}>更新狀態</button>
        </div>
        <div className="small">
          <div>收款地址：<span className="mono">{req.to_address}</span></div>
          {req.wallet_address && <div>已連線錢包：<span className="mono">{req.wallet_address}</span></div>}
          {req.tx_hash && (
            <div>
              Tx Hash：{' '}
              {req.explorer_url ? (
                <a className="mono" href={req.explorer_url} target="_blank" rel="noreferrer">{req.tx_hash}</a>
              ) : (
                <span className="mono">{req.tx_hash}</span>
              )}
            </div>
          )}
          {req.error && <div style={{ color: 'var(--err)' }}>訊息：{req.error}</div>}
        </div>
        {(req.status === 'pending' || req.status === 'connected') && (
          <>
            <div style={{ textAlign: 'center' }}>
              <img
                src={`/api/wc-payments/${req.id}/qr`}
                alt="WalletConnect QR"
                style={{ width: 220, height: 220, background: '#fff', padding: 8, borderRadius: 8 }}
              />
            </div>
            {req.deep_links && (
              <div className="toolbar" style={{ justifyContent: 'center', flexWrap: 'wrap' }}>
                <a className="btn btn-sm" href={req.deep_links.metamask} target="_blank" rel="noreferrer">MetaMask</a>
                <a className="btn btn-sm" href={req.deep_links.trust} target="_blank" rel="noreferrer">Trust Wallet</a>
                <a className="btn btn-sm" href={req.deep_links.okx} target="_blank" rel="noreferrer">OKX</a>
                <a className="btn btn-sm" href={req.deep_links.tokenpocket} target="_blank" rel="noreferrer">TokenPocket</a>
              </div>
            )}
            <Field label="WalletConnect URI">
              <input type="text" readOnly value={req.wc_uri} onFocus={(e) => e.currentTarget.select()} />
            </Field>
          </>
        )}
      </div>
      <div className="modal-foot">
        <button className="btn" onClick={onClose}>關閉</button>
      </div>
    </Modal>
  );
}
