import { Icon } from '../icons'
import { amountUnits, hasAddressFormat } from './paymentInput'
import { PINField } from './PaymentPIN'
import type { QuickView } from './QuickSettings'
import type { Asset, Network } from './useWallet'
import './quick.css'

// This is a local eligibility hint. The wallet checks actual fees and rental
// limits after submission and again when signing.
export function quickPaymentStatus(quick: QuickView, network: Network, asset: Asset, to: string, amount: string, blocked: string) {
  const supported = !!quick?.Supported && !!asset.Contract && asset.Contract === network.Assets[1]?.Contract && asset.Symbol === 'USDT'
  const active = supported && quick.Active
  const value = amountUnits(amount, asset.Decimals)
  const addressValid = hasAddressFormat(to, network.Tron)
  let reason = blocked
  if (active && !reason) {
    const match = (address: string) => network.Tron ? address === to : address.toLowerCase() === to.toLowerCase()
    if (quick.Limits.TrustedOnly && addressValid && !quick.Contacts?.some(row => row.Trusted && match(row.Address))) {
      reason = '该收款人未获免密授权'
    } else if (value > amountUnits(quick.Limits.Single, asset.Decimals)) {
      reason = `超过单笔免密上限 ${quick.Limits.Single} USDT`
    } else if (value > amountUnits(quick.Remaining, asset.Decimals)) {
      reason = `今日剩余免密额度仅 ${quick.Remaining} USDT`
    }
  }
  const invalid = !addressValid ? 'address' : !value ? 'amount' : undefined
  const needsPIN = !active || !!reason
  return { supported, active, invalid, allowed: !invalid && !needsPIN, reason, needsPIN }
}

export function PaymentAccess({ quick, status, onOpen, autoFocus, pin, onPIN }: {
  quick: QuickView
  status: ReturnType<typeof quickPaymentStatus>
  onOpen?: () => void
  autoFocus: boolean
  pin: string
  onPIN: (pin: string) => void
}) {
  const { active, allowed, reason, needsPIN } = status
  const settings = onOpen && (
    <button type="button" className="payment-link" onClick={onOpen}>
      {active ? '管理免密' : '开启免密'}
    </button>
  )
  if (needsPIN) return (
    <div className="payment-access">
      <PINField autoFocus={autoFocus} value={pin} onChange={onPIN} />
      {settings}
      {reason && <small role="status">{reason}</small>}
    </div>
  )
  return (
    <div className="quick-payment-option" data-active={allowed}>
      <Icon name={allowed ? 'check' : 'shield'} size={16} />
      <div role="status" aria-atomic="true">
        <strong>{allowed ? '本次转账无需密码' : '免密已开启'}</strong>
        <small>今日剩余 {quick.Remaining} USDT</small>
      </div>
      {settings}
    </div>
  )
}
