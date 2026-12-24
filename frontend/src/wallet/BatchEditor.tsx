import { useMemo, useRef, useState } from 'react'
import { Modal } from '../components/Modal'
import { Icon } from '../icons'
import { BusyLabel } from './PaymentFlow'
import { batchFeeError, batchLimit, csvRow, modes, parseRecipients, maximumRent, type BatchIssue, type BatchMode, type BatchTask, type Recipient } from './BatchRows'
import { BatchRental, tronFeeHint } from './BatchRental'
import { readBatchFile } from './BatchWorkbook'
import { errorText, networkTitle, type Network, type WalletView } from './useWallet'
import './batch-forms.css'

export interface BatchDraft {
  Name: string
  Batch: { Mode: BatchMode; Contract: string; FeeLimit: string; Rows: Recipient[] }
}

interface EditorProps {
  wallet: WalletView
  network: Network
  source?: BatchTask
  onSave: (draft: BatchDraft) => Promise<void>
  onClose: () => void
}

export function BatchEditor({ wallet, network, source, onSave, onClose }: EditorProps) {
  const [name, setName] = useState(source ? source.Name.slice(0, 77) + ' 副本' : '')
  const [mode, setMode] = useState<BatchMode>(source?.Mode || (network.Tron ? 'rent' : 'direct'))
  const [contract, setContract] = useState(source?.Contract || '')
  const [limit, setLimit] = useState(source?.FeeLimit || '')
  const [text, setText] = useState(() => source?.Rows.map(row => csvRow([row.To, row.Amount, row.Note])).join('\n') || '')
  const [unified, setUnified] = useState(false)
  const [amount, setAmount] = useState('')
  const [duplicatesAccepted, setDuplicatesAccepted] = useState(false)
  const [duplicateIndex, setDuplicateIndex] = useState(0)
  const [busy, setBusy] = useState<'reading' | 'saving' | null>(null)
  const [error, setError] = useState<BatchIssue>()
  const [readError, setReadError] = useState('')
  const fileInput = useRef<HTMLInputElement>(null)
  const limitInput = useRef<HTMLInputElement>(null)
  const listInput = useRef<HTMLTextAreaElement>(null)
  const duplicateCheck = useRef<HTMLInputElement>(null)
  const issue = useRef<HTMLDivElement>(null)
  const sharedAmount = unified ? amount : null
  const result = useMemo(() => parseRecipients(text, sharedAmount, network.Tron), [text, sharedAmount, network.Tron])
  const { rows, linesByRow, total, errors, duplicates } = result
  const hasErrors = !!readError || !!errors.length
  const checkDuplicates = !!duplicates.length && !duplicatesAccepted
  const blocked = busy !== null || hasErrors || !rows.length || checkDuplicates
  function replaceText(next: string) {
    setReadError('')
    setDuplicatesAccepted(false)
    setDuplicateIndex(0)
    setText(next)
  }
  function selectLine(line: number) {
    const input = listInput.current
    if (!input) return
    // The textarea normalizes imported CRLF to LF. Keep blank lines and the header in the count.
    const value = input.value
    let start = 0
    for (let index = 1; index < line; index++) start = value.indexOf('\n', start) + 1
    const end = value.indexOf('\n', start)
    input.focus()
    input.setSelectionRange(start, end < 0 ? value.length : end)
    input.scrollTop = (line - 1) * parseFloat(getComputedStyle(input).lineHeight) - input.clientHeight / 2
    input.scrollLeft = 0
  }
  function lineLink({ message, line }: BatchIssue, label = message) {
    return line ? <button type="button" className="batch-line-link" disabled={!!busy} aria-controls="batch-text" title={`定位第 ${line} 行`}
      onClick={() => selectLine(line)}>{label}</button> : message
  }
  async function load(file: File) {
    if (busy) return
    setBusy('reading')
    try {
      replaceText(await readBatchFile(file))
    } catch (err) {
      setReadError(errorText(err))
    } finally {
      setBusy(null)
    }
  }
  async function save() {
    if (blocked) return
    const invalidFee = batchFeeError(limit, network.Tron)
    if (invalidFee) {
      setError({ message: invalidFee })
      limitInput.current?.select()
      return
    }
    setBusy('saving')
    try {
      await onSave({
        Name: name.trim(),
        Batch: { Mode: mode, Contract: mode === 'contract' ? contract.trim() : '', FeeLimit: limit.trim(), Rows: rows },
      })
    } catch (err) {
      // The wallet numbers the submitted rows, excluding the header and blank lines.
      const message = errorText(err)
      const index = /^第 (\d+) 行/.exec(message)
      const line = index && linesByRow[Number(index[1]) - 1]
      setError(index && line ? { line, message: message.replace(index[0], `第 ${line} 行`) } : { message })
      setBusy(null)
    }
  }
  const rental = wallet.Rental
  return <Modal title={source ? '复制转账任务' : '新建转账任务'} width={760} className="batch-dialog batch-editor"
    subtitle={`${wallet.Open.Name} · 账户 ${wallet.Number} · ${networkTitle(network)} · USDT`}
    closeDisabled={!!busy} dismissible={!busy} onClose={() => { if (!busy) onClose() }}
    footer={<>
      {error && <div className="wizard-error" role="alert">{lineLink(error)}</div>}
      <div className="batch-draft-total" role="status" aria-atomic="true">
        {hasErrors ? <button type="button" className="batch-line-link" onClick={() => issue.current?.focus()}>核对清单错误</button> : <>
          <span>共 {rows.length} 笔</span><strong>{total} USDT</strong>
          {checkDuplicates && <button type="button" className="batch-line-link batch-caution" onClick={() => duplicateCheck.current?.focus()}>核对 {duplicates.length} 笔重复地址</button>}
        </>}
      </div>
      <button type="button" className="btn btn-secondary" disabled={!!busy} onClick={onClose}>取消</button>
      <button type="submit" form="batch-draft" className="btn btn-primary" disabled={blocked}>
        {busy === 'saving' ? <BusyLabel>正在保存</BusyLabel> : '保存草稿'}
      </button>
    </>}>
    <form className="wallet-form" id="batch-draft" autoComplete="off" onChange={() => setError(undefined)} onSubmit={event => { event.preventDefault(); void save() }}>
      {source && <p className="batch-caution">副本包含原任务的全部收款人，含已付款明细。请核对后再保存。</p>}
      <div className="batch-draft-fields">
        <label>任务名称<input autoFocus required maxLength={80} disabled={!!busy} value={name} onChange={e => setName(e.target.value)} placeholder="例如，十二月结算" /></label>
        {network.Tron ? <label>执行方式<input value={modes.rent} readOnly /></label> :
          <label>执行方式<select disabled={!!busy} value={mode} onChange={e => setMode(e.target.value as BatchMode)}>
            <option value="direct">{modes.direct}</option><option value="contract">{modes.contract}</option>
          </select></label>}
        <label>网络费累计上限（{network.Native}）
          <input ref={limitInput} inputMode="decimal" required maxLength={90} disabled={!!busy} value={limit}
            placeholder={network.Tron ? '不含租金' : mode === 'contract' ? '含授权和转账费用' : '全部转账的网络费'} onChange={e => setLimit(e.target.value)} />
        </label>
      </div>
      {mode === 'contract' && <label>山水分发合约地址
        <input value={contract} onChange={e => setContract(e.target.value)} disabled={!!busy} required spellCheck={false} placeholder="已部署的分发合约地址 0x…" />
        <span>合约分发需要代币授权，同组收款信息可在同一笔公开交易中查看。</span>
      </label>}
      <div className="batch-source">
        <div className="batch-line">
          <label htmlFor="batch-text">收款清单</label>
          <button type="button" className="btn btn-secondary btn-small" disabled={!!busy} onClick={() => fileInput.current?.click()}>
            <Icon name="import" size={13} />{busy === 'reading' ? '读取中…' : text ? '重新导入文件' : '导入文件'}
          </button>
          <input ref={fileInput} aria-label="导入收款清单" type="file" hidden accept=".csv,.tsv,.txt,.xlsx" onChange={event => {
            const selected = event.currentTarget.files?.[0]
            event.currentTarget.value = ''
            if (selected) void load(selected)
          }} />
        </div>
        <textarea ref={listInput} id="batch-text" className="wallet-scroll" spellCheck={false} value={text} disabled={!!busy} required rows={6} dir="ltr" wrap="off"
          aria-invalid={!!errors.length} aria-describedby={errors.length ? 'batch-row-errors' : undefined}
          placeholder={'收款地址,金额,备注（选填）\n可直接粘贴 Excel 的多行数据'} onChange={e => replaceText(e.target.value)} />
        <span className="desktop-muted">每行一笔，最多 {batchLimit} 笔。支持单工作表 XLSX 和 UTF-8 CSV、TSV、TXT。</span>
      </div>
      <div className="batch-line">
        <label className="wallet-rent-auto"><input type="checkbox" disabled={!!busy} checked={unified} onChange={e => {
          setUnified(e.target.checked)
          setDuplicatesAccepted(false)
          setDuplicateIndex(0)
        }} />统一金额</label>
        {unified && <input autoFocus className="batch-uniform" aria-label="每笔 USDT 金额" value={amount} required disabled={!!busy} inputMode="decimal" placeholder="每个地址的 USDT 金额"
          onChange={e => { setAmount(e.target.value); setDuplicatesAccepted(false) }} />}
        {unified && <span className="batch-caution">将覆盖清单中的原金额</span>}
      </div>
      {readError ? <div ref={issue} className="wizard-error" role="alert" tabIndex={-1}>
        {readError}
        {text && <button type="button" className="btn btn-secondary btn-small" disabled={!!busy} onClick={() => setReadError('')}>沿用原清单</button>}
      </div> : errors.length > 0 && <div ref={issue} className="wizard-error" id="batch-row-errors" role="alert" tabIndex={-1}>
        {errors.map(error => <div key={error.message}>{lineLink(error)}</div>)}
      </div>}
      {!hasErrors && duplicates.length > 0 && <div className="batch-duplicates batch-caution">
        <label className="wallet-rent-auto batch-caution"><input type="checkbox" ref={duplicateCheck} checked={duplicatesAccepted} disabled={!!busy} onChange={e => setDuplicatesAccepted(e.target.checked)} />
          <span>有 {duplicates.length} 笔地址重复，确认保留并逐笔支付</span>
        </label>
        {duplicates.length > 1 && <select aria-label="选择重复行" disabled={!!busy} value={duplicateIndex}
          onChange={event => setDuplicateIndex(Number(event.target.value))}>
          {duplicates.map(({ message, line }, index) => <option key={line} value={index}>{message}</option>)}
        </select>}
        {lineLink(duplicates[duplicateIndex], duplicates.length > 1 ? '定位重复行' : undefined)}
      </div>}
      {network.Tron && (rental ? <BatchRental tiers={rental.Tiers} address={rental.Address}
        maxRent={maximumRent(rental.Tiers, rental.Amount)} count={hasErrors || !rows.length ? undefined : rows.length} label="首轮租金上限" />
        : <p className="batch-caution">请先在波场资源中设置租金地址和金额。</p>)}
      {network.Tron && <p className="desktop-muted">{tronFeeHint}</p>}
    </form>
  </Modal>
}
