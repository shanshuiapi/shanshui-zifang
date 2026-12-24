import { useLayoutEffect, useRef, useState, type FormEvent, type KeyboardEvent } from 'react'
import { useNotice } from '../components/Toast'
import { errorText, type Quote, type Request, type TransferView, type WalletView } from './useWallet'

type Authorization = 'pin' | 'quick' | 'paired'
type Stage = 'checking' | 'sending'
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
  // null means the dialog has closed, undefined means it can accept a payment.
  const active = useRef<{ sending: boolean } | null>()
  const connected = wallet.RouteState === 'ready'
  const { Number: account, Network, PaymentRevision, RouteID } = wallet
  const ID = wallet.Open.ID

  useLayoutEffect(() => {
    const discard = () => setPIN('')
    active.current = undefined
    discard()
    setStage(undefined)
    window.addEventListener('blur', discard)
    return () => {
      active.current = null
      window.removeEventListener('blur', discard)
    }
  }, [ID, account, Network, PaymentRevision, RouteID, connected, wallet.Rental?.Address, wallet.Rental?.Amount, wallet.Rental?.Auto])

  async function start(auth: Authorization, execute: (attempt: PaymentAttempt) => Promise<void>) {
    if (active.current !== undefined || !connected || (auth === 'pin' && pin.length !== 6)) return
    const scope = { ID, Number: account, Network, PaymentRevision }
    const operation = { sending: false }
    function ensureCurrent() {
      if (active.current !== operation) throw new Error('本次付款已取消')
    }
    const attempt: PaymentAttempt = {
      async quote(action, fields) {
        ensureCurrent()
        const result = await request<Quote>(action, { ...fields, ...scope })
        ensureCurrent()
        checkExpiry(result)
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
    active.current = null
    onClose()
  }
  return { pin, setPIN, stage, connected, start, form, close }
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
