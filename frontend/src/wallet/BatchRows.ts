import type { RentalTier } from './useWallet'
import { amountUnits as units, hasAddressFormat } from './paymentInput'

export type BatchMode = 'rent' | 'direct' | 'contract'
export interface Recipient {
  To: string
  Amount: string
  Note: string
}
export interface BatchRow extends Recipient {
  State: 'waiting' | 'renting' | 'energy' | 'sending' | 'checking' | 'unknown' | 'failed' | 'confirmed'
  Message: string
  Hash: string
  RentalHash: string
  PreviousRentalHashes?: string[]
  RentalPaidAt?: number
  RentalAddress?: string
  RentalAmount?: string
  ApprovalHash: string
  Fee: string
  RentalFee?: string
  TransferFee?: string
  Resources?: {
    EnergyTotal: number
    EnergyUsed: number
    OriginEnergy: number
    EnergyFee: string
    BandwidthFee: string
  }
  Attempts: number
}
export interface BatchTask {
  ID: string
  Name: string
  From: string
  Network: string
  Mode: BatchMode
  Contract: string
  State: 'draft' | 'queued' | 'running' | 'paused' | 'partial' | 'completed' | 'stopped'
  Total: string
  FeeLimit: string
  FeeUsed: string
  FeePaid?: string
  FeeReserved?: string
  RentalPaid?: string
  FeeReview?: boolean
  Message: string
  Tiers?: RentalTier[]
  RentalAddress: string
  RentalAmount: string
  RouteID: string
  Created: number
  Revision: number
  Expires: number
  LeaseCheckUntil?: number
  RenewalPending?: boolean
  AutoRenew?: boolean
  PendingHash: string
  PendingRows?: number[]
  PendingExpired?: boolean
  PendingKind: string
  RevokeHash: string
  Rows: BatchRow[]
}

export const rowStates = {
  waiting: '待执行', renting: '支付租金', energy: '等待能量', sending: '转账中', checking: '确认中',
  confirmed: '已确认', unknown: '待核实', failed: '失败', rented: '租金已付', expired: '已过期',
}
export const modes = { rent: '逐笔租能量', direct: '逐笔转账', contract: '合约分发' }
export const batchLimit = 1000

function decimal(amount: bigint, decimals: number) {
  const text = amount.toString().padStart(decimals + 1, '0')
  const fraction = text.slice(-decimals).replace(/0+$/, '')
  return text.slice(0, -decimals) + (fraction ? '.' + fraction : '')
}
export function totalAmount(rows: Recipient[]) {
  return decimal(rows.reduce((sum, row) => sum + units(row.Amount, 18), 0n), 18)
}
export function rentalBudget(amount: string, count: number) {
  return decimal(units(amount, 6) * BigInt(count), 6)
}
// A row describes the latest attempt. Its transfer fee already includes energy and bandwidth.
export function attemptCost(row: BatchRow, rent?: string) {
  if (!row.Hash || !rent || !row.RentalFee || !row.TransferFee) return
  return decimal(units(rent, 6) + units(row.RentalFee, 6) + units(row.TransferFee, 6), 6)
}

export function maximumRent(tiers: RentalTier[] | undefined, fallback: string) {
  if (!tiers?.length) return fallback
  return tiers.reduce((max, tier) => units(tier.Amount, 6) > units(max, 6) ? tier.Amount : max, '0')
}

// Older fixed-price tasks stored the recipient and rent on the task itself.
export function signedRental(task: BatchTask, row: BatchRow) {
  if (!row.RentalHash) return undefined
  if (row.RentalAddress && row.RentalAmount) return { Address: row.RentalAddress, Amount: row.RentalAmount }
  if (!task.Tiers?.length && task.RentalAddress) return { Address: task.RentalAddress, Amount: task.RentalAmount }
}

// Reject shifted fields instead of silently charging an amount from another column.
function columns(line: string) {
  const separator = line.includes('\t') ? '\t' : ','
  const fields: string[] = []
  let quoted = false, text = '', closed = false
  for (let i = 0; i < line.length; i++) {
    const char = line[i]
    if (quoted) {
      if (char !== '"') text += char
      else if (line[i + 1] === '"') { text += '"'; i++ }
      else { quoted = false; closed = true }
    } else if (char === separator) {
      fields.push(text.trim())
      text = ''
      closed = false
    } else if (char === '"' && !text.trim() && !closed) {
      quoted = true
    } else if (char === '"' || (closed && char.trim())) {
      throw new Error('引号格式有误')
    } else text += char
  }
  if (quoted) throw new Error('引号未闭合，请将每笔明细放在同一行')
  fields.push(text.trim())
  if (fields.length > 3) throw new Error('请按地址、金额、备注三列填写')
  return fields
}

export function batchFeeError(value: string, tron: boolean, used = '0') {
  const decimals = tron ? 6 : 18
  const amount = units(value.trim(), decimals)
  if (!amount || amount >= 2n ** 256n) return `网络费上限须大于零且在有效范围内，最多 ${decimals} 位小数`
  if (amount <= units(used, decimals)) return '新的网络费上限须高于已占用的预算'
  return ''
}

export type BatchIssue = { message: string; line?: number }

