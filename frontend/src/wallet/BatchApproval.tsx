import { memo, useLayoutEffect, useMemo, useRef, useState, type KeyboardEvent } from 'react'
import { Modal } from '../components/Modal'
import { batchFeeError, modes, rentalBudget, totalAmount, type BatchRow, type BatchTask } from './BatchRows'
import { BatchRental, TronBatchFees, tronFeeHint } from './BatchRental'
import { BusyLabel } from './PaymentFlow'
import { PINField } from './PaymentPIN'
import { errorText, networkTitle, type Network } from './useWallet'
import './batch-forms.css'

export type BatchAction = 'batch-start' | 'batch-renew' | 'batch-retry' | 'batch-revoke' | 'batch-stop'
interface Props {
  action: BatchAction
  task: BatchTask
  network: Network
  onConfirm: (pin: string, feeLimit: string, autoRenew: boolean) => Promise<void>
  onClose: () => void
}
const captions = {
  'batch-start': '确认并执行', 'batch-renew': '重租并继续', 'batch-retry': '重试失败项', 'batch-revoke': '撤销剩余授权', 'batch-stop': '终止任务',
}

// Keep the reviewed rows stable while editing the fee limit and PIN.
const ApprovalRows = memo(function ApprovalRows({ rows }: { rows: (BatchRow & { number: number })[] }) {
  return <div className="batch-review wallet-scroll" tabIndex={0} role="region" aria-label="授权清单滚动区">
    <table className="desktop-table" aria-label="本次授权清单">
      <thead><tr><th>序号</th><th>收款地址及备注</th><th>金额 USDT</th></tr></thead>
      <tbody>{rows.map(row => <tr key={row.number}>
        <td>{row.number}</td>
        <td><code className="selectable-text" dir="ltr">{row.To}</code>{row.Note && <small>{row.Note}</small>}</td>
        <td>{row.Amount}</td>
      </tr>)}</tbody>
    </table>
  </div>
})

