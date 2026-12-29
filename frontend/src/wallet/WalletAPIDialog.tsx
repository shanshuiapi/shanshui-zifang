import { useEffect, useState } from 'react'
import { Modal } from '../components/Modal'
import { useNotice } from '../components/Toast'
import { errorText, type APISettings, type Request, type WalletView } from './useWallet'

function httpsOrigin(value?: string) {
  if (!value || !/^https:\/\/[^/@]+(\/|$)/i.test(value) || /[\s\\?#]/.test(value) || value.length > 2048) return
  try {
    return new URL(value).origin
  } catch { return }
}

const retryReasons = { daily: '每日额度已用尽', limit: '限流', unavailable: '暂时不可用' }
const requestNames = { payment: '转账', interactive: '手动查询', monitor: '入账监控', archive: '历史回补' }

function RequestCounts({ usage }: { usage: APISettings['Usage'] }) {
  if (!usage?.length) return null
  const total = usage.reduce((sum, item) => sum + item.Requests, 0)
  return <details className="wallet-api-counts">
    <summary>本次连接共请求 {total} 次</summary>
    <table aria-label="本次连接的节点请求统计">
      <thead><tr><th>用途</th><th>请求次数</th><th>HTTP 429</th><th>HTTP 403</th></tr></thead>
      <tbody>{usage.map(row => <tr key={row.Kind}>
        <th scope="row">{requestNames[row.Kind]}</th><td>{row.Requests}</td><td>{row.HTTP429}</td><td>{row.HTTP403}</td>
      </tr>)}</tbody>
    </table>
  </details>
}

function useRetryNotice(api: APISettings) {
  const { RetryAt: rpc = 0, IndexRetryAt: indexer = 0 } = api
  const [elapsed, setElapsed] = useState(0)
  const now = Math.max(Date.now(), elapsed)
  const next = Math.min(...[rpc, indexer].filter(at => at > now))
  useEffect(() => {
    if (!Number.isFinite(next)) return
    const timer = window.setTimeout(() => setElapsed(next), Math.max(0, next - Date.now()))
    return () => window.clearTimeout(timer)
  }, [next])
  const rpcReason = retryReasons[api.RetryReason || 'limit']
  const indexReason = retryReasons[api.IndexRetryReason || 'limit']
  const message = (name: string, at: number, reason: string) => at > now
    ? `${name}${reason}，预计 ${new Date(at).toLocaleString('zh-CN', { hour12: false })} 后重试。` : ''
  const notice = rpc === indexer && rpcReason === indexReason
    ? message('主节点和交易索引', rpc, rpcReason)
    : message('主节点', rpc, rpcReason) + message('交易索引', indexer, indexReason)
  const active = rpc > now && api.Choices.find(p => p.ID === api.Active && p.ID !== api.Selected)
  return active ? `${notice}当前使用 ${active.Name}。` : notice
}

export function WalletAPIDialog({ wallet, request, onSaved, onClose }: {
  wallet: WalletView; request: Request; onSaved: (v: WalletView) => void; onClose: () => void
}) {
  const api = wallet.API!
  const [id, setID] = useState(api.Selected)
  const [fallback, setFallback] = useState(api.Fallback || '')
  const [rpc, setRPC] = useState('')
  const [indexer, setIndexer] = useState('')
  const [key, setKey] = useState('')
  const [clearKey, setClearKey] = useState(false)
  const [busy, setBusy] = useState(false)
  const notify = useNotice()
  const choice = api.Choices.find((p) => p.ID === id)!
  const alternatives = api.Choices.filter(p => p.ID !== id && choice.Fallbacks?.includes(p.ID))
  const backup = alternatives.find(p => p.ID === fallback)
  const notice = useRetryNotice(api)
  const custom = id === 'custom'
  const customTron = custom && wallet.Network === 'tron'
  const savedRPC = custom && id === api.Selected && httpsOrigin(api.RPC)
  const savedIndexer = customTron && id === api.Selected && httpsOrigin(api.IndexerURL)
  const invalidAddress = custom && [rpc, indexer].some(value => value.trim() && !httpsOrigin(value.trim()))
  const savedKey = api.HasKey && !!choice.KeyService && choice.KeyService === api.Choices.find((p) => p.ID === api.Selected)?.KeyService
  const connected = wallet.RouteState === 'ready'
  const chain = wallet.Catalog.find((n) => n.ID === wallet.Network)
  const disabled = busy || !connected || invalidAddress || (custom && !rpc.trim() && !savedRPC) ||
    (choice.RequireKey && !key.trim() && (!savedKey || clearKey))
  function selectProvider(provider: string) {
    setID(provider)
    setFallback('')
    setRPC('')
    setIndexer('')
    setKey('')
    setClearKey(false)
  }
  async function save() {
    if (disabled) return
    setBusy(true)
    try {
      const view = await request<WalletView>('set-api', {
        ID: wallet.Open.ID, Network: wallet.Network, Provider: id, APIKey: key.trim(), ClearKey: clearKey,
        Fallback: backup?.ID || '', RPC: custom ? rpc.trim() : '', IndexerURL: customTron ? indexer.trim() : '',
      })
      setKey('')
      setRPC('')
      setIndexer('')
      onSaved(view)
      notify('API 节点已验证并保存', 'success')
    } catch (err) { notify(errorText(err), 'error') }
    finally { setBusy(false) }
  }
  return <Modal title="API 节点" width={448} subtitle={chain?.Name} onClose={() => { if (!busy) onClose() }} dismissible={!busy} closeDisabled={busy}
    footer={<><button type="button" className="btn btn-secondary" disabled={busy} onClick={onClose}>取消</button>
      <button form="wallet-api-settings" className="btn btn-primary" disabled={disabled}>{busy ? '正在验证…' : '验证并保存'}</button></>}>
    <form id="wallet-api-settings" className="wallet-form" autoComplete="off" onSubmit={(e) => { e.preventDefault(); void save() }}>
      <label>主节点<select autoFocus name="provider" value={id} disabled={busy} onChange={e => selectProvider(e.target.value)}>
        {api.Choices.map((p) => <option key={p.ID} value={p.ID}>{p.Name}</option>)}
      </select></label>
      {id === api.Selected && notice && <p className="wallet-notice desktop-muted" role="status">{notice}</p>}
      {custom ? <>
        <label>{customTron ? 'TRON RPC 根地址（HTTPS）' : 'RPC 地址（HTTPS）'}
          <input name="rpc" type="password" spellCheck={false} autoComplete="off" readOnly={busy} value={rpc} onChange={e => setRPC(e.target.value)}
            placeholder={savedRPC ? `${savedRPC} · 留空保留` : 'https://rpc.example.com'} />
        </label>
        {customTron ? <>
          <label>交易索引根地址（HTTPS，可选）
            <input name="indexer" type="password" spellCheck={false} autoComplete="off" readOnly={busy} value={indexer} onChange={e => setIndexer(e.target.value)}
              placeholder={savedIndexer ? `${savedIndexer} · 留空沿用原设置` : '留空使用 RPC 根地址'} />
          </label>
          <p className="wallet-notice desktop-muted">RPC 需支持 /wallet、/walletsolidity 和 /jsonrpc，索引需兼容 TronGrid。地址加密保存，复查时仅显示域名。
            {savedIndexer && '共用地址的索引随 RPC 更新，独立索引保留原地址。'}
          </p>
        </> : <p className="wallet-notice desktop-muted">填写服务商提供的完整 RPC 地址，可包含密钥路径。地址加密保存，复查时仅显示域名和端口。交易索引沿用 {choice.Indexer}。</p>}
        {invalidAddress && <p role="alert" className="wizard-error">请填写 HTTPS 地址，可包含路径，请移除账号、密码、查询参数和片段。</p>}
      </> : <div className="desktop-muted selectable-text">{choice.URL}<br/>交易记录　{choice.Indexer}</div>}
      {alternatives.length > 0 && <label>备用节点（自动切换）
        <select name="fallback" disabled={busy} value={backup?.ID || ''} onChange={e => setFallback(e.target.value)}>
          <option value="">关闭</option>
          {alternatives.map(p => <option key={p.ID} value={p.ID}>{p.Name}</option>)}
        </select>
      </label>}
      {backup && <p className="wallet-notice desktop-muted">主节点受限或不可用时，{backup.Name} 可处理此钱包的查询和新交易。已签交易仅支持手动重播。交易记录仍由 {choice.Indexer} 提供。</p>}
      {choice.KeyService && <label>{choice.KeyService} API Key{!choice.RequireKey && '（可选）'}
        <input type="password" spellCheck={false} autoComplete="off" readOnly={busy || clearKey} value={key} onChange={(e) => setKey(e.target.value)}
          placeholder={savedKey && !clearKey ? '已保存，留空保留' : '填写服务商提供的 API Key'} />
      </label>}
      {savedKey && !choice.RequireKey && <label className="wallet-rent-auto"><input type="checkbox" checked={clearKey} disabled={busy} onChange={(e) => { setClearKey(e.target.checked); setKey('') }}/>清除已保存的 Key</label>}
      {id === api.Selected && <RequestCounts usage={api.Usage} />}
      {!connected && <p className="desktop-muted">请先连接钱包绑定的链路，再验证节点。</p>}
    </form>
  </Modal>
}
