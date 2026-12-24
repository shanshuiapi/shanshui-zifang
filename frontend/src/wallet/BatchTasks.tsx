import { Fragment, useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react'
import { Modal } from '../components/Modal'
import { useNotice } from '../components/Toast'
import { Icon } from '../icons'
import { BatchApproval, type BatchAction } from './BatchApproval'
import { BatchEditor, type BatchDraft } from './BatchEditor'
import { TronBatchFees } from './BatchRental'
import { attemptCost, exportResult, modes, rentalBudget, rowState, rowStates, signedRental, totalAmount, type BatchRow, type BatchTask } from './BatchRows'
import { BusyLabel } from './PaymentFlow'
import { RentalSettings } from './TronRental'
import { errorText, networkTitle, shortContract, type Network, type Request, type WalletView } from './useWallet'
import './batch.css'

interface Props {
  wallet: WalletView
  network: Network
  request: Request
  onUpdate: (view: WalletView) => void
  onClose: () => void
  onTaskChange?: () => void
  focusID?: string
  onHistory?: (hash: string) => void
}
interface Estimate { Fee: string; Energy: number; Count: number; Note: string }
const taskState = {
  draft: '草稿', queued: '排队中', running: '执行中', paused: '已暂停', partial: '部分完成', completed: '已完成', stopped: '已终止',
}
const running = (task: BatchTask) => task.State === 'running' || task.State === 'queued'
const finished = (task: BatchTask) => task.State === 'stopped' || task.State === 'completed'
const time = (value: number) => new Date(value).toLocaleString('zh-CN', { hour12: false })
const pageSize = 20

function currentPayment(task: BatchTask) {
  // A contract submission can cover several recipients. Jump to the first
  // member of that exact group, also supporting older tasks without row IDs.
  const index = task.PendingHash
    ? task.PendingRows?.[0] ?? task.Rows.findIndex(row => [row.Hash, row.RentalHash, row.ApprovalHash].includes(task.PendingHash))
    : task.Rows.findIndex(row => row.State !== 'waiting' && row.State !== 'confirmed' && row.State !== 'failed')
  const row = task.Rows[index]
  if (!row || (!task.PendingHash && finished(task))) return
  const count = task.PendingRows?.length ?? 0
  const group = count > 1 ? ` · 同组 ${count} 笔` : ''
  return { index, label: `第 ${index + 1} 笔 · ${rowStates[rowState(task, row)]}${group}` }
}

function paidRental(task: BatchTask) {
  if (task.Network !== 'tron' || task.Mode !== 'rent' || task.PendingHash || task.PendingRows?.length || task.FeeReview) return
  const index = task.Rows.findIndex(row => row.State !== 'confirmed' && row.State !== 'failed')
  const row = task.Rows[index]
  if (row?.State === 'energy' && row.RentalHash && !row.Hash) return { Offset: index, RentalHash: row.RentalHash }
}

function Hash({ label, hash, onHistory }: { label: string; hash: string; onHistory?: Props['onHistory'] }) {
  if (!hash) return null
  return <div className="batch-hash">
    <span>{label}</span><code className="selectable-text">{hash}</code>
    {onHistory && <button type="button" className="btn btn-secondary btn-small" onClick={() => onHistory(hash)}>查看原交易</button>}
  </div>
}

function TronRowFees({ task, row }: { task: BatchTask; row: BatchRow }) {
  const rent = signedRental(task, row)
  const paid = attemptCost(row, rent?.Amount)
  const usage = row.Resources
  return <>
    <div className="batch-line batch-fees">
      {paid && <strong>本次实付 {paid} TRX</strong>}
      {rent && <span>{row.Hash || row.State === 'energy' ? '已付租金' : '已签租金'} {rent.Amount} TRX</span>}
      {row.RentalHash && <span>租金交易网络费 {row.RentalFee ? `${row.RentalFee} TRX` : '待核实'}</span>}
      {row.Hash && <span>USDT 转账网络费 {row.TransferFee ? `${row.TransferFee} TRX` : '待核实'}</span>}
    </div>
    {usage && <>
      <span>转账网络费中，带宽费 {usage.BandwidthFee} TRX，能量费 {usage.EnergyFee} TRX（{Number(usage.EnergyFee) > 0 ? '额外燃烧' : '未额外燃烧'} TRX）</span>
      <span>总能量消耗 {usage.EnergyTotal.toLocaleString('zh-CN')}　·　账户用量 {usage.EnergyUsed.toLocaleString('zh-CN')}（自有或租用）
        {usage.OriginEnergy > 0 && `　·　合约分摊 ${usage.OriginEnergy.toLocaleString('zh-CN')}`}</span>
    </>}
    {row.Fee && <span>最近一次签名网络费上限　{row.Fee} TRX（{row.Hash ? 'USDT 转账' : '租金交易'}）</span>}
    {rent && <span>租金地址　<code className="selectable-text" dir="ltr">{rent.Address}</code></span>}
    {!!row.RentalPaidAt && <span>本次租金签名时间　{time(row.RentalPaidAt)}</span>}
  </>
}

interface ItemsProps {
  task: BatchTask
  busy: string
  onHistory?: Props['onHistory']
  onResources?: (index: number) => void
}

function BatchItems({ task, busy, onHistory, onResources }: ItemsProps) {
  const searchInput = useRef<HTMLInputElement>(null)
  const [filter, setFilter] = useState('')
  const [query, setQuery] = useState('')
  const [page, setPage] = useState(0)
  const [expanded, setExpanded] = useState<{ index: number; locate?: boolean }>()
  const expandedRow = useRef<HTMLTableRowElement>(null)
  const expandedButton = useRef<HTMLButtonElement>(null)
  useLayoutEffect(() => {
    if (expanded?.locate) {
      expandedButton.current?.focus({ preventScroll: true })
      expandedButton.current?.scrollIntoView({ block: 'start' })
    } else {
      expandedRow.current?.scrollIntoView({ block: 'nearest' })
    }
  }, [expanded])
  const { all, counts, confirmedAmount, payment } = useMemo(() => {
    const counts = new Map<string, number>()
    const all = task.Rows.map((row, index) => {
      const state = rowState(task, row)
      counts.set(state, (counts.get(state) || 0) + 1)
      return { ...row, index, state }
    })
    const confirmedAmount = totalAmount(all.filter(row => row.state === 'confirmed'))
    return { all, counts, confirmedAmount, payment: currentPayment(task) }
  }, [task])
  const find = query.trim().toLowerCase()
  const filtered = all.filter(row => (!filter || row.state === filter) && (!find || [row.To, row.Note, row.Hash, row.ApprovalHash, row.RentalHash, ...(row.PreviousRentalHashes || [])]
    .some(value => value?.toLowerCase().includes(find))))
  const pages = Math.max(1, Math.ceil(filtered.length / pageSize))
  const current = Math.min(page, pages - 1)
  const visible = filtered.slice(current * pageSize, (current + 1) * pageSize)
  const confirmed = counts.get('confirmed') || 0
  const failed = counts.get('failed') || 0
  const pending = all.length - confirmed - failed
  useLayoutEffect(() => {
    if (current < page) setPage(current)
  }, [page, current])
  function filterRows(search: string, state: string) {
    setQuery(search)
    setFilter(state)
    setPage(0)
    setExpanded(undefined)
  }
  function locate(index: number) {
    setQuery('')
    setFilter('')
    setPage(Math.floor(index / pageSize))
    setExpanded({ index, locate: true })
  }
  return <>
    <div className="batch-summary">
      <div className="batch-line batch-counts">
        <strong>已确认 {confirmed} / {all.length} 笔</strong>
        {pending > 0 && <span>{finished(task) ? '未完成' : '待处理'} {pending} 笔</span>}
        {failed > 0 && <button type="button" className="link-button batch-error" aria-label="查看失败明细"
          aria-pressed={filter === 'failed' && !query} onClick={() => filterRows('', 'failed')}>
          失败 {failed} 笔 <Icon name="chevronRight" size={12} />
        </button>}
      </div>
      <span className="batch-amount"><b>{confirmedAmount}</b> / {task.Total} USDT</span>
      <progress value={confirmed} max={all.length} aria-label="已确认付款进度" />
      <div className="batch-line batch-filters">
        <input ref={searchInput} type="search" className="batch-search" value={query} autoComplete="off" spellCheck={false} aria-label="搜索收款明细" placeholder="收款地址、备注或交易编号"
          onChange={event => filterRows(event.target.value, filter)} />
        <select className="desktop-select" value={filter} aria-label="筛选付款状态" onChange={event => filterRows(query, event.target.value)}>
          <option value="">全部状态</option>
          {Object.entries(rowStates).map(([state, label]) => {
            const count = counts.get(state) || 0
            if (!count && state !== filter) return null
            return <option key={state} value={state}>{label} ({count})</option>
          })}
        </select>
        {(query || filter) && <button type="button" className="link-button" aria-label="清除明细筛选"
          onClick={() => { filterRows('', ''); searchInput.current?.focus() }}>清除筛选</button>}
      </div>
      {payment && <button type="button" className="link-button batch-locate" aria-label="定位当前明细"
        title="定位当前明细" onClick={() => locate(payment.index)}>
        {payment.label} <Icon name="chevronRight" size={13} />
      </button>}
    </div>
    <div className="batch-rows-scroll wallet-scroll" key={JSON.stringify([current, query, filter])}>
      {visible.length ? <table className="desktop-table batch-rows" aria-label="任务付款明细">
        <thead><tr><th>序号</th><th>收款地址</th><th>金额 USDT</th><th>备注</th><th>状态</th></tr></thead>
        <tbody>{visible.map(row => {
          const selected = row.index === expanded?.index
          return <Fragment key={row.index}>
            <tr data-selected={selected} data-current={row.index === payment?.index}
              onClick={() => setExpanded(selected ? undefined : { index: row.index })}>
              <td>{row.index + 1}</td>
              <td><button type="button" className="desktop-row-button" ref={selected ? expandedButton : undefined}
                aria-expanded={selected} title={row.To} dir="ltr"><Icon name={selected ? 'chevronDown' : 'chevronRight'} size={13} />{shortContract(row.To)}</button></td>
              <td title={row.Amount}>{row.Amount}</td><td title={row.Note}>{row.Note || '—'}</td>
              <td className="batch-status" data-state={row.state}>{rowStates[row.state]}</td>
            </tr>
            {selected && <tr className="batch-expanded" ref={expandedRow}><td colSpan={5}>
              <div className="batch-details">
                <span>收款地址　<code className="selectable-text">{row.To}</code></span>
                <span>金额　{row.Amount} USDT{row.Note && `　·　${row.Note}`}</span>
                {task.Mode === 'rent' ? <TronRowFees task={task} row={row} /> : row.Fee && <span>最近一次费用估算　{row.Fee}</span>}
                {onResources && row.Hash && !row.Resources && (row.state === 'confirmed' || row.state === 'failed') &&
                  <button type="button" className="btn btn-secondary btn-small" disabled={!!busy} onClick={() => onResources(row.index)}>
                    {busy === 'batch-resources' ? <BusyLabel>核对中</BusyLabel> : '核对资源消耗'}
                  </button>}
                <Hash label="租金交易" hash={row.RentalHash} onHistory={onHistory} />
                {row.PreviousRentalHashes?.map(hash => <Hash key={hash} label="历史租金交易" hash={hash} onHistory={onHistory} />)}
                <Hash label="授权交易" hash={row.ApprovalHash} onHistory={onHistory} />
                <Hash label="转账交易" hash={row.Hash} onHistory={onHistory} />
                {row.Message && row.state !== 'rented' && <span className="batch-status" data-state={row.state}>{row.Message}</span>}
              </div>
            </td></tr>}
          </Fragment>
        })}</tbody>
      </table> : <p className="batch-empty" role="status">没有匹配的付款明细</p>}
    </div>
    {pages > 1 && <div className="wallet-pagination" aria-label="付款明细分页">
      <span>共 {filtered.length} 笔</span>
      <button className="btn btn-secondary btn-small" disabled={!current} onClick={() => setPage(current - 1)}>上一页</button>
      <span>{current + 1} / {pages}</span>
      <button className="btn btn-secondary btn-small" disabled={current === pages - 1} onClick={() => setPage(current + 1)}>下一页</button>
    </div>}
  </>
}

function TaskList({ tasks, onSelect }: { tasks: BatchTask[]; onSelect: (id: string) => void }) {
  return <table className="desktop-table batch-list" aria-label="转账任务列表">
    <thead><tr><th>任务名称</th><th>总额 USDT</th><th>确认进度</th><th>状态</th><th aria-label="查看任务" /></tr></thead>
    <tbody>{tasks.map(task => {
      const confirmed = task.Rows.filter(row => row.State === 'confirmed').length
      const failed = task.Rows.filter(row => row.State === 'failed').length
      const current = currentPayment(task)
      const pending = !running(task) && task.PendingHash && (task.PendingExpired ? '原签名已过期' : '有待核实交易')
      return <tr key={task.ID} onClick={() => onSelect(task.ID)}>
        <td><button type="button" className="desktop-row-button" title={task.Name}>{task.Name}</button>
          <small>{modes[task.Mode]} · {time(task.Created)}</small></td>
        <td title={task.Total}>{task.Total}</td>
        <td>{confirmed} / {task.Rows.length}
          <progress value={confirmed} max={task.Rows.length} aria-label={task.Name + ' 已确认付款进度'} />
        </td>
        <td className="batch-status" data-state={task.State}>{taskState[task.State]}
          {current || pending ? <small>{current?.label || pending}</small> : failed > 0 && <small className="batch-error">失败 {failed} 笔</small>}
          {!running(task) && !task.PendingHash && task.FeeReview && <small>网络费待补核</small>}
        </td>
        <td><Icon name="chevronRight" size={14} /></td>
      </tr>
    })}</tbody>
  </table>
}

export function BatchTasks(props: Props) {
  const { wallet, network } = props
  if (network.ID !== 'bsc' && network.ID !== 'tron') {
    return <div className="desktop-empty"><strong>请选择 BSC 或 TRON 主网</strong><span>当前支持两条链的内置 USDT。</span></div>
  }
  return <AccountTasks key={`${wallet.Open.ID}/${wallet.Number}/${network.ID}`} {...props} />
}

function AccountTasks({ wallet, network, request, onUpdate, onClose, onTaskChange, focusID, onHistory }: Props) {
  const notify = useNotice()
  const [tasks, setTasks] = useState<BatchTask[]>()
  const [search, setSearch] = useState('')
  const [status, setStatus] = useState('')
  const [selected, setSelected] = useState(focusID || '')
  const [editor, setEditor] = useState<'create' | 'copy' | 'rental' | 'restore'>()
  const [approval, setApproval] = useState<{ task: BatchTask; action: BatchAction }>()
  const [estimate, setEstimate] = useState<Estimate | string>()
  const estimateMessage = useRef<HTMLParagraphElement>(null)
  const [busy, setBusy] = useState('')
  const [error, setError] = useState('')
  const generation = useRef(0)
  const loading = useRef(false)
  const sending = useRef(false)
  const scope = useRef({ ID: wallet.Open.ID, Number: wallet.Number, Network: network.ID }).current
  const task = tasks?.find(item => item.ID === selected)
  const covered = !!editor || !!approval
  const panel = useRef<HTMLDivElement>(null)
  const previousPage = useRef<string>()
  const list = useRef<HTMLDivElement>(null)
  const taskSearch = useRef<HTMLInputElement>(null)
  const listOffset = useRef(0)
  useLayoutEffect(() => {
    if (list.current) list.current.scrollTop = listOffset.current
  }, [task?.ID])
  useLayoutEffect(() => {
    const page = covered ? 'dialog' : task?.ID || ''
    if (!covered && previousPage.current !== undefined && previousPage.current !== page && document.activeElement === document.body) {
      panel.current?.focus({ preventScroll: true })
    }
    previousPage.current = page
  }, [covered, task?.ID])
  const refresh = useCallback(async () => {
    if (sending.current || loading.current) return
    const version = ++generation.current
    loading.current = true
    try {
      const list = await request<BatchTask[]>('batch-list', scope)
      if (version !== generation.current) return
      setTasks(list || [])
      setError('')
    } catch (err) {
      if (version === generation.current) setError(errorText(err))
    } finally {
      if (generation.current === version) loading.current = false
    }
  }, [request, scope])
  useEffect(() => {
    void refresh()
    return () => { generation.current++; loading.current = false }
  }, [refresh])
  useEffect(() => {
    if (!tasks?.some(item => running(item) || item.Expires > Date.now())) return
    const timer = window.setInterval(() => void refresh(), 2600)
    return () => window.clearInterval(timer)
  }, [tasks, refresh])
  useEffect(() => { if (focusID) setSelected(focusID) }, [focusID])
  useLayoutEffect(() => setEstimate(undefined), [selected, task?.Revision, task?.State])
  useLayoutEffect(() => {
    estimateMessage.current?.scrollIntoView({ block: 'nearest' })
  }, [estimate])

  async function command(action: string, fields: object) {
    if (sending.current) throw new Error('正在处理上一项操作')
    sending.current = true
    loading.current = false
    setBusy(action)
    const version = ++generation.current
    try {
      const data = { ...scope, ...fields }
      if (action === 'batch-estimate') {
        setEstimate(undefined)
        const result = await request<Estimate>(action, data).catch(errorText)
        if (version === generation.current) setEstimate(result)
        return
      }
      const next = await request<BatchTask>(action, data)
      if (version !== generation.current) return
      setTasks(previous => [next, ...(previous || []).filter(item => item.ID !== next.ID)].sort((a, b) => b.Created - a.Created))
      setSelected(next.ID)
      onTaskChange?.()
      setApproval(undefined)
      setEditor(undefined)
      setError('')
      if (action === 'batch-check' && next.PendingHash) notify(next.PendingExpired ? '原签名已过期' : '原交易仍在等待链上确认', 'info')
      if (action === 'batch-check' && task?.FeeReview && !task.PendingHash) {
        notify(next.FeeReview ? '已核对一批回执，可继续核对剩余费用' : '已按回执更新网络费', 'info')
      }
      return next
    } finally {
      sending.current = false
      setBusy('')
    }
  }
  async function download(task: BatchTask) {
    if (sending.current) return
    sending.current = true
    setBusy('export-batch')
    try {
      const saved = await request<boolean>('export-batch', { CSV: exportResult(task) })
      if (saved) notify('转账任务已导出', 'success')
    } catch (err) {
      notify(errorText(err), 'error')
    } finally {
      sending.current = false
      setBusy('')
    }
  }
  function execute(action: string, fields: object = {}) {
    if (task) void command(action, { TaskID: task.ID, ...fields }).catch(err => {
      notify(errorText(err), 'error')
      if (action === 'batch-resources' || action === 'batch-check') void refresh()
    })
  }
  function approve(action: BatchAction) {
    if (task) setApproval({ task, action })
  }
  const sameRoute = wallet.RouteID === task?.RouteID
  const online = wallet.RouteState === 'ready' && sameRoute
  const owner = tasks?.find(item => item.ID === wallet.BatchTaskID)
  const blocked = network.Tron && wallet.BatchBusy && wallet.BatchTaskID !== task?.ID && (!owner || !running(owner))
  const restore = owner && owner.ID === task?.ID ? wallet.BatchRentalRestore : undefined
  const locked = !!busy || !online || !wallet.PINSet || blocked || !!restore
  const active = !!task && running(task)
  const revoking = !!task && !active && task.Expires > Date.now()
  const checkingTron = network.Tron && online && task?.State === 'running' && task.Expires > Date.now()
  const lease = task && paidRental(task)
  const canRenew = lease && !task?.RenewalPending && !revoking && (task?.State === 'paused' || checkingTron)
  const open = !!task && !finished(task)
  const canReview = network.Tron && !active && !task?.PendingHash
  const reviewFees = canReview && task?.FeeReview
  const canStart = open && !active && !revoking && !task?.PendingHash && task?.Rows.some(row => row.State === 'waiting' || row.State === 'energy')
  const canRetry = open && !active && !revoking && !task?.PendingHash && task?.Rows.some(row => row.State === 'failed')
  const canCreate = !!wallet.RouteID && (!network.Tron || !!wallet.Rental)
  const renewal = approval?.action === 'batch-renew' ? paidRental(approval.task) : undefined
  useLayoutEffect(() => {
    if (!renewal || !approval || busy) return
    if (task?.ID === approval.task.ID && task.Revision === approval.task.Revision && task.State === 'paused' &&
      lease?.Offset === renewal.Offset && lease.RentalHash === renewal.RentalHash) return
    setApproval(undefined)
    notify('任务进度或租单已变化，请重新核对', 'error')
  }, [task, approval, renewal, lease, busy, notify])
  async function reviewRenewal() {
    if (!task || !lease || !canRenew || locked) return
    if (task.State === 'paused') return approve('batch-renew')
    try {
      const paused = await command('batch-pause', { TaskID: task.ID, Revision: task.Revision, ...lease })
      if (!paused) return
      const current = paidRental(paused)
      if (paused.ID !== task.ID || paused.State !== 'paused' || paused.Revision !== task.Revision + 1 ||
          current?.Offset !== lease.Offset || current.RentalHash !== lease.RentalHash) {
        throw new Error('任务进度或租单已变化，请重新核对')
      }
      setApproval({ action: 'batch-renew', task: paused })
    } catch (err) {
      notify(errorText(err), 'error')
      void refresh()
    }
  }
  async function confirm(pin: string, feeLimit: string, autoRenew: boolean) {
    if (!approval) return
    const { action, task: reviewed } = approval
    if (action === 'batch-renew' && (!renewal || locked)) throw new Error('请检查钱包、链路和原租单后再试')
    try {
      await command(action, {
        TaskID: reviewed.ID, ...(action !== 'batch-stop' && { PIN: pin, Revision: reviewed.Revision, Amount: feeLimit }),
        ...renewal, ...(autoRenew && { AutoRenew: true }),
      })
    } catch (err) {
      if (renewal) void refresh()
      throw err
    }
  }
  const nameFilter = search.trim().toLowerCase()
  const matches = tasks?.filter(item => (!status || item.State === status) && item.Name.toLowerCase().includes(nameFilter))
  const content = <div className="batch-tasks" ref={panel} tabIndex={-1}
    onKeyDown={event => {
      if (covered || event.nativeEvent.isComposing || !event.ctrlKey || event.altKey || event.shiftKey || event.key.toLowerCase() !== 'f') return
      const field = panel.current?.querySelector<HTMLInputElement>('.batch-search')
      if (!field) return
      event.preventDefault()
      field.focus()
      field.select()
    }}>
    {error && <div role="alert" className="batch-line batch-error">{error}<button className="btn btn-secondary btn-small" onClick={refresh}>重新读取</button></div>}
    {!task ? <>
      <div className="batch-toolbar batch-line batch-list-tools">
        <input ref={taskSearch} className="batch-search" type="search" placeholder="搜索任务名称" aria-label="搜索任务名称"
          spellCheck={false} autoComplete="off" value={search} onChange={event => { setSearch(event.target.value); listOffset.current = 0 }} />
        <select className="desktop-select" aria-label="筛选任务状态" value={status}
          onChange={event => { setStatus(event.target.value); listOffset.current = 0 }}>
          <option value="">全部状态</option>
          {Object.entries(taskState).map(([value, label]) => <option key={value} value={value}>{label}</option>)}
        </select>
        {(search || status) && <button type="button" className="link-button" aria-label="清除任务筛选"
          onClick={() => { setSearch(''); setStatus(''); listOffset.current = 0; taskSearch.current?.focus() }}>清除筛选</button>}
        {matches && <span className="batch-meta">{matches.length} 个任务</span>}
        <div className="batch-line batch-list-actions">
          {network.Tron && <button className="btn btn-secondary btn-small" disabled={wallet.BatchBusy} onClick={() => setEditor('rental')}>租用设置</button>}
          <button className="btn btn-primary btn-small" disabled={!canCreate || !tasks} onClick={() => setEditor('create')}><Icon name="plus" size={13} />新建任务</button>
        </div>
      </div>
      {!canCreate && <p className="batch-hint">{!wallet.RouteID ? '请先绑定钱包链路。' : '请先在租用设置中填写每笔租金和服务商地址。'}</p>}
      <div className="batch-list-scroll wallet-scroll" ref={list} key={JSON.stringify([search, status])}>
        {matches?.length ? <TaskList tasks={matches} onSelect={id => {
          listOffset.current = list.current?.scrollTop || 0
          setSelected(id)
        }} /> : !error && <p className="batch-empty" role="status">{!tasks ? '正在读取任务…' : tasks.length ? '没有匹配的任务' : '该账户暂无转账任务'}</p>}
      </div>
    </> : <>
      <div className="batch-toolbar batch-overview wallet-scroll">
        <div className="batch-line batch-heading">
          <button className="link-button" aria-label="返回列表" title="返回列表" disabled={!!busy} onClick={() => setSelected('')}><Icon name="back" size={14} />返回列表</button>
          <b className="batch-title" title={task.Name}>{task.Name}</b>
          <span className="batch-status" data-state={task.State}>{taskState[task.State]}</span>
          <span className="batch-spacer" />
          <button className="link-button" disabled={!!busy || !canCreate} onClick={() => setEditor('copy')}><Icon name="copy" size={13} />复制任务</button>
          <button className="link-button" disabled={!!busy} onClick={() => void download(task)} title="导出完整收款地址、金额、备注和交易编号">导出 CSV</button>
        </div>
        <div className="batch-line batch-actions">
          {restore && <button className="btn btn-primary btn-small" disabled={!!busy} onClick={() => setEditor('restore')}>恢复任务租用设置</button>}
          {active && <button className="btn btn-secondary btn-small" disabled={!!busy} onClick={() => execute('batch-pause')}>暂停任务</button>}
          {canRenew && <button className={`btn ${active ? 'btn-secondary' : 'btn-primary'} btn-small`} disabled={locked} onClick={reviewRenewal}
            title={active ? '先暂停任务，再核对本笔补租金额' : undefined}>
            {active ? '重新租用' : '重租并继续'}</button>}
          {canStart && <button className={`btn ${canRenew ? 'btn-secondary' : 'btn-primary'} btn-small`} disabled={locked} onClick={() => approve('batch-start')}>
            {lease ? '仅等原租单' : task.State === 'draft' ? '核对并开始' : '继续任务'}</button>}
          {canRetry && <button className="btn btn-secondary btn-small" disabled={locked || task.Rows.some(row => row.State === 'energy')} onClick={() => approve('batch-retry')}>重试失败项</button>}
          {!active && task.PendingHash && <button className="btn btn-primary btn-small" disabled={!!busy || !online || revoking} onClick={() => execute('batch-check')}>
            {busy === 'batch-check' ? <BusyLabel>核验中</BusyLabel> : '核验原交易'}</button>}
          {reviewFees && <button className="btn btn-secondary btn-small" disabled={!!busy || !online} onClick={() => execute('batch-check')}>
            {busy === 'batch-check' ? <BusyLabel>核对中</BusyLabel> : '核对网络费'}</button>}
          {canStart && <button className="btn btn-secondary btn-small" disabled={!!busy || !online} onClick={() => execute('batch-estimate')}>
            {busy === 'batch-estimate' ? <BusyLabel>正在模拟</BusyLabel> : '估算费用'}</button>}
          {!active && !revoking && task.Contract && !task.PendingHash && task.State !== 'draft' &&
            <button className="btn btn-secondary btn-small" disabled={locked} onClick={() => approve('batch-revoke')}>撤销剩余授权</button>}
          {open && <button className="link-button batch-error batch-stop" disabled={!!busy} onClick={() => approve('batch-stop')}>终止任务</button>}
        </div>
        <div className="batch-line batch-meta">
          <span>{modes[task.Mode]}</span>
          {!network.Tron && <span>网络费预留 {task.FeeUsed || '0'} / {task.FeeLimit} {network.Native}</span>}
          {!!task.Tiers?.length && <span>{task.Tiers.length} 档能量</span>}
          {task.Mode === 'rent' && <span>首轮租金上限 {rentalBudget(task.RentalAmount, task.Rows.length)} TRX</span>}
          {active && task.AutoRenew && <span>新租单每笔可自动补租一次</span>}
          {active && !!task.Expires && <span>授权至 {time(task.Expires)}</span>}
          {checkingTron && lease && !!task.LeaseCheckUntil && task.LeaseCheckUntil > Date.now() &&
            <span>下次复查 {new Date(task.LeaseCheckUntil).toLocaleTimeString('zh-CN', { hour12: false })}</span>}
        </div>
        {network.Tron && <TronBatchFees task={task} />}
        {typeof estimate === 'string' ? (
          <p ref={estimateMessage} className="batch-hint batch-error" role="alert">本次估算失败　{estimate}</p>
        ) : estimate && (
          <p ref={estimateMessage} className="batch-hint" role="status">
            本次估算　{network.Tron ? '下一笔网络费上限 ' : `模拟 ${estimate.Count} 笔 · `}{estimate.Fee}
            {estimate.Energy > 0 && ` · 能量 ${estimate.Energy.toLocaleString('zh-CN')}`}　{estimate.Note}
          </p>
        )}
        {blocked && open && <p className="batch-caution">该付款地址还有待处理的转账任务，请先核对原任务。</p>}
        {checkingTron && !task.Message && task.PendingHash && <p className="batch-hint" role="status">
          {task.Rows.some(row => row.RentalHash === task.PendingHash) ? '正在核实租金回执，确认后自动检查能量。' : '正在核实 USDT 转账回执，确认后自动更新进度。'}
        </p>}
        {checkingTron && !task.Message && lease && <p className="batch-hint" role="status">
          第 {lease.Offset + 1} 笔正在核验能量和委托。{task.RenewalPending ? '正在复查是否需要补租。' : '授权有效期内继续等待原租单。'}
        </p>}
        {restore && <p className="batch-caution">已付租单与当前租用设置不匹配，继续任务前请先恢复原设置。</p>}
        {!restore && canStart && task.State === 'paused' && lease &&
          <p className="batch-hint" role="status">第 {lease.Offset + 1} 笔租金已付。重租时先核验原租单，能量仍不足才另付一次租金。</p>}
        {!active && !online && (open || reviewFees) && <p className="batch-caution">请恢复创建任务时绑定的链路。</p>}
        {open && !active && online && !wallet.PINSet && <p className="batch-caution">{network.Tron ? '执行转账前请先设置支付 PIN。' : '请先设置支付 PIN。'}</p>}
        {task.Message && <p className="batch-caution" role="status">
          {network.Tron && task.State === 'paused' && !task.PendingHash && '上次暂停原因　'}{task.Message}
          {network.Tron && canStart && online && !busy && !estimate && task.Message === '代币合约模拟执行失败' &&
            '。可点击“估算费用”复查下一笔待付明细。'}
        </p>}
        {!active && task.PendingHash && <Hash label={task.PendingExpired ? '签名已过期' : '待核实'} hash={task.PendingHash} onHistory={onHistory} />}
        {task.RevokeHash && <Hash label="撤销授权" hash={task.RevokeHash} onHistory={onHistory} />}
      </div>
      <BatchItems key={task.ID} task={task} busy={busy} onHistory={onHistory}
        onResources={canReview && online ? index => execute('batch-resources', { Offset: index }) : undefined} />
    </>}
  </div>
  return <>
    <div className="batch-layer" hidden={covered}>
      <Modal title="转账任务" className="batch-window" width={900}
        subtitle={`${wallet.Open.Name} · 账户 ${wallet.Number} · ${networkTitle(network)} · USDT`}
        onClose={onClose} dismissible={!busy} closeDisabled={!!busy}>
        {content}
      </Modal>
    </div>
    {(editor === 'rental' || editor === 'restore') && <RentalSettings wallet={wallet} request={request}
      restore={editor === 'restore' ? restore : undefined} onUpdate={onUpdate} onClose={() => setEditor(undefined)} />}
    {(editor === 'create' || editor === 'copy') && <BatchEditor wallet={wallet} network={network} source={editor === 'copy' ? task : undefined}
      onSave={async (draft: BatchDraft) => { await command('batch-create', draft) }} onClose={() => setEditor(undefined)} />}
    {approval && <BatchApproval task={approval.task} network={network} action={approval.action} onClose={() => setApproval(undefined)}
      onConfirm={confirm} />}
  </>
}
