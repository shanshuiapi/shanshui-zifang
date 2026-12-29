import { useLayoutEffect, useRef, type ReactNode } from 'react'
import { Modal } from '../components/Modal'
import { Icon } from '../icons'
import './payment-flow.css'

export function PaymentWindow({
  title,
  locked,
  onClose,
  children,
}: {
  title: string
  locked: boolean
  onClose: () => void
  children: ReactNode
}) {
  return (
    <Modal
      title={title}
      className="wallet-payment-window"
      width={510}
      closeDisabled={locked}
      dismissible={!locked}
      onClose={onClose}
    >
      {children}
    </Modal>
  )
}

export function PaymentPanel({
  page,
  children,
  footer,
}: {
  page: string
  children: ReactNode
  footer: ReactNode
}) {
  const content = useRef<HTMLDivElement>(null)
  // Replacing or disabling the focused action can leave keyboard focus on the page behind the dialog.
  useLayoutEffect(() => {
    if (document.activeElement === document.body || document.activeElement?.matches(':disabled')) {
      content.current?.closest<HTMLElement>('[role="dialog"]')?.focus({ preventScroll: true })
    }
  })
  return (
    <>
      <div key={page} ref={content} data-page={page} className="payment-scroll scroll-area">
        {children}
      </div>
      <footer className="wizard-footer payment-footer">{footer}</footer>
    </>
  )
}

export function PaymentSummary({
  mark,
  label,
  value,
  aside,
}: {
  mark: ReactNode
  label: string
  value: string
  aside?: ReactNode
}) {
  return (
    <div className="payment-summary">
      {mark}
      <div className="payment-summary-main">
        <small title={label}>{label}</small>
        <strong className="selectable-text" title={value}>{value}</strong>
      </div>
      {aside && <div className="payment-summary-aside">{aside}</div>}
    </div>
  )
}

export function PaymentStatus({
  text,
  detail,
  pending = false,
  warning = false,
}: {
  text: string
  detail?: string
  pending?: boolean
  warning?: boolean
}) {
  return (
    <div className="payment-status" role="status" data-warning={warning}>
      {pending ? (
        <span className="loading-spinner" aria-hidden="true" />
      ) : (
        <Icon name={warning ? 'warning' : 'check'} size={15} />
      )}
      <div>
        <strong>{text}</strong>
        {detail && <small>{detail}</small>}
      </div>
    </div>
  )
}

export function BusyLabel({ children }: { children: ReactNode }) {
  return (
    <>
      <span className="loading-spinner payment-button-spinner" aria-hidden="true" />
      {children}
    </>
  )
}

export function PaymentProcessing({ amount, rental, locked, onCancel, retrySeconds }: {
  amount: string
  rental?: boolean
  locked: boolean
  onCancel: () => void
  retrySeconds: number
}) {
  return (
    <PaymentPanel page="processing" footer={
      <button type="button" className="btn btn-secondary" disabled={locked} onClick={onCancel}>取消</button>
    }>
      <div className="payment-processing" role="status" data-rental={rental}>
        <strong>{amount}</strong>
        <span><BusyLabel>{retrySeconds > 0 ? `节点暂时受限，${retrySeconds} 秒后重新查询` : rental ? '正在处理租金' : '正在处理转账'}</BusyLabel></span>
      </div>
    </PaymentPanel>
  )
}
