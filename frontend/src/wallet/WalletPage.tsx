import { useNotice } from '../components/Toast'
import { AssetActivity, activityKey, paymentKey, mergedActivities, direction } from './AssetActivity'
import { TransactionFilters, TransactionHistory, useTransactionPage, type PageQuery } from './TransactionHistory'
import { TransactionExplorer, type ExplorerTargets } from './TransactionExplorer'
import { PaymentPIN, PINField } from './PaymentPIN'
import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { DesktopWorkspace, DetailRows, DetailSection } from '../components/DesktopWorkspace'
import { Icon, type IconName } from '../icons'
import { Modal } from '../components/Modal'
import type { RouteView } from '../types'
import { WalletMenu } from './WalletMenu'
import { WalletMark } from './WalletMark'
import { NetworkPicker } from './NetworkPicker'
import { WalletAPIDialog } from './WalletAPIDialog'
import { WalletAddress, walletIdentifier } from './WalletAddress'
import { WalletAssets } from './WalletAssets'
import { AccountPicker } from './AccountPicker'
import { AccessDialog } from './AccessDialog'
import { AddNetworkDialog, ImportTokenDialog } from './ImportTokenDialog'
import { SendDialog } from './SendDialog'
import { TronResourceMeters } from './TronResources'
import { RentalPayment } from './RentalPayment'
import { RentalSettings } from './TronRental'
import { BusyLabel } from './PaymentFlow'
import {
  assetKey,
  networkTitle,
  shortContract,
  errorText,
  states,
  useWallet,
  type Activity,
  type ScanIssue,
  type TransferView,
  type WalletView,
  type WalletTarget,
} from './useWallet'
import { QuickSettingsDialog } from './QuickSettings'
import { BatchTasks } from './BatchTasks'
import './wallet.css'

type Dialog =
  | 'create'
  | 'import'
  | 'repair'
  | 'unlock'
  | 'backup'
  | 'receive'
  | 'send'
  | 'tasks'
  | 'route'
  | 'retry'
  | 'pin'
  | 'quick'
  | 'pin-send'
  | 'pin-retry'
  | 'pin-rental'
  | 'rental-settings'
  | 'rental'
  | 'add-token'
  | 'add-network'
  | 'api'
  | null
const date = (ts: number) => new Date(ts).toLocaleString('zh-CN', { hour12: false })

function historyEmptyHint(view: WalletView) {
  if (view.RouteState !== 'ready') return '当前离线，连接钱包链路后继续同步。'
  if (view.MonitorIssue || view.ArchiveIssue) return '部分记录暂时无法同步，钱包会自动重试。'
  if (view.HistoryAvailable && !view.ArchiveComplete) return '历史记录仍在回补，新找到的交易会自动显示。'
  if (!view.Snapshot.MonitorCheckedAt) return '等待首次同步。'
}

function scanHint(view: WalletView) {
  const connected = view.RouteState === 'ready'
  const { MonitorCheckedAt, ArchiveCheckedAt, Through, IncomingThrough } = view.Snapshot
  function retry(issue?: ScanIssue) {
    if (!issue || !connected) return ''
    const next = issue.RetryAt > Date.now() ? `${date(issue.RetryAt)} 起重试` : '等待重试'
    return `${issue.Message}，${next}`
  }
  const tron = view.Catalog.some(n => n.ID === view.Network && n.Tron)
  const monitor = [
    !connected ? '等待链路连接' : view.Syncing ? '正在同步' : '',
    MonitorCheckedAt ? '上次成功 ' + date(MonitorCheckedAt) : '',
    Through ? (tron ? '已核对至 ' + date(Through) : '已核对至区块 ' + Through) : '',
    retry(view.MonitorIssue),
  ]
  const lines = ['最新监控 · ' + (monitor.filter(Boolean).join(' · ') || '等待首次同步')]
  if (IncomingThrough && IncomingThrough !== Through) {
    lines.push('稳定币入账 · 已核对至区块 ' + IncomingThrough)
  }
  if (view.HistoryAvailable) {
    const history = view.ArchiveComplete
      ? ['历史已补齐', view.ArchiveEarliestAt ? '最早记录 ' + date(view.ArchiveEarliestAt) : '']
      : [connected ? '历史回补' : '连接钱包链路后将继续补齐历史',
          ArchiveCheckedAt ? '上次推进 ' + date(ArchiveCheckedAt) : '',
          retry(view.ArchiveIssue) || (connected ? '后台自动补齐' : '')]
    lines.push(history.filter(Boolean).join(' · '))
  }
  return lines.join('\n')
}
const stateName = (state: string) => (state === 'failed' ? '执行失败' : states[state] || state)

