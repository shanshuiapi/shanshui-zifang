import { useEffect, useRef, useState } from 'react'
import { DetailRows } from '../components/DesktopWorkspace'
import { useNotice } from '../components/Toast'
import { Icon } from '../icons'
import { ContactPicker } from './ContactPicker'
import { amountUnits } from './paymentInput'
import { PaymentAccess, quickPaymentStatus } from './QuickPayment'
import { QuickSettingsDialog } from './QuickSettings'
import { PaymentPanel, PaymentProcessing, PaymentStatus, PaymentSummary, PaymentWindow } from './PaymentFlow'
import { RentalPayment, RentalReceipt, type OpenRentalRecord } from './RentalPayment'
import { quoteRental, quoteTransfer } from './paymentQuote'
import { checkExpiry, usePaymentSubmit, type PaymentAttempt } from './usePaymentSubmit'
import { WalletMark } from './WalletMark'
import {
  assetKey,
  networkTitle,
  type Asset,
  type Network,
  type Quote,
  type Request,
  type TransferView,
  type WalletView,
} from './useWallet'

type Props = {
  wallet: WalletView
  onUpdate: (v: WalletView) => void
  onRentalRecord: OpenRentalRecord
  network: Network
  asset: Asset
  request: Request
  onClose: () => void
  onSent: (v: TransferView) => void
}

type EnergyOption = 'back' | 'rent' | 'direct'
type EnergyChoice = { transfer: Quote; choose: (option: EnergyOption) => void }
type Receipt = { hash: string; transfer: Quote; pairedRevision?: string }

