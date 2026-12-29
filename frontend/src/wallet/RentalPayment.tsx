import { useEffect, useRef, useState } from 'react'
import { DetailRows } from '../components/DesktopWorkspace'
import { useNotice } from '../components/Toast'
import {
  PaymentPanel,
  PaymentProcessing,
  PaymentStatus,
  PaymentSummary,
  PaymentWindow,
} from './PaymentFlow'
import { PINField } from './PaymentPIN'
import { quoteRental } from './paymentQuote'
import { units } from './TronResources'
import { usePaymentSubmit } from './usePaymentSubmit'
import { WalletMark } from './WalletMark'
import { errorText, WalletAPIError, type Quote, type Request, type TransferView, type WalletView } from './useWallet'

export type OpenRentalRecord = (v: WalletView, hash: string) => void
type Props = {
  wallet: WalletView
  request: Request
  onUpdate: (v: WalletView) => void
  onClose: () => void
  onRecord: OpenRentalRecord
}

export function RentalPayment(props: Props & { original?: Quote; onPaid?: (view: TransferView) => void }) {
  const { wallet, request, onClose, onPaid, original } = props
  const notify = useNotice()
  const [locked, setLocked] = useState(false)
  const [sentHash, setSentHash] = useState(wallet.WaitingRental?.Hash)
  const hash = sentHash || wallet.WaitingRental?.Hash
  const payment = usePaymentSubmit(wallet, request)
  const { pin, setPIN, connected, stage } = payment
  const rental = wallet.Rental
  const enabled = connected && !!rental && !hash && pin.length === 6
  const chain = wallet.Catalog.find(n => n.ID === wallet.Network)
  const sending = stage === 'sending'

  function close() {
    payment.close(onClose)
  }

  function submit() {
    void payment.start('pin', async attempt => {
      const quote = await quoteRental(attempt, wallet, original?.Tron?.Energy)
      const view = await attempt.send(quote)
      if (onPaid) {
        onPaid(view)
        return
      }
      setSentHash(view.Transfer.Hash)
      props.onUpdate(view)
      if (view.Transfer.Warning) notify(view.Transfer.Warning, 'error')
      else if (view.Transfer.State === 'unknown') notify('租金已签名，广播结果待确认。可查看原交易。', 'info', { dismiss: 'click' })
    })
  }

  return (
    <PaymentWindow title="租用能量" locked={locked || sending} onClose={close}>
      {stage ? (
        <PaymentProcessing rental amount={`${rental?.Amount ?? '—'} TRX`} locked={sending} onCancel={close} retrySeconds={payment.retrySeconds} />
      ) : hash ? (
        <RentalReceipt {...props} hash={hash} locked={locked} setLocked={setLocked} />
      ) : (
        <PaymentPanel page="rental" footer={
          <>
            <button type="button" className="btn btn-secondary" onClick={close}>{original ? '返回转账' : '取消'}</button>
            <button className="btn btn-primary" form="pay-tron-rent" type="submit" disabled={!enabled}>
              支付 {rental?.Amount} TRX 租金
            </button>
          </>
        }>
          <form className="wallet-form payment-form" id="pay-tron-rent" autoComplete="off" {...payment.form(enabled, submit)}>
            <PaymentSummary mark={<WalletMark network={chain} />} label="能量租金 · 波场 TRON" value={`${rental?.Amount ?? '—'} TRX`} />
            <DetailRows rows={[
              { label: '租金收款地址', value: rental?.Address, mono: true },
              { label: '能量接收账户', value: wallet.Addresses.TRON, mono: true },
            ]} />
            {original && <small>租用后需单独确认代币转账。</small>}
            <PINField autoFocus value={pin} onChange={setPIN} />
            {!connected && <PaymentStatus text="等待钱包链路连接" warning />}
          </form>
        </PaymentPanel>
      )}
    </PaymentWindow>
  )
}

// Only a resource snapshot taken after the payment can advance a transfer.
function hasTransferEnergy(view: WalletView, hash: string, required: number) {
  const resources = view.Snapshot.Resources
  const paidAt = view.Payments?.find(p => p.Hash === hash)?.At
  return required > 0 && !!resources && paidAt !== undefined && resources.At >= paidAt && resources.Energy >= required
}

