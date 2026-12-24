import { useState } from 'react'
import { Modal } from '../components/Modal'
import { useNotice } from '../components/Toast'
import { errorText, type RentalPreset, type RentalTier, type Request, type WalletView } from './useWallet'

type Props = {
  wallet: WalletView
  request: Request
  onClose: () => void
  onUpdate: (v: WalletView) => void
  restore?: RentalPreset
}
const scope = (v: WalletView) => ({ ID: v.Open.ID, Number: v.Number, Network: v.Network })

export function RentalSettings({ wallet, request, onClose, onUpdate, restore }: Props) {
  const notify = useNotice()
  const preset = restore ?? wallet.Rental
  const [address, setAddress] = useState(preset?.Address || '')
  const [amount, setAmount] = useState(preset?.Amount || '')
  const [auto, setAuto] = useState(!!preset?.Auto)
  const [tiers, setTiers] = useState<RentalTier[]>(preset?.Tiers || [])
  const [busy, setBusy] = useState(false)
  const readOnly = busy || !!restore
  const [account] = useState(() => scope(wallet))
  function editTier(index: number, change: Partial<RentalTier>) {
    setTiers(previous => previous.map((tier, i) => i === index ? { ...tier, ...change } : tier))
  }
  async function save(remove: boolean) {
    if (busy) return
    setBusy(true)
    try {
      const v = await request<WalletView>(remove ? 'clear-rental' : 'set-rental', {
        ...account,
        To: remove ? '' : address.trim(),
        Amount: remove ? '' : amount.trim(),
        Auto: !remove && auto,
        Tiers: remove ? [] : tiers.map(tier => ({ ...tier, Address: tier.Address.trim(), Amount: tier.Amount.trim() })),
      })
      onUpdate(v)
      onClose()
      notify(remove ? '租用预设已清除' : '租用预设已保存', 'success')
    } catch (e) {
      notify(errorText(e), 'error')
    } finally {
      setBusy(false)
    }
  }
  return (
    <Modal
      title={restore ? '恢复任务租用设置' : '能量租用设置'}
      width={490}
      dismissible={!busy}
      onClose={() => {
        if (!busy) onClose()
      }}
      footer={
        <>
          {!restore && wallet.Rental && (
            <button className="btn btn-secondary" disabled={busy} onClick={() => void save(true)}>
              清除预设
            </button>
          )}
          <button className="btn btn-secondary" disabled={busy} onClick={onClose}>
            取消
          </button>
          <button className="btn btn-primary" disabled={busy} form="tron-rental-settings" type="submit">
            {restore ? '确认恢复' : '保存'}
          </button>
        </>
      }
    >
      <form
        className="wallet-form"
        id="tron-rental-settings"
        onSubmit={(e) => {
          e.preventDefault()
          void save(false)
        }}
      >
        <p className="desktop-muted">{restore
          ? '请核对下方地址、金额和套餐。确认后将覆盖当前账户的租用设置，继续付款仍需单独授权。'
          : '使用支持向付款地址返还能量的服务。设置仅用于当前账户和波场网络。'}</p>
        <label>
          租金收款地址
          <input
            autoFocus={!restore}
            required
            spellCheck={false}
            autoComplete="off"
            disabled={readOnly}
            value={address}
            onChange={(e) => setAddress(e.target.value)}
          />
        </label>
        <label>
          每次租金（TRX）
          <input
            required
            inputMode="decimal"
            autoComplete="off"
            disabled={readOnly}
            value={amount}
            onChange={(e) => setAmount(e.target.value)}
          />
        </label>
        <label className="wallet-rent-auto">
          <input type="checkbox" disabled={readOnly} checked={auto} onChange={(e) => setAuto(e.target.checked)} />
          主网内置 USDT 能量不足时，提交转账即按以上预设支付租金
        </label>
        <section className="wallet-form" aria-label="批量任务能量套餐" style={{ paddingTop: 12, borderTop: '1px solid var(--border)' }}>
          <div className="wallet-activity-heading">
            <strong>批量任务能量套餐</strong>
            <button
              className="btn btn-secondary btn-small"
              type="button"
              disabled={readOnly || tiers.length >= 8}
              onClick={() => setTiers([...tiers, { Energy: 0, Address: address.trim(), Amount: '' }])}
            >
              添加套餐（{tiers.length}/8）
            </button>
          </div>
          <p className="wallet-notice">
            {tiers.length
              ? '批量任务逐笔选择能量足够且租金最低的一档。容量不足时暂停付款。单笔转账沿用上方固定租金。'
              : '可选。留空时，批量任务每笔使用上方固定租金。'}
          </p>
          {tiers.map((tier, index) => (
            <fieldset
              key={index}
              className="wallet-form"
              disabled={readOnly}
              style={{ margin: 0, padding: 10, gap: 8, minWidth: 0, border: '1px solid var(--border)', borderRadius: 5 }}
            >
              <legend>套餐 {index + 1}</legend>
              <div style={{ display: 'grid', gridTemplateColumns: 'minmax(0, 1fr) minmax(0, 1fr) auto', gap: 8, alignItems: 'end' }}>
                <label>
                  能量额度
                  <input
                    autoFocus={!tier.Energy}
                    type="number"
                    required
                    min={1}
                    max={1000000000}
                    step={1}
                    inputMode="numeric"
                    value={tier.Energy || ''}
                    onChange={event => editTier(index, { Energy: Number(event.target.value) })}
                  />
                </label>
                <label>
                  租金（TRX）
                  <input
                    required
                    inputMode="decimal"
                    autoComplete="off"
                    value={tier.Amount}
                    onChange={event => editTier(index, { Amount: event.target.value })}
                  />
                </label>
                <button
                  className="btn btn-secondary"
                  type="button"
                  aria-label={`移除套餐 ${index + 1}`}
                  onClick={() => setTiers(tiers.filter((_, i) => i !== index))}
                >
                  移除
                </button>
              </div>
              <label>
                套餐租金收款地址
                <input
                  required
                  spellCheck={false}
                  autoComplete="off"
                  value={tier.Address}
                  onChange={event => editTier(index, { Address: event.target.value })}
                />
              </label>
            </fieldset>
          ))}
        </section>
      </form>
    </Modal>
  )
}