export function SendDialog({ wallet, onUpdate, onRentalRecord, network, asset, request, onClose, onSent }: Props) {
  const notify = useNotice()
  const [picking, setPicking] = useState(false)
  const [settings, setSettings] = useState<'transfer' | 'rental'>()
  const [to, setTo] = useState('')
  const [amount, setAmount] = useState('')
  const [blocked, setBlocked] = useState('')
  const [focus, setFocus] = useState<'address' | 'amount' | 'pin'>('address')
  const addressInput = useRef<HTMLInputElement>(null)
  const amountInput = useRef<HTMLInputElement>(null)
  const [choice, setChoice] = useState<EnergyChoice>()
  const [separateRent, setSeparateRent] = useState<Quote>()
  const [receipt, setReceipt] = useState<Receipt>()
  const [rentalHash, setRentalHash] = useState('')
  const [editingPaid, setEditingPaid] = useState(false)
  const [rentLocked, setRentLocked] = useState(false)
  const payment = usePaymentSubmit(wallet, request)
  const { pin, setPIN, connected, stage } = payment
  const sending = stage === 'sending'
  const fixed = !!rentalHash && !editingPaid
  const intent = { wallet, network, asset, to: to.trim(), amount: amount.trim(), rentalHash }
  const access = quickPaymentStatus(wallet.Quick, network, asset, intent.to, intent.amount,
    rentalHash ? '租金已支付，请核对转账' : blocked)
  const enabled = connected && !!intent.to && !!intent.amount && (!access.needsPIN || pin.length === 6)
  const canManage = access.supported && !rentalHash && !wallet.WaitingRental
  const contacts = wallet.Quick?.Contacts ?? []
  const balance = wallet.Snapshot.Balances?.[assetKey(asset)]?.Value
  const canFillBalance = !fixed && !!asset.Contract && balance !== undefined && amountUnits(balance, asset.Decimals) > 0n
  const accountName = wallet.AccountNames?.[wallet.Number] || `账户 ${wallet.Number}`
  const payee = contacts.find(row => network.Tron ? row.Address === intent.to : row.Address.toLowerCase() === intent.to.toLowerCase())

  useEffect(() => {
    if (!access.needsPIN) setPIN('')
  }, [access.needsPIN, setPIN])

  // A manual choice lasts only as long as the current transfer quote.
  useEffect(() => {
    if (!choice) return
    if (stage !== 'checking') {
      choice.choose('back')
      return
    }
    const timer = window.setTimeout(() => choice.choose('back'), Math.max(0, choice.transfer.Expires - Date.now()))
    return () => {
      window.clearTimeout(timer)
      choice.choose('back')
    }
  }, [choice, stage])

  function resetInput() {
    setPIN('')
    setBlocked('')
    setFocus('address')
  }
  function updateAmount(value: string) {
    resetInput()
    setAmount(value)
  }
  function close() {
    payment.close(onClose)
  }
  function returnToTransfer() {
    void request('cancel').catch(() => {})
    resetInput()
    // Editing a payment never authorizes a second rental for this dialog.
    if (receipt) {
      const order = wallet.Payments?.find(p => p.Hash === receipt.hash)
      if (order?.State === 'confirmed' || wallet.WaitingRental?.Hash === receipt.hash) setRentalHash(receipt.hash)
    }
    setEditingPaid(true)
    setReceipt(undefined)
    setSeparateRent(undefined)
  }

  function showRent(view: TransferView, transfer: Quote, paired: boolean) {
    setReceipt({ hash: view.Transfer.Hash, transfer, pairedRevision: paired ? wallet.PaymentRevision : undefined })
    setSeparateRent(undefined)
    onUpdate(view)
    if (view.Transfer.Warning) notify(view.Transfer.Warning, 'error')
    else if (view.Transfer.State === 'unknown') notify('租金已签名，广播结果待确认。可查看原交易。', 'info', { dismiss: 'click' })
  }

  // Only this submission's confirmed, paired receipt may resume automatically.
  // Every manual retry is tied to the paid hash and requires a fresh PIN.
  function afterRental(hash: string) {
    setReceipt(undefined)
    setRentalHash(hash)
    setEditingPaid(false)
    setFocus('pin')
    if (!receipt?.pairedRevision || receipt.pairedRevision !== wallet.PaymentRevision || receipt.hash !== hash) return
    void payment.start('paired', async attempt => {
      const next = await quoteTransfer(attempt, { ...intent, rentalHash: hash })
      if (next.Authorized) onSent(await attempt.send(next))
    })
  }

  async function selectPayment(attempt: PaymentAttempt, transfer: Quote) {
    const energy = transfer.Tron
    if (!energy || energy.Energy <= energy.Resources.Energy) return transfer
    if (rentalHash) throw new Error('租金已支付，可用能量仍不足')
    const waiting = wallet.WaitingRental
    if (!wallet.Rental && !waiting) return transfer
    if (waiting || !wallet.Rental?.Auto) {
      const selected = await new Promise<EnergyOption>(choose => setChoice({ transfer, choose }))
      setChoice(undefined)
      if (selected === 'back') return
      if (selected === 'direct') return transfer
      if (waiting) {
        setReceipt({ transfer, hash: waiting.Hash })
        return
      }
    }
    checkExpiry(transfer)
    if (network.ID !== 'tron' || !asset.Contract || asset.Contract !== network.Assets[1]?.Contract) {
      // A different token cannot authorize a separate TRX payment.
      setSeparateRent(transfer)
      return
    }
    return quoteRental(attempt, wallet, energy.Energy, transfer)
  }

  function submit() {
    if (access.invalid) {
      const address = access.invalid === 'address'
      const input = address ? addressInput.current : amountInput.current
      input?.focus()
      input?.select()
      notify(address ? '请核对收款地址' : '请核对金额和资产精度', 'error')
      return
    }
    setFocus('pin')
    void payment.start(access.allowed ? 'quick' : 'pin', async attempt => {
      const transfer = await quoteTransfer(attempt, intent)
      const selected = await selectPayment(attempt, transfer)
      if (!selected) return
      if (selected.Tron?.ShortTRX) throw new Error('TRX 余额不足以支付网络费')
      if (access.allowed && (!selected.QuickAllowed || selected.QuickReason)) {
        setBlocked(selected.QuickReason || '请使用支付 PIN 确认本次转账')
        return
      }
      const view = await attempt.send(selected)
      if (selected.LinkedTransfer) showRent(view, transfer, true)
      else onSent(view)
    })
  }

  if (settings) {
    return <QuickSettingsDialog wallet={wallet} request={request} transferTo={intent.to} forRental={settings === 'rental'}
      onClose={() => setSettings(undefined)} onUpdate={view => { resetInput(); onUpdate(view) }} />
  }
  if (picking) {
    const back = () => setPicking(false)
    return (
      <PaymentWindow title="选择收款人" locked={false} onClose={back}>
        <ContactPicker contacts={contacts} current={payee?.Address ?? intent.to} onBack={back} onChoose={address => {
          resetInput()
          setTo(address)
          setFocus('amount')
          back()
        }} />
      </PaymentWindow>
    )
  }
  if (separateRent) {
    return <RentalPayment wallet={wallet} request={request} original={separateRent} onClose={returnToTransfer}
      onUpdate={onUpdate} onRecord={onRentalRecord} onPaid={view => showRent(view, separateRent, false)} />
  }
  return (
    <PaymentWindow title={`转账 ${asset.Symbol}`} locked={sending || rentLocked} onClose={close}>
      {receipt ? (
        <RentalReceipt
          wallet={wallet}
          request={request}
          hash={receipt.hash}
          original={receipt.transfer}
          transferAmount={`${receipt.transfer.Amount} ${asset.Symbol}`}
          onUpdate={onUpdate}
          onRecord={(view, hash) => {
            void request('cancel').catch(() => {})
            onRentalRecord(view, hash)
          }}
          locked={rentLocked}
          setLocked={setRentLocked}
          onClose={returnToTransfer}
          onReady={afterRental}
        />
      ) : choice && stage === 'checking' ? (
        <EnergyOptions wallet={wallet} asset={asset} choice={choice} />
      ) : stage ? (
        <PaymentProcessing locked={sending} onCancel={close} retrySeconds={payment.retrySeconds} amount={`${intent.amount} ${asset.Symbol}`} />
      ) : (
        <PaymentPanel page="transfer" footer={
          <>
            <button type="button" className="btn btn-secondary" onClick={fixed ? returnToTransfer : close}>
              {fixed ? '返回修改' : '取消'}
            </button>
            <button type="submit" form="wallet-send-form" className="btn btn-primary" disabled={!enabled}>
              <Icon name="send" size={15} />确认转账
            </button>
          </>
        }>
          <form id="wallet-send-form" className="wallet-form payment-form" autoComplete="off" {...payment.form(enabled, submit)}>
            <PaymentSummary
              mark={<WalletMark network={network} asset={asset} />}
              label={`${wallet.Open.Name} · ${accountName}`}
              value={networkTitle(network) + (asset.Contract ? ' · ' + (asset.Source || '用户导入') : '')}
              aside={balance && <>
                <small>余额{canFillBalance && <button type="button" className="payment-link" aria-label="填入全部代币余额"
                  onClick={() => { updateAmount(balance); amountInput.current?.focus() }}>全部填入</button>}</small>
                <span className="selectable-text">{balance} {asset.Symbol}</span>
              </>}
            />
            <div className="wallet-field">
              <div className="quick-recipient-head">
                <label htmlFor="wallet-send-to">收款地址</label>
                {payee && <bdi className="payment-payee" title={payee.Name}>{payee.Name}</bdi>}
                {!!contacts.length && !fixed && (
                  <button className="payment-link" type="button" aria-label="从地址簿选择收款地址"
                    onClick={() => { setPIN(''); setPicking(true) }}><Icon name="accounts" size={14} />地址簿</button>
                )}
              </div>
              <input id="wallet-send-to" ref={addressInput} autoFocus={focus === 'address'} required readOnly={fixed} spellCheck={false}
                dir="ltr" placeholder={network.Tron ? 'T 开头的波场地址' : '0x 开头的收款地址'}
                autoCapitalize="none" value={to} onChange={event => { resetInput(); setTo(event.target.value) }} />
            </div>
            <div className="wallet-field">
              <label htmlFor="wallet-send-amount">金额</label>
              <span className="wallet-amount">
                <input id="wallet-send-amount" ref={amountInput} autoFocus={focus === 'amount'} required readOnly={fixed}
                  inputMode="decimal" aria-label="金额" placeholder="0.00" value={amount} onChange={event => updateAmount(event.target.value)} />
                <span aria-hidden="true">{asset.Symbol}</span>
              </span>
            </div>
            <PaymentAccess quick={wallet.Quick} status={access} autoFocus={focus === 'pin'} pin={pin} onPIN={setPIN}
              onOpen={canManage ? () => { setPIN(''); setSettings(network.Tron && wallet.Rental ? 'rental' : 'transfer') } : undefined} />
            {!connected && <PaymentStatus warning text="等待钱包链路连接" />}
          </form>
        </PaymentPanel>
      )}
    </PaymentWindow>
  )
}