export function RentalReceipt({
  wallet, request, onUpdate, onClose, onRecord, original, hash, transferAmount, onReady, locked, setLocked,
}: Props & {
  original?: Quote
  hash: string
  transferAmount?: string
  onReady?: (hash: string) => void
  locked: boolean
  setLocked: (v: boolean) => void
}) {
  const notify = useNotice()
  const connected = wallet.RouteState === 'ready'
  const required = original?.Tron?.Energy || 0
  const pair = original?.Network === 'tron' && original.Asset === wallet.Catalog.find(n => n.ID === 'tron')?.Assets[1]?.Contract
  const waitingHash = wallet.WaitingRental?.Hash
  const [read, setRead] = useState<'reading' | 'idle' | 'error' | 'cooldown' | 'denied' | 'paused' | 'ended'>('reading')
  const [firstShown] = useState(Date.now)
  const [lastCheck, setLastCheck] = useState(0)
  const [nextCheck, setNextCheck] = useState<number | 'manual'>(0)
  const errorDelay = useRef(0)
  const posting = useRef(false)
  const ended = read === 'ended'
  const denied = read === 'denied'
  const paused = read === 'paused'
  const waiting = waitingHash === hash ? wallet.WaitingRental : undefined
  const order = wallet.Payments?.find(p => p.Hash === hash) || waiting
  const paidAt = order?.At || waiting?.At || firstShown
  // Reopening an old order must not restart automatic checks or extend the payment grant.
  const autoUntil = Math.min(firstShown, paidAt) + 5 * 60_000
  const canContinue = !!onReady && (!pair || (order?.State === 'confirmed' && !waitingHash)) && hasTransferEnergy(wallet, hash, required)
  const manual = nextCheck === 'manual'
  const dueAt = manual || (canContinue && read !== 'cooldown') ? 0 : nextCheck
  const { ID } = wallet.Open
  const { Number: number, Network: network } = wallet
  const checking = connected && read === 'reading'
  const callbacks = useRef({ onUpdate, onClose, onReady })
  useEffect(() => {
    callbacks.current = { onUpdate, onClose, onReady }
  }, [onUpdate, onClose, onReady])
  useEffect(() => {
    if (!connected || locked || ended || denied || paused) return
    let active = true
    const fields = { ID, Number: number, Network: network }
    async function check() {
      if (!manual && Date.now() >= autoUntil) {
        setRead('paused')
        return
      }
      if (canContinue && !manual) {
        callbacks.current.onReady?.(hash)
        return
      }
      setRead('reading')
      try {
        const view = await request<WalletView>('check-rental', { ...fields, Hash: hash })
        if (!active) return
        callbacks.current.onUpdate(view)
        setLastCheck(Date.now())
        setRead('idle')
        errorDelay.current = 0
        if (callbacks.current.onReady && !pair && hasTransferEnergy(view, hash, required)) {
          callbacks.current.onReady(hash)
        } else if (view.WaitingRental?.Hash === hash) {
          setNextCheck(Math.min(autoUntil, Date.now() + 8000))
        } else if (view.Payments?.find(p => p.Hash === hash)?.State === 'confirmed') {
          if (callbacks.current.onReady) callbacks.current.onReady(hash)
          else {
            notify('租金已确认，可用能量已更新', 'success')
            callbacks.current.onClose()
          }
        } else {
          setRead('ended')
          notify('租金交易未完成，可查看原交易', 'error')
        }
      } catch (err) {
        if (!active) return
        if (err instanceof WalletAPIError && err.accessDenied) {
          setRead('denied')
          return
        }
        if (err instanceof WalletAPIError && err.retryAt > Date.now()) {
          errorDelay.current = 0
          setRead('cooldown')
          setNextCheck(err.retryAt)
          return
        }
        setRead('error')
        if (!errorDelay.current) notify(errorText(err), 'error', { key: 'tron-rental-check' })
        errorDelay.current = Math.min(60_000, errorDelay.current * 2 || 8000)
        setNextCheck(Math.min(autoUntil, Date.now() + errorDelay.current))
      }
    }
    const timer = window.setTimeout(check, Math.max(0, dueAt - Date.now()))
    return () => {
      active = false
      window.clearTimeout(timer)
    }
  }, [dueAt, manual, autoUntil, ID, number, network, connected, hash, required, pair, locked, ended, denied, paused, canContinue, request, notify])

  function refresh() {
    errorDelay.current = 0
    setRead('reading')
    setNextCheck('manual')
  }
  async function finish() {
    if (posting.current || locked || read === 'reading') return
    posting.current = true
    setLocked(true)
    try {
      onUpdate(await request<WalletView>('finish-rental', { ID, Number: number, Network: network, Hash: hash }))
      onClose()
    } catch (err) {
      notify(errorText(err), 'error')
    } finally {
      posting.current = false
      setLocked(false)
    }
  }

  const confirmed = order?.State === 'confirmed'
  const currentEnergy = wallet.Snapshot.Resources?.Energy
  const total = order?.Amount || wallet.Rental?.Amount || '—'
  const chain = wallet.Catalog.find((n) => n.ID === network)
  const lastTime = lastCheck ? new Date(lastCheck).toLocaleTimeString('zh-CN', { hour12: false }) : ''
  let progressText = confirmed ? '租金已确认，等待能量到账' : onReady ? '租金已提交，等待可用能量' : '租金已提交，等待链上确认'
  let waitDetail = checking ? '正在查询交易回执和账户能量。' : `每 8 秒自动检查${lastTime ? ' · 上次检查 ' + lastTime : ''}`
  if (ended) {
    progressText = '租金交易未完成'
    waitDetail = onReady ? '转账信息已保留。' : ''
  } else if (locked) {
    progressText = '正在结束本次等待'
    waitDetail = ''
  } else if (denied) {
    progressText = '节点授权或额度受限，已暂停自动检查'
    waitDetail = '请核对 API 节点设置或等待额度恢复，再点击「检查到账」。'
  } else if (paused) {
    progressText = '已满 5 分钟，自动检查已暂停'
    waitDetail = '原租单已保留，可点击「检查到账」手动核对。'
  } else if (!connected) {
    progressText = '等待钱包链路恢复'
    waitDetail = '连接恢复后会继续检查这笔租金。'
  } else if (read === 'cooldown') {
    progressText = '节点暂时受限'
    const resume = new Date(dueAt).toLocaleTimeString('zh-CN', { hour12: false })
    waitDetail = dueAt >= autoUntil ? `${resume} 后可手动检查原租单。` : `将在 ${resume} 自动检查原租单。`
  } else if (read === 'error') {
    progressText = '暂时无法查询到账状态'
    waitDetail = dueAt >= autoUntil ? '请手动检查原租单。' : `将在 ${new Date(dueAt).toLocaleTimeString('zh-CN', { hour12: false })} 自动重试，也可以手动检查。`
  } else if (order?.State === 'unknown') {
    progressText = '租金已签名，正在核对广播结果'
  }

  return (
    <PaymentPanel
      page="rental-receipt"
      footer={
        <>
          <button type="button" className="btn btn-secondary" disabled={locked} onClick={onClose}>
            {onReady ? '返回转账' : '关闭'}
          </button>
          {confirmed && !ended && (
            <button
              type="button"
              className="btn btn-secondary"
              disabled={locked || checking}
              onClick={() => void finish()}
              title="租金已支付，仅结束本次等待"
            >
              {locked ? '正在结束…' : '结束等待'}
            </button>
          )}
          {ended ? (
            <button type="button" className="btn btn-primary" onClick={() => onRecord(wallet, hash)}>
              查看租金交易
            </button>
          ) : (
            <button
              type="button"
              className="btn btn-primary"
              disabled={locked || !connected || checking || read === 'cooldown'}
              onClick={refresh}
            >
              {checking ? '正在检查…' : '检查到账'}
            </button>
          )}
        </>
      }
    >
      <div className="wallet-form payment-form">
        <PaymentSummary
          mark={<WalletMark network={chain} />}
          label="能量租金 · 波场 TRON"
          value={`${total} TRX`}
          aside={
            transferAmount && (
              <>
                <small>待转金额</small>
                <span className="selectable-text">{transferAmount}</span>
              </>
            )
          }
        />
        <PaymentStatus
          text={progressText}
          detail={waitDetail}
          pending={connected && read !== 'error' && !ended && !denied && !paused}
          warning={ended || !connected || denied || paused || read === 'error'}
        />
        {required > 0 && currentEnergy != null ? (
          <div className="payment-resource">
            <div>
              <span>可用 / 所需能量</span>
              <strong>
                {units(currentEnergy)} / {units(required)}
              </strong>
            </div>
            <div
              className="payment-resource-track"
              role="meter"
              aria-label="本笔转账可用能量"
              aria-valuenow={Math.min(currentEnergy, required)}
              aria-valuemin={0}
              aria-valuemax={required}
            >
              <span style={{ width: `${Math.min(100, (currentEnergy / required) * 100)}%` }} />
            </div>
          </div>
        ) : (
          <DetailRows
            rows={[{ label: '当前可用能量', value: currentEnergy == null ? '尚未同步' : units(currentEnergy) }]}
          />
        )}
        <DetailRows rows={[{ label: '能量接收账户', value: wallet.Addresses.TRON, mono: true }]} />
        {!ended && (
          <div>
            <button
              type="button"
              className="btn btn-secondary btn-small"
              disabled={locked}
              onClick={() => onRecord(wallet, hash)}
            >
              查看租金交易
            </button>
          </div>
        )}
      </div>
    </PaymentPanel>
  )
}