function paymentStatus(row: Activity, connected: boolean) {
  const label = stateName(row.State)
  if (!row.Local) return label
  const pending = ['pending', 'included', 'unknown'].includes(row.State)
  const next = !connected ? '等待链路连接' : row.State === 'included' ? '等待最终确认' : '等待链上确认'
  const text = pending && row.State === 'unknown' && connected ? '已签名，广播结果待确认' : pending ? `${label} · ${next}` : label
  return <span role="status" className={pending ? 'payment-record-state' : undefined}>
    {pending && connected && <span className="loading-spinner" aria-hidden="true" />}{text}
  </span>
}

export function WalletPage({
  routes,
  ensureRoute,
  browsers,
  openBrowser,
  target,
  clearTarget,
}: ExplorerTargets & {
  target: WalletTarget | null
  clearTarget: () => void
  routes: RouteView[]
  ensureRoute: (id: string) => Promise<boolean>
}) {
  const notify = useNotice()
  const [dialog, setDialog] = useState<Dialog>(null),
    [id, setID] = useState(''),
    [assetID, setAssetID] = useState('')
  const [tab, setTab] = useState<'assets' | 'history'>('assets')
  const [taskID, setTaskID] = useState('')
  const { view, setView, problem, request, refreshView, reopen } = useWallet((tab === 'history' && !dialog) || dialog === 'tasks')
  const [routeID, setRouteID] = useState(''),
    [qr, setQR] = useState(''),
    [filterAsset, setFilter] = useState(''),
    [retryPIN, setRetryPIN] = useState('')
  const [busy, setBusy] = useState(false),
    busyRef = useRef(false)
  const [query, setQuery] = useState<PageQuery>({ offset: 0 })
  const open = view?.Open.ID || '',
    network = view?.Catalog.find((n) => n.ID === view.Network)
  const asset = network?.Assets.find((a) => assetKey(a) === assetID) || network?.Assets[0]
  const address = (network?.Tron ? view?.Addresses.TRON : view?.Addresses.EVM) || ''
  const connected = view?.RouteState === 'ready'
  const supportsTasks = network?.ID === 'tron' || network?.ID === 'bsc'
  const batchBusy = !!(network?.Tron && view?.BatchBusy)
  const openTasks = (id = '') => {
    setTaskID(id)
    setDialog('tasks')
  }
  const route = routes.find((r) => r.id === view?.RouteID)
  const routeStatus = view?.RouteID
    ? (route?.name || '已绑定链路') + ' · ' + (states[view.RouteState] || view.RouteState)
    : '未绑定链路'
  const account = view?.Accounts?.find((a) => a.ID === id) || view?.Accounts?.[0]
  const assetRows = useMemo(() => tab === 'assets' && asset
    ? mergedActivities(view?.Payments || [], view?.Snapshot.History || [], !!network?.Tron).filter(r => r.Asset === assetKey(asset))
    : [], [tab, asset, view?.Payments, view?.Snapshot.History, network?.Tron])
  const { page, loading: pageBusy, error: pageError, selectedKey, select } = useTransactionPage(view, tab === 'history', filterAsset, query, request)
  const selected = page?.History.find(r => activityKey(r) === (selectedKey || page.FocusKey))
    ?? (selectedKey || query.focusKey || dialog === 'retry' || dialog === 'pin-retry' ? undefined : page?.History[0])
  const retryBlocked = batchBusy && (!selected?.TaskID || selected.TaskID !== view?.BatchTaskID || selected.Hash !== view.BatchReplayHash)
  const missingFocus = useRef<PageQuery>()
  useEffect(() => {
    if (tab === 'history' && query.focusKey && page && !pageBusy && !pageError && !page.FocusKey && missingFocus.current !== query) {
      missingFocus.current = query
      notify('当前账户中未找到这笔交易', 'info')
    }
  }, [tab, query, page, pageBusy, pageError, notify])
  const updateQuery = useCallback((next: PageQuery) => {
    select('')
    setQuery(next)
  }, [select])
  function goToPage(offset: number) {
    updateQuery({ offset, search: query.search, direction: query.direction })
  }
  function showHistory(asset: string, focusKey?: string) {
    setFilter(/^0x/i.test(asset) ? asset.toLowerCase() : asset)
    updateQuery({ offset: 0, focusKey })
    setTab('history')
  }
  const balance = asset && view?.Snapshot.Balances?.[assetKey(asset)]
  const historyAsset = (id: string) => network?.Assets.find((a) => assetKey(a) === id)
  const detailAsset = tab === 'history' ? historyAsset(selected?.Asset || filterAsset) : asset
  const showResources = tab === 'assets' && network?.Tron
  const showResourceMeters = network?.Tron === true
  const historyLabel = (id: string) => {
    const a = historyAsset(id)
    return a ? a.Symbol + (a.Contract && !a.Source ? ' · ' + shortContract(a.Contract) : '') : id
  }

  const action = useCallback(
    async (fn: () => Promise<void>) => {
      if (busyRef.current) return
      busyRef.current = true
      setBusy(true)
      try {
        await fn()
      } catch (err) {
        notify(errorText(err), 'error')
      } finally {
        busyRef.current = false
        setBusy(false)
      }
    },
    [notify],
  )
  const openingTarget = useRef<WalletTarget | null>(null)
  const syncing = !!view?.Syncing
  const sync = () => {
    if (network)
      void action(async () => {
        await request('refresh', { Network: network.ID })
      })
  }
  function resetHistory() {
    if (!view) return
    const scope = { ID: open, Number: view.Number, Network: view.Network }
    void action(async () => {
      const next = await request<WalletView>('reset-history', scope)
      setView(previous => previous?.Open.ID === scope.ID && previous.Number === scope.Number && previous.Network === scope.Network
        ? { ...previous, ArchiveComplete: next.ArchiveComplete, ArchiveEarliestAt: next.ArchiveEarliestAt,
            ArchiveIssue: next.ArchiveIssue, Snapshot: { ...previous.Snapshot, ArchiveCheckedAt: next.Snapshot.ArchiveCheckedAt } }
        : previous)
      notify('已安排重新扫描当前账户在 ' + (network?.Name || scope.Network) + ' 的历史记录', 'success')
    })
  }
  useEffect(() => {
    if (problem)
      notify(problem, 'error', {
        title: '钱包连接',
        action: reopen,
        actionLabel: '重新连接',
        key: 'wallet-connection',
      })
  }, [problem, notify])
  const routeError = view?.RouteError
  useEffect(() => {
    if (routeError) notify(routeError, 'error', { title: '钱包链路', key: 'wallet-route' })
  }, [routeError, notify])
  const previousOpen = useRef('')
  useEffect(() => {
    if (previousOpen.current && !open) {
      setDialog(null)
      setQR('')
      setFilter('')
      updateQuery({ offset: 0 })
      setTab('assets')
    }
    previousOpen.current = open
  }, [open, updateQuery])
  const close = () => {
    if (target && dialog === 'unlock') clearTarget()
    if (dialog === 'tasks') {
      setTaskID('')
      if (tab === 'history') refreshView()
    }
    setRetryPIN('')
    if (dialog === 'send' || dialog === 'rental') void request('cancel').catch(() => {})
    setDialog(null)
    setQR('')
  }
  useEffect(() => {
    if (!batchBusy) return
    if (dialog === 'send' || dialog === 'rental' || dialog === 'rental-settings' || dialog === 'pin-send' || dialog === 'pin-rental') {
      if (dialog === 'send' || dialog === 'rental') void request('cancel').catch(() => {})
      setDialog(null)
    }
  }, [batchBusy, dialog, request])
  const accept = (v: WalletView, nextTab: 'assets' | 'history' = 'assets') => {
    setView(v)
    setDialog(null)
    setAssetID('')
    setFilter('')
    updateQuery({ offset: 0 })
    setTaskID('')
    setTab(nextTab)
  }
  useEffect(() => {
    if (!target) {
      openingTarget.current = null
      return
    }
    if (!view || busy || busyRef.current || dialog === 'unlock' || dialog === 'repair') return
    if (dialog) {
      if (dialog === 'tasks' || dialog === 'send' || dialog === 'retry' || dialog === 'rental' || dialog === 'rental-settings' || dialog === 'api' || dialog === 'backup' || dialog === 'quick' || dialog.startsWith('pin')) return
      if (openingTarget.current !== target) {
        openingTarget.current = target
        setDialog(null)
      }
      return
    }
    openingTarget.current = target
    if (view.Open.ID !== target.ID && !view.Unlocked?.includes(target.ID)) {
      const match = view.Accounts?.find((a) => a.ID === target.ID)
      if (!match) {
        clearTarget()
        return
      }
      setID(target.ID)
      setDialog(match.Damaged ? 'repair' : 'unlock')
      return
    }
    const t = target
    clearTarget()
    void action(async () => {
      // A notice can arrive before the next wallet-view poll includes its activity.
      let v = view.Open.ID === t.ID ? await request<WalletView>('view') : await request<WalletView>('select-wallet', { ID: t.ID })
      if (v.Number !== t.Number) v = await request<WalletView>('select-account', { Number: t.Number })
      if (v.Network !== t.Network) v = await request<WalletView>('network', { Network: t.Network })
      setView(v)
      setAssetID(t.Asset)
      if (t.Kind === 'balance') {
        setFilter('')
        updateQuery({ offset: 0 })
        setTab('assets')
        return
      }
      showHistory(t.Asset, activityKey(t))
    })
  }, [target, view, dialog, busy, clearTarget, action, request, setView, notify, updateQuery])
  const openPayment = (v: WalletView, transfer: { Asset: string; Hash: string }, focusKey = paymentKey(transfer)) => {
    setView(v)
    setDialog(null)
    setRetryPIN('')
    setAssetID(transfer.Asset)
    showHistory(transfer.Asset, focusKey)
  }
  const openRentalRecord = (v: WalletView, hash: string) => openPayment(v, { Asset: 'native', Hash: hash })
  const showTransfer = (v: TransferView, focusKey?: string) => {
    const transfer = v.Transfer
    openPayment(v, transfer, focusKey)
    if (transfer.Warning) notify(transfer.Warning, 'error')
    else if (transfer.State === 'unknown') notify('已签名，广播结果待确认。可在这笔交易中刷新或重播。', 'info', { dismiss: 'click' })
    else if (transfer.State === 'pending') notify('交易已广播，等待链上确认', 'info')
    else notify('原交易状态已更新 · ' + stateName(transfer.State), transfer.State === 'confirmed' || transfer.State === 'included' ? 'success' : 'error')
  }
  const openActivity = (r?: Activity) => {
    if (!asset) return
    showHistory(assetKey(asset), r ? activityKey(r) : undefined)
  }
  const btn = (label: string, fn: () => void, disabled = false, primary = false, icon?: IconName) => (
    <button
      type="button"
      className={`btn btn-${primary ? 'primary' : 'secondary'} btn-small`}
      disabled={disabled}
      onClick={fn}
    >
      {icon && <Icon name={icon} size={14} />} {label}
    </button>
  )
  const ready = !!(view && open && network && asset)
  return (
    <>
      <DesktopWorkspace
        title="钱包"
        description="本地密钥、链路和多链资产"
        className={tab === 'history' && ready ? 'wallet-page wallet-history-view' : 'wallet-page wallet-assets-view'}
        loading={!view && !problem}
        toolbar={
          ready ? (
            <>
              <div className="wallet-pay-actions">
                <button
                  className="btn btn-primary wallet-receive-action"
                  onClick={() =>
                    void action(async () => {
                      setQR(await request<string>('receive'))
                      setDialog('receive')
                    })
                  }
                  disabled={busy}
                >
                  <Icon name="receive" size={16} />
                  收款
                </button>
                <button
                  className="btn btn-secondary wallet-send-action"
                  onClick={() => {
                    if (!connected) {
                      notify('连接钱包链路后即可转账', 'info')
                      setRouteID(view!.RouteID)
                      setDialog('route')
                      return
                    }
                    setDialog(view!.PINSet ? 'send' : 'pin-send')
                  }}
                  disabled={busy || batchBusy}
                  title={batchBusy ? '当前地址有转账任务，请先在任务中核对进度' : undefined}
                >
                  <Icon name="send" size={16} />
                  转账
                </button>
                {supportsTasks && <button type="button" className="btn btn-secondary wallet-tasks-action" aria-haspopup="dialog"
                  data-occupied={batchBusy} disabled={busy} onClick={() => openTasks(view!.BatchTaskID)}
                  title={batchBusy ? '当前地址有转账任务，点击查看进度' : '管理 USDT 批量转账'}>
                  <Icon name="logs" size={16} />转账任务
                </button>}
              </div>
              <button
                type="button"
                className="btn btn-secondary btn-small wallet-refresh"
                disabled={busy || syncing || !connected}
                aria-busy={syncing}
                title={(syncing ? '正在同步余额与交易记录' : '刷新余额、交易记录和行情') + '\n' + scanHint(view!)}
                onClick={() => void sync()}
              >
                <Icon name="refresh" size={14} />
                刷新
              </button>
              {btn(
                '绑定链路',
                () => {
                  setRouteID(view!.RouteID)
                  setDialog('route')
                },
                busy,
                false,
                'chain',
              )}
              <div className="wallet-security-actions">
                {btn(view!.Quick?.Active ? '免密中 · 支付设置' : '地址簿与支付', () => setDialog('quick'), busy)}
                {btn(view!.PINSet ? '重设支付 PIN' : '设置支付 PIN', () => setDialog('pin'), busy, false, 'lock')}
                {btn('备份助记词', () => setDialog('backup'), busy, false, 'shield')}
                {btn(
                  '锁定',
                  () => {
                    close()
                    void action(async () => accept(await request<WalletView>('lock')))
                  },
                  false,
                  false,
                  'lock',
                )}
              </div>
            </>
          ) : (
            <>
              {btn('创建钱包', () => setDialog('create'), !view, true, 'plus')}
              {btn('导入钱包', () => setDialog('import'), !view, false, 'import')}
              {btn(account?.Damaged ? '恢复钱包' : '解锁', () => setDialog(account?.Damaged ? 'repair' : 'unlock'), !account, false, 'lock')}
            </>
          )
        }
        details={
          ready ? (
            <>
              <div className="wallet-detail-scroll scroll-area">
                <header className={`desktop-detail-heading wallet-detail-heading${showResourceMeters ? ' has-resources' : ''}`}>
                  <div className="wallet-heading-info">
                    <div className="wallet-detail-title">
                      <WalletMark network={network!} asset={detailAsset} />
                      <div>
                        <small>{tab === 'history' ? '交易详情' : '资产详情'}</small>
                        <h2 className="selectable-text" title={detailAsset?.Symbol || selected?.Asset}>
                          {detailAsset?.Symbol || selected?.Asset || network!.Name}
                        </h2>
                      </div>
                    </div>
                    <span className="desktop-state" data-state={connected ? 'connected' : view!.RouteState}>
                      <span title={routeStatus}>{routeStatus}</span>
                    </span>
                  </div>
                  {showResourceMeters && <TronResourceMeters resources={view!.Snapshot.Resources} />}
                </header>
                {tab === 'assets' && (
                  <DetailSection title="收款地址">
                    <WalletAddress key={address} value={address} compact />
                  </DetailSection>
                )}
                {showResources && (
                  <section className="desktop-detail-section">
                    <div className="wallet-activity-heading wallet-rental-heading">
                      <h3>波场资源</h3>
                      <div className="wallet-rental-actions">
                        {(view!.Rental || view!.WaitingRental) && btn(
                          view!.WaitingRental ? '查看租用' : '租用能量',
                          () => setDialog(view!.PINSet || view!.WaitingRental ? 'rental' : 'pin-rental'),
                          busy || batchBusy || (!connected && !view!.WaitingRental),
                        )}
                        {btn('租用设置', () => setDialog('rental-settings'), busy || batchBusy)}
                      </div>
                    </div>
                  </section>
                )}
                {(tab === 'assets' || selected) && <DetailSection title={tab === 'history' ? '交易信息' : '资产信息'}>
                  {tab === 'history' && selected ? (
                    <>
                      <DetailRows
                        rows={[
                          { label: '类型', value: direction(selected, address, network!.Tron) },
                          { label: '金额', value: `${selected.Amount} ${historyLabel(selected.Asset)}` },
                          { label: '状态', value: paymentStatus(selected, connected) },
                          ...(detailAsset?.Contract
                            ? [
                                walletIdentifier('代币合约', detailAsset.Contract),
                                { label: '来源', value: detailAsset.Source || '用户导入' },
                              ]
                            : []),
                          walletIdentifier('付款地址', selected.From),
                          walletIdentifier('收款地址', selected.To),
                          walletIdentifier('交易编号', selected.Hash),
                          ...(selected.Height && !network!.Tron ? [{ label: '区块高度', value: selected.Height.toLocaleString('zh-CN') }] : []),
                          { label: '时间', value: date(selected.At) },
                        ]}
                      />
                      <div className="wallet-inline-actions wallet-transaction-actions">
                        {view!.ExplorerAvailable && (network!.Tron ? /^[0-9a-f]{64}$/i : /^0x[0-9a-f]{64}$/i).test(selected.Hash) && (
                          <TransactionExplorer
                            key={`${open}:${view!.Number}:${view!.Network}:${selected.Hash}`}
                            transaction={{ ID: open, Number: view!.Number, Network: view!.Network, Hash: selected.Hash }}
                            browsers={browsers} routes={routes} openBrowser={openBrowser}
                            request={request} action={action} disabled={busy}
                          />
                        )}
                        {selected.TaskID && supportsTasks && btn('查看转账任务', () => openTasks(selected.TaskID), busy)}
                        {selected.CanRetry &&
                          btn(
                            '重播原交易',
                            () => {
                              select(activityKey(selected))
                              setRetryPIN('')
                              setDialog(view!.PINSet ? 'retry' : 'pin-retry')
                            },
                            busy || !connected || retryBlocked,
                          )}
                      </div>
                    </>
                  ) : (
                    <DetailRows
                      rows={[
                        { label: '网络', value: networkTitle(network!) },
                        { label: '余额同步', value: balance ? date(balance.At) : '尚未同步' },
                        ...(asset!.Contract
                          ? [
                              walletIdentifier('代币合约', asset!.Contract),
                              { label: '来源', value: asset!.Source || '用户导入' },
                            ]
                          : []),
                        ...(network!.Tron && view!.Snapshot.Activated === false
                          ? [{ label: '激活状态', value: '尚未激活，首次收到 TRX 后激活' }]
                          : []),
                      ]}
                    />
                  )}
                </DetailSection>}
              </div>
              {tab === 'assets' && (
                <AssetActivity
                  key={`${open}/${view!.Number}/${network!.ID}/${assetKey(asset!)}`}
                  asset={asset!}
                  rows={assetRows}
                  owner={address}
                  tron={network!.Tron}
                  at={view!.Snapshot.HistoryAt}
                  onOpen={openActivity}
                  stateName={stateName}
                />
              )}
            </>
          ) : undefined
        }
      >
        {!ready ? (
          view?.Accounts?.length ? (
            <table className="desktop-table wallet-library" aria-label="本地钱包">
              <thead>
                <tr>
                  <th>名称</th>
                  <th>状态</th>
                </tr>
              </thead>
              <tbody>
                {view.Accounts.map((a) => (
                  <tr
                    key={a.ID}
                    data-selected={account?.ID === a.ID}
                    onClick={() => setID(a.ID)}
                    onKeyDown={(e) => {
                      if (e.key === 'Enter') {
                        e.preventDefault()
                        setID(a.ID)
                        setDialog(a.Damaged ? 'repair' : 'unlock')
                      }
                    }}
                    onDoubleClick={() => {
                      setID(a.ID)
                      setDialog(a.Damaged ? 'repair' : 'unlock')
                    }}
                  >
                    <td>
                      <button className="desktop-row-button wallet-library-name" title={a.Name}>
                        <WalletMark />
                        <span>{a.Name}</span>
                      </button>
                    </td>
                    <td>
                      <span className="wallet-library-state">
                        <Icon name="lock" size={13} />
                        {a.Damaged ? '文件不可读' : '已锁定'}
                      </span>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          ) : (
            <div className="desktop-empty">
              <Icon name="wallet" size={23} />
              <strong>还没有钱包</strong>
              <span>创建或导入后，即可离线查看收款地址。</span>
            </div>
          )
        ) : (
          <>
            <div className="wallet-selectors">
              <AccountPicker
                key={open}
                view={view!}
                busy={busy}
                onAccount={(Number) =>
                  void action(async () => accept(await request<WalletView>('select-account', { Number }), tab))
                }
                onRename={async (number, name) => {
                  setView(await request<WalletView>('rename-account', { ID: open, Number: number, Name: name }))
                }}
                onAdd={() => void action(async () => accept(await request<WalletView>('add-account')))}
                onWallet={(id) => {
                  if (view!.Unlocked?.includes(id)) {
                    void action(async () => accept(await request<WalletView>('select-wallet', { ID: id }), tab))
                    return
                  }
                  setID(id)
                  setDialog(view!.Accounts?.find((a) => a.ID === id)?.Damaged ? 'repair' : 'unlock')
                }}
                onCreate={() => setDialog('create')}
                onImport={() => setDialog('import')}
              />
              <NetworkPicker
                network={network!}
                catalog={view!.Catalog}
                disabled={busy}
                onAdd={() => setDialog('add-network')}
                onAPI={view!.API ? () => setDialog('api') : undefined}
                onRescan={view!.HistoryAvailable ? resetHistory : undefined}
                onChange={(Network) =>
                  void action(async () => {
                    accept(await request<WalletView>('network', { Network }), tab)
                  })
                }
              />
            </div>
            {batchBusy && <div className="wallet-address-busy" role="status">
              <span>{view!.BatchTaskID ? '该地址有批量任务，单笔转账和单独租用能量已暂停。' : '该地址在其他钱包或账户有批量任务，请前往原账户查看。'}</span>
              {view!.BatchTaskID && btn('查看任务', () => openTasks(view!.BatchTaskID), busy, false, 'chevronRight')}
            </div>}
            <div className="wallet-list-bar">
              <div className="wallet-tabs" aria-label="钱包视图">
                {(['assets', 'history'] as const).map((t) => (
                  <button key={t} className={t === tab ? 'is-active' : ''} aria-pressed={t === tab} onClick={() => setTab(t)}>
                    {t === 'assets' ? '资产' : '交易记录'}
                  </button>
                ))}
              </div>
              {tab === 'history' && <div className="wallet-history-filters">
                <TransactionFilters key={[open, view!.Number, view!.Network].join('/')} query={query} onChange={updateQuery} />
                <select className="desktop-select" aria-label="筛选交易资产" value={filterAsset} onChange={event => {
                  setFilter(event.target.value)
                  goToPage(0)
                }}>
                  <option value="">全部资产</option>
                  {network!.Assets.map(a => <option key={assetKey(a)} value={assetKey(a)}>{historyLabel(assetKey(a))}</option>)}
                </select>
              </div>}
              {tab === 'assets' && btn('导入代币', () => setDialog('add-token'), busy, false, 'plus')}
            </div>
            {tab === 'assets' ? (
              <div className="wallet-assets-scroll scroll-area">
                <WalletAssets
                  network={network!}
                  snapshot={view!.Snapshot}
                  estimates={view!.Estimates}
                  selected={asset!}
                  onSelect={setAssetID}
                />
              </div>
            ) : (
              <TransactionHistory page={page} loading={pageBusy} error={pageError} selected={selected} query={query}
                owner={address} tron={network!.Tron} label={historyLabel} onSelect={select}
                emptyHint={historyEmptyHint(view!)} onReset={() => showHistory('')}
                onPage={goToPage} onRetry={() => setQuery(previous => ({ ...previous }))} />
            )}
          </>
        )}
      </DesktopWorkspace>
      {ready && supportsTasks && dialog === 'tasks' && (
        <BatchTasks key={[open, view!.Number, view!.Network].join('/')} wallet={view!} network={network!}
          request={request} onUpdate={setView} focusID={taskID} onClose={close} onTaskChange={refreshView}
          onHistory={hash => {
            close()
            setFilter('')
            updateQuery({ offset: 0, search: hash })
            setTab('history')
          }} />
      )}
      {(dialog === 'create' || dialog === 'import' || dialog === 'repair' || dialog === 'unlock' || dialog === 'backup') && (
        <AccessDialog mode={dialog} account={account} request={request} onOpen={accept} onClose={close} />
      )}
      {ready && dialog === 'quick' && (
        <QuickSettingsDialog wallet={view!} request={request} onUpdate={setView} onClose={close} />
      )}
      {ready && dialog === 'add-token' && (
        <ImportTokenDialog
          network={network!}
          suggestions={view!.Suggestions || []}
          connected={connected}
          request={request}
          onClose={close}
          onAdded={(v, key) => {
            accept(v)
            setAssetID(key)
          }}
        />
      )}
      {ready && dialog === 'api' && view?.API && (
        <WalletAPIDialog key={open + '/' + view.Network} wallet={view} request={request} onClose={close}
          onSaved={(v) => { setView(v); setDialog(null) }} />
      )}
      {ready && dialog === 'add-network' && (
        <AddNetworkDialog
          active={network!.ID}
          connected={connected}
          request={request}
          onAdded={accept}
          onClose={close}
        />
      )}
      {ready && dialog === 'receive' && (
        <Modal
          title={`${networkTitle(network!)} 收款`}
          width={415}
          onClose={close}
          footer={<>{btn('完成', close, false, true)}</>}
        >
          <div className="wallet-receive">
            <div className="wallet-qr">
              <img width={176} height={176} src={qr} alt="收款地址二维码" />
            </div>
            <WalletAddress key={address} value={address} />
            <p className="desktop-muted">请让付款方选择 {network!.Name} 网络。</p>
          </div>
        </Modal>
      )}
      {ready && (dialog === 'pin' || dialog === 'pin-send' || dialog === 'pin-retry' || dialog === 'pin-rental') && (
        <PaymentPIN
          existing={view!.PINSet}
          request={request}
          onClose={close}
          onSaved={(v) => {
            setView(v)
            if (dialog === 'pin-send') setDialog('send')
            else if (dialog === 'pin-retry') setDialog('retry')
            else if (dialog === 'pin-rental') setDialog('rental')
            else setDialog(null)
          }}
        />
      )}
      {ready && network!.Tron && dialog === 'rental-settings' && (
        <RentalSettings wallet={view!} request={request} onClose={close} onUpdate={setView} />
      )}
      {ready && network!.Tron && dialog === 'rental' && (
        <RentalPayment
          key={open + '/' + view!.Number + '/' + network!.ID}
          wallet={view!}
          request={request}
          onClose={close}
          onUpdate={setView}
          onRecord={openRentalRecord}
        />
      )}
      {ready && dialog === 'send' && (
        <SendDialog
          key={[open, view!.Number, network!.ID, assetKey(asset!), view!.RouteID].join('/')}
          wallet={view!}
          onUpdate={setView}
          onRentalRecord={openRentalRecord}
          network={network!}
          asset={asset!}
          request={request}
          onClose={close}
          onSent={showTransfer}
        />
      )}
      {ready && dialog === 'route' && (
        <Modal
          title="钱包链路"
          onClose={close}
          width={400}
          footer={
            <>
              {btn('取消', close, busy)}
              {btn(
                '应用',
                () =>
                  void action(async () => {
                    if (routeID && !(await ensureRoute(routeID))) return
                    const v = await request<WalletView>('bind', { RouteID: routeID })
                    setView(v)
                    setDialog(null)
                  }),
                busy,
                true,
              )}
            </>
          }
        >
          <div className="wallet-form">
            <div className="wallet-field">
              <span>联网使用的链路</span>
              <WalletMenu
                label="联网使用的链路"
                current={routeID}
                value={routes.find((r) => r.id === routeID)?.name || '离线'}
                disabled={busy}
                onChoose={setRouteID}
                mark={<Icon name="chain" size={16} />}
                groups={[
                  { items: [{ id: '', label: '离线' }, ...routes.map((r) => ({ id: r.id, label: r.name }))] },
                ]}
              />
            </div>
            <p className="desktop-muted">断线时暂停查账和广播。收款地址可离线查看。</p>
          </div>
        </Modal>
      )}
      {ready && dialog === 'retry' && selected && (
        <Modal
          title="重播原交易"
          onClose={close}
          dismissible={!busy}
          closeDisabled={busy}
          footer={
            <>
              {btn('取消', close, busy)}
              <button type="button" className="btn btn-primary" disabled={busy || retryBlocked || !connected || !selected.CanRetry}
                onClick={() =>
                  void action(async () => {
                    const v = await request<TransferView>('retry', {
                      Network: network!.ID,
                      Hash: selected.Hash,
                      PIN: retryPIN,
                    })
                    showTransfer(v, activityKey(selected))
                  })
                }
              >
                {busy ? <BusyLabel>正在查询并重播</BusyLabel> : '查询并重播'}
              </button>
            </>
          }
        >
          <p className="wallet-notice">先查询交易回执。仍在等待时，使用支付 PIN 确认后重播原交易。</p>
          {selected.PaymentEvent && <p className="wallet-notice">该明细属于合约分发。重播会提交同一哈希下整组收款人的原始签名交易。</p>}
          <code className="wallet-hash selectable-text">{selected.Hash}</code>
          <div className="wallet-form">
            <PINField value={retryPIN} onChange={setRetryPIN} disabled={busy} />
          </div>
        </Modal>
      )}
    </>
  )
}