export function BatchApproval({ task, action, network, onConfirm, onClose }: Props) {
  const [pin, setPin] = useState('')
  const [feeLimit, setFeeLimit] = useState(task.FeeLimit)
  const [autoRenew, setAutoRenew] = useState(false)
  const [error, setError] = useState('')
  const [submitting, setSubmitting] = useState(false)
  const form = useRef<HTMLFormElement>(null)
  const limitInput = useRef<HTMLInputElement>(null)
  const inFlight = useRef(false)
  const retry = action === 'batch-retry'
  const stop = action === 'batch-stop'
  const revoke = action === 'batch-revoke'
  const rows = useMemo(() => task.Rows.map((row, i) => ({ ...row, number: i + 1 })).filter(row =>
    retry ? row.State === 'failed' : row.State !== 'confirmed' && row.State !== 'failed'), [task.Rows, retry])
  const total = useMemo(() => totalAmount(rows), [rows])
  const paid = rows.find(row => row.State === 'energy' && row.RentalHash)
  const renewal = action === 'batch-renew' ? paid : undefined
  const newRents = rows.filter(row => retry || (row.State === 'waiting' && !row.RentalHash)).length
  const rentCount = newRents + (renewal ? 1 : 0)
  const maxRent = task.Mode === 'rent' ? rentalBudget(task.RentalAmount, rentCount + (autoRenew ? newRents : 0)) : ''
  const ready = stop || (pin.length === 6 && !!feeLimit.trim())
  const invalidFee = stop ? '' : batchFeeError(feeLimit, network.Tron, task.FeeReview ? task.FeePaid : task.FeeUsed)

  useLayoutEffect(() => {
    const clear = () => setPin('')
    window.addEventListener('blur', clear)
    return () => window.removeEventListener('blur', clear)
  }, [])
  useLayoutEffect(() => {
    if (!error) return
    if (invalidFee) limitInput.current?.select()
    else form.current?.querySelector<HTMLInputElement>('.wallet-pin')?.focus()
  }, [error, invalidFee])

  function enter(event: KeyboardEvent<HTMLFormElement>) {
    if (event.key !== 'Enter' || !(event.target instanceof HTMLInputElement)) return
    if (event.nativeEvent.isComposing || event.keyCode === 229) return
    event.preventDefault()
    if (event.repeat || event.ctrlKey || event.altKey || event.metaKey || event.shiftKey) return
    if (invalidFee) setError(invalidFee)
    else if (event.target.type === 'password') event.currentTarget.requestSubmit()
    else event.currentTarget.querySelector<HTMLInputElement>('.wallet-pin')?.focus()
  }
  async function confirm() {
    if (!ready || inFlight.current) return
    if (invalidFee) {
      setError(invalidFee)
      return
    }
    inFlight.current = true
    setSubmitting(true)
    setPin('')
    setError('')
    try {
      await onConfirm(pin, feeLimit.trim(), autoRenew)
    } catch (err) {
      inFlight.current = false
      setError(errorText(err))
      setSubmitting(false)
    }
  }
  return <Modal title={captions[action]} subtitle={task.Name} width={stop ? 440 : 760}
    className={stop ? 'batch-dialog' : 'batch-dialog batch-approval'}
    dismissible={!submitting} closeDisabled={submitting} onClose={() => { if (!submitting) onClose() }}
    footer={<>
      <button className="btn btn-secondary" type="button" onClick={onClose} disabled={submitting}>取消</button>
      <button type="submit" className={stop ? 'btn btn-danger' : 'btn btn-primary'} form="batch-approve" disabled={submitting || !ready}>
        {submitting ? <BusyLabel>正在处理</BusyLabel> : captions[action]}
      </button>
    </>}>
    <form ref={form} className="wallet-form" id="batch-approve" autoComplete="off" onKeyDown={enter}
      onChange={() => setError('')} onSubmit={event => { event.preventDefault(); void confirm() }}>
      {stop ? <p>终止后，本任务中尚未签名的明细将停止执行。已签名的交易仍可能上链，相关记录会保留。</p> : <>
        <div className="batch-approval-title">
          {!revoke && <strong>{retry ? '本次仅重试' : '本次待付'} {rows.length} 笔 · <span>{total} USDT</span></strong>}
          <span>{networkTitle(network)} · {modes[task.Mode]}{maxRent && ` · 租金最多 ${maxRent} TRX`}</span>
          {retry && network.Tron && <p className="batch-caution">重试失败项会为每笔重新支付租金。</p>}
          {renewal && <p className="batch-caution">第 {renewal.number} 笔优先沿用原租单。能量仍不足时立即补租一次，最多 {task.RentalAmount} TRX，可能重复支付租金。</p>}
        </div>
        <div className="batch-approval-scroll wallet-scroll">
          <div className="batch-details">
            <span>付款地址　<code className="selectable-text" dir="ltr">{task.From}</code></span>
            {task.Contract && <span>分发合约　<code className="selectable-text" dir="ltr">{task.Contract}</code></span>}
          </div>
          {revoke ? <p>将此账户对该分发合约的 USDT 剩余额度设为零。请确认其他任务无需使用此额度。</p> : <>
            <ApprovalRows rows={rows} />
            {task.Mode === 'contract' && <p>本次授权包括所需的 USDT 合约授权和分发。同组收款清单会在链上公开。</p>}
          </>}
          <div className="batch-details">
            {network.Tron ? <TronBatchFees task={task} approval /> :
              <span>网络费已预留 {task.FeeUsed || '0'} / {task.FeeLimit} {network.Native}</span>}
            {task.Mode === 'rent' && <BatchRental tiers={task.Tiers} address={task.RentalAddress}
              maxRent={task.RentalAmount} count={rentCount} label={autoRenew ? '本次基础租金上限' : '本次租金上限'} />}
            {renewal && <>
              {!!renewal.RentalPaidAt && <span>原租金签名时间　{new Date(renewal.RentalPaidAt).toLocaleString('zh-CN', { hour12: false })}</span>}
              <span>原租金交易　<code className="selectable-text" dir="ltr">{renewal.RentalHash}</code></span>
            </>}
            {action === 'batch-start' && paid && <span>第 {paid.number} 笔仅等原租单，能量核验通过后继续付款。</span>}
            {task.Mode === 'rent' && newRents > 0 && <>
              <label className="wallet-rent-auto">
                <input type="checkbox" checked={autoRenew} disabled={submitting} onChange={event => {
                  setAutoRenew(event.target.checked)
                  setPin('')
                }} />
                <span>{paid ? '后续' : '本次'} {newRents} 笔新租单允许自动补租，每笔最多一次，额外上限 {rentalBudget(task.RentalAmount, newRents)} TRX</span>
              </label>
              {autoRenew && <strong className="batch-caution" role="status">本次租金合计上限 {maxRent} TRX。等待 3 分钟或委托已撤回时复查，能量仍不足才补租。</strong>}
            </>}
          </div>
          {!revoke && <p className="desktop-muted">本次授权有效期 30 分钟，含排队时间。{network.Tron ? tronFeeHint : '网络费按签名上限预留，实际扣费以回执为准。'}</p>}
        </div>
        <div className="batch-approval-fields">
          <label>网络费累计上限（{network.Native}）
            <input ref={limitInput} inputMode="decimal" value={feeLimit} required disabled={submitting} onChange={e => { setFeeLimit(e.target.value); setPin('') }} />
          </label>
          <PINField autoFocus value={pin} onChange={setPin} disabled={submitting} />
        </div>
      </>}
      {error && <div className="wizard-error" role="alert">{error}</div>}
    </form>
  </Modal>
}