function EnergyOptions({ wallet, asset, choice }: { wallet: WalletView; asset: Asset; choice: EnergyChoice }) {
  const { transfer, choose } = choice
  const canPayDirect = !transfer.Tron?.ShortTRX && !wallet.Rental?.Auto
  const waiting = !!wallet.WaitingRental
  return (
    <PaymentPanel page="energy" footer={
      <>
        <button type="button" className="btn btn-secondary" onClick={() => choose('back')}>返回转账</button>
        {canPayDirect && <button type="button" className="btn btn-secondary" onClick={() => choose('direct')}>直接转账</button>}
        <button type="button" className="btn btn-primary" onClick={() => choose('rent')}>{waiting ? '查看已有租单' : '先租用能量'}</button>
      </>
    }>
      <div className="payment-choice payment-form">
        <PaymentStatus warning text={waiting ? '已有租金等待到账' : '本次转账可用能量不足'} />
        <DetailRows rows={[
          { label: '转账金额', value: `${transfer.Amount} ${asset.Symbol}` },
          { label: '收款地址', value: transfer.To, mono: true },
          ...(canPayDirect ? [{ label: '直接转账网络费', value: transfer.Fee }] : []),
          ...(!waiting && wallet.Rental ? [
            { label: '能量租金', value: `${wallet.Rental.Amount} TRX` },
            { label: '租金收款地址', value: wallet.Rental.Address, mono: true },
          ] : []),
        ]} />
      </div>
    </PaymentPanel>
  )
}
