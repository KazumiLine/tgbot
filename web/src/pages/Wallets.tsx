import { useState } from 'react';
import { api, asArray, errMsg } from '../api';
import type { AddressBookEntry, Balance, PaymentIntent, Wallet } from '../types';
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