export function parseRecipients(text: string, uniform: string | null, tron: boolean) {
  const rows: Recipient[] = []
  const linesByRow: number[] = []
  const errors: BatchIssue[] = []
  const seen = new Map<string, number>()
  const duplicates: BatchIssue[] = []
  const decimals = tron ? 6 : 18
  const validAmount = (value: string) => {
    const amount = units(value, decimals)
    return amount > 0n && amount < 2n ** 256n
  }
  const amountError = `金额须大于零且在代币范围内，最多 ${decimals} 位小数`
  if (uniform !== null && !validAmount(uniform.trim())) errors.push({ message: '统一' + amountError })
  let first = true
  let headerWidth = 0
  if (text.length > 4 * 1024 * 1024) return { rows, linesByRow, errors: [{ message: '清单过大，请拆分任务' }], duplicates, total: '0' }
  const lines = text.replace(/^\uFEFF/, '').split(/\r\n?|\n/)
  for (const [index, line] of lines.entries()) {
    if (!line.trim()) continue
    const number = index + 1
    try {
      const [To, amount = '', Note = ''] = columns(line)
      const header = first && /^(?:收款地址|地址|to|address|recipient|recipient address)$/i.test(To)
      first = false
      if (header) {
        const amountLabel = /^(?:金额|转账金额|付款金额|amount|value)(?:\s*(?:USDT|\(USDT\)|（USDT）))?$|^USDT$/i
        const noteLabel = /^(?:备注(?:（选填）|\(选填\))?|notes?|memo|remarks?|comments?)$/i
        if (((amount || Note) && !amountLabel.test(amount)) || (Note && !noteLabel.test(Note))) {
          throw new Error('请按收款地址、金额、备注（选填）的顺序填写表头')
        }
        headerWidth = Note ? 3 : amount ? 2 : 1
        continue
      }
      if (headerWidth && ((headerWidth < 2 && amount) || (headerWidth < 3 && Note))) {
        throw new Error('明细超出表头列数，请核对金额和备注，金额中请勿用逗号')
      }
      // An unquoted comma can split either 1,234.56 or 1.234,56 across two fields.
      if (uniform === null && !line.includes('\t') && /,\s*\d+(?:\.\d{3})?\s*,\s*\d+(?:\.\d+)?\s*$/.test(line)) {
        throw new Error('金额请用小数点并去掉千分位逗号，纯数字备注请用双引号括起')
      }
      if (rows.length >= batchLimit) throw new Error(`单个任务最多 ${batchLimit} 笔`)
      if (!hasAddressFormat(To, tron)) throw new Error(`请核对 ${tron ? 'TRON' : 'BSC'} 收款地址`)
      if (uniform === null && !validAmount(amount)) throw new Error(amountError)
      if (Array.from(Note).length > 160) throw new Error('备注不得超过 160 个字符')
      const key = tron ? To : To.toLowerCase()
      const original = seen.get(key)
      if (original) duplicates.push({ line: number, message: `第 ${number} 行和第 ${original} 行` })
      else seen.set(key, number)
      linesByRow.push(number)
      rows.push({ To, Amount: uniform === null ? amount : uniform.trim(), Note })
    } catch (err) {
      errors.push({ line: number, message: `第 ${number} 行 · ${err instanceof Error ? err.message : '格式错误'}` })
      if (errors.length === 3 || rows.length >= batchLimit) break
    }
  }
  return { rows, linesByRow, errors, duplicates, total: totalAmount(rows) }
}

export function csvRow(values: Array<string | number>) {
  return values.map(value => '"' + String(value ?? '').replace(/"/g, '""') + '"').join(',')
}

export function rowState(task: BatchTask, row: BatchRow) {
  const paused = task.State !== 'running' && task.State !== 'queued'
  if (paused && task.PendingHash && [row.Hash, row.RentalHash, row.ApprovalHash].includes(task.PendingHash)) {
    return task.PendingExpired ? 'expired' : 'unknown'
  }
  if (paused && row.State === 'energy') return 'rented'
  return row.State
}

export function exportResult(task: BatchTask) {
  const header = ['序号', '收款地址', '金额 USDT', '备注', '状态', '租金地址', '签名租金 TRX', '租金交易', '转账交易', '授权交易', '最近一次费用估算', '处理次数', '说明']
  const hasHistory = task.Rows.some(row => row.PreviousRentalHashes?.length)
  if (hasHistory) header.push('历史租金交易')
  // Protect the CSV when a spreadsheet interprets untrusted notes as formulas.
  const plain = (value: string) => /^[\s\uFEFF]*[=+@-]/.test(value) ? "'" + value : value
  const rows = task.Rows.map((row, i) => {
    const rent = signedRental(task, row)
    return csvRow([
      i + 1, row.To, row.Amount, plain(row.Note || ''), rowStates[rowState(task, row)] || row.State,
      rent?.Address || '', rent?.Amount || '', row.RentalHash, row.Hash, row.ApprovalHash, row.Fee,
      row.Attempts || 0, plain(row.Message || ''),
      ...(hasHistory ? [plain(row.PreviousRentalHashes?.join(' ') || '')] : []),
    ])
  })
  return '\uFEFF' + [csvRow(header), ...rows].join('\r\n')
}
