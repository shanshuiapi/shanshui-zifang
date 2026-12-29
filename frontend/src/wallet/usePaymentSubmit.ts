import { useLayoutEffect, useRef, useState, type FormEvent, type KeyboardEvent } from 'react'
import { useNotice } from '../components/Toast'
import { errorText, WalletAPIError, type Quote, type Request, type TransferView, type WalletView } from './useWallet'

type Authorization = 'pin' | 'quick' | 'paired'
type Stage = 'checking' | 'sending'
type Submission = { sending: boolean; cancelWait?: () => void }
const maxQuoteWait = 35_000
export type PaymentAttempt = {
  quote: (action: 'quote' | 'quote-rental', fields: Record<string, unknown>) => Promise<Quote>
  send: (quote: Quote) => Promise<TransferView>
}

export function checkExpiry(quote: Quote) {
  if (!quote.ID || !(quote.Expires > Date.now())) throw new Error('报价已过期，请重新确认')
}

// A submission owns its PIN and scope only until this attempt settles. Closing
// the dialog invalidates the attempt even if a node has not answered yet.
export function usePaymentSubmit(wallet: WalletView, request: Request) {
  const notify = useNotice()
  const [pin, setPIN] = useState('')
  const [stage, setStage] = useState<Stage>()
  const [retrySeconds, setRetrySeconds] = useState(0)
  // The linked payment after rent is still part of the original confirmation.
  const retried = useRef(false)
  // null means the dialog has closed, undefined means it can accept a payment.
  const active = useRef<Submission | null>()
  const connected = wallet.RouteState === 'ready'
  const { Number: account, Network, PaymentRevision, RouteID } = wallet
  const ID = wallet.Open.ID

  useLayoutEffect(() => {
    const discard = () => setPIN('')
    active.current = undefined
    discard()
    setStage(undefined)
    setRetrySeconds(0)
    window.addEventListener('blur', discard)
    return () => {
      active.current?.cancelWait?.()
      active.current = null
      window.removeEventListener('blur', discard)
    }
  }, [ID, account, Network, PaymentRevision, RouteID, connected, wallet.Rental?.Address, wallet.Rental?.Amount, wallet.Rental?.Auto])

  async function start(auth: Authorization, execute: (attempt: PaymentAttempt) => Promise<void>) {
    if (active.current !== undefined || !connected || (auth === 'pin' && pin.length !== 6)) return
    const scope = { ID, Number: account, Network, PaymentRevision }
    if (auth !== 'paired') retried.current = false
    const operation: Submission = { sending: false }
    let transfer: Quote | undefined
    function ensureCurrent() {
      if (active.current !== operation) throw new Error('本次付款已取消')
    }
    async function waitToRequote(err: unknown) {
      ensureCurrent()
      if (!(err instanceof WalletAPIError) || err.accessDenied || retried.current) throw err
      const now = Date.now()
      const until = err.retryAt
      if (until <= now || until > now + maxQuoteWait) throw err
      if (transfer && transfer.Expires <= until) throw new Error('原报价将在等待期间过期，请重新确认')
      retried.current = true
      await new Promise<void>(resolve => {
        let timer: number
        operation.cancelWait = () => { window.clearTimeout(timer); resolve() }
        function tick() {
          const remaining = until - Date.now()
          if (remaining <= 0 || remaining > maxQuoteWait) return resolve()
          setRetrySeconds(Math.ceil(remaining / 1000))
          timer = window.setTimeout(tick, Math.min(remaining, 1000))
        }
        tick()
      })
      ensureCurrent()
      operation.cancelWait = undefined
      setRetrySeconds(0)
      if (Date.now() < until || Date.now() > now + maxQuoteWait) throw new Error('等待超时，请重新确认')
      if (transfer) checkExpiry(transfer)
    }
    const attempt: PaymentAttempt = {
      async quote(action, fields) {
        ensureCurrent()
        const read = () => request<Quote>(action, { ...fields, ...scope })
        const result = await read().catch(async err => {
          await waitToRequote(err)
          ensureCurrent()
          return read()
        })
        ensureCurrent()
        checkExpiry(result)
        if (action === 'quote') transfer = result
        return result
      },
      async send(quote) {
        ensureCurrent()
        checkExpiry(quote)
        if (quote.LinkedTransfer) checkExpiry(quote.LinkedTransfer)
        if (auth === 'paired' && !quote.Authorized) throw new Error('请重新确认转账')
        if (auth === 'quick' && (!quote.QuickAllowed || quote.QuickReason)) throw new Error('请重新确认免密条件')
        if (operation.sending) throw new Error('本次付款已提交')
        operation.sending = true
        setStage('sending')
        const grant = auth === 'pin' ? { PIN: pin } : auth === 'quick' ? { UseQuick: true } : { UsePaired: true }
        const view = await request<TransferView>('send', { ...scope, QuoteID: quote.ID, ...grant })
        ensureCurrent()
        return view
      },
    }
    active.current = operation
    setPIN('')
    setStage('checking')
    try {
      if (auth === 'pin') {
        const verified = await request<boolean>('check-payment-pin', { ...scope, PIN: pin })
        ensureCurrent()
        if (!verified) throw new Error('支付 PIN 校验失败')
      }
      await execute(attempt)
    } catch (err) {
      if (active.current === operation) notify(errorText(err), 'error')
    } finally {
      if (active.current === operation) {
        active.current = undefined
        setStage(undefined)
      }
    }
  }

  function form(enabled: boolean, submit: () => void) {
    function onSubmit(event: FormEvent<HTMLFormElement>) {
      event.preventDefault()
      if (enabled) submit()
    }
    return { onSubmit, onKeyDown: enterPayment }
  }

  function close(onClose: () => void) {
    if (active.current?.sending) return
    active.current?.cancelWait?.()
    active.current = null
    onClose()
  }
  return { pin, setPIN, stage, retrySeconds, connected, start, form, close }
}

function enterPayment(event: KeyboardEvent<HTMLFormElement>) {
  if (event.key !== 'Enter' || !(event.target instanceof HTMLInputElement)) return
  if (event.nativeEvent.isComposing || event.keyCode === 229) return
  event.preventDefault()
  if (event.repeat || event.ctrlKey || event.altKey || event.metaKey || event.shiftKey) return
  const missing = event.currentTarget.querySelector<HTMLInputElement>('input:invalid')
  if (missing) missing.focus()
  else event.currentTarget.requestSubmit()
}
