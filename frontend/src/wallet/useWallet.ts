import { useCallback, useEffect, useRef, useState } from 'react'
import { Stream } from '@wailsio/runtime'

export interface Account {
  Damaged?: boolean
  ID: string
  Name: string
}
export interface Asset {
  Symbol: string
  Decimals: number
  Contract: string
  Name: string
  Source: string
}
export const assetKey = (a: Asset) =>
  !a.Contract ? 'native' : a.Contract.startsWith('0x') ? a.Contract.toLowerCase() : a.Contract
export const shortContract = (s: string) => s.slice(0, 6) + '…' + s.slice(-6)
export interface Network {
  ID: string
  Name: string
  Native: string
  Tron: boolean
  Test: boolean
  Assets: Asset[]
}
export const networkTitle = (n: Network) =>
  n.ID.startsWith('evm-') ? n.Name + ' · Chain ID ' + n.ID.slice(4) : n.Name
export interface Activity {
  Hash: string
  From: string
  To: string
  Asset: string
  Amount: string
  State: string
  At: number
  Height?: number
  Event?: string
  Kind?: string
  PaymentEvent?: string
  TaskID?: string
  CanRetry?: boolean
  Local?: true
}
export interface WalletNotification {
  WalletName: string
  AccountName: string
  Action: 'open' | 'activity' | 'refresh'
  RefreshState?: 'complete' | 'catching-up' | 'partial' | 'failed'
  Wallet: string
  Number: number
  Network: string
  Asset: string
  Hash: string
  Event: string
  Kind?: string
  Message: string
}
export interface WalletTarget {
  ID: string
  Number: number
  Network: string
  Asset: string
  Hash: string
  Event: string
  Kind?: string
}
export interface USDEstimate {
  USD: string
  AssetUSDT: string
  USDTUSD: string
  At: number
  UnderCent?: boolean
}
export interface TronResources {
  Energy: number
  EnergyLimit: number
  StakedBandwidth: number
  FreeBandwidth: number
  StakedBandwidthLimit?: number
  FreeBandwidthLimit?: number
  At: number
}
export interface RentalTier { Energy: number; Address: string; Amount: string }
export interface RentalPreset {
  Tiers?: RentalTier[]
  Address: string
  Amount: string
  Auto: boolean
}
export interface ScanIssue {
  Message: string
  RetryAt: number
}
interface APIChoice {
  ID: string
  Name: string
  URL: string
  Indexer: string
  KeyService: string
  RequireKey: boolean
  Fallbacks?: string[]
}
type RetryReason = 'daily' | 'limit' | 'unavailable'
export interface APISettings {
  Selected: string
  HasKey: boolean
  Choices: APIChoice[]
  Fallback?: string
  RPC?: string
  IndexerURL?: string
  Active?: string
  RetryAt?: number
  RetryReason?: RetryReason
  IndexRetryAt?: number
  IndexRetryReason?: RetryReason
  Usage?: { Kind: 'payment' | 'interactive' | 'monitor' | 'archive'; Requests: number; HTTP429: number; HTTP403: number }[]
}
export interface WalletView {
  PaymentRevision: string
  BatchBusy?: boolean
  BatchTaskID?: string
  BatchReplayHash?: string
  BatchRentalRestore?: RentalPreset
  Quick: import('./QuickSettings').QuickView
  ExplorerAvailable?: boolean
  HistoryAvailable?: boolean
  ArchiveComplete?: boolean
  ArchiveEarliestAt?: number
  MonitorIssue?: ScanIssue
  ArchiveIssue?: ScanIssue
  API?: APISettings
  Rental?: RentalPreset
  WaitingRental?: Activity
  Syncing: boolean
  PINSet: boolean
  Unlocked: string[] | null
  Accounts: Account[] | null
  Open: Account
  Number: number
  Count: number
  AccountNames?: Record<number, string>
  Addresses: { EVM: string; TRON: string }
  Network: string
  Catalog: Network[]
  Suggestions: Asset[] | null
  HistoryBlocks: number
  RouteID: string
  RouteState: string
  RouteError: string
  Payments: Activity[] | null
  PaymentsRevision?: string
  Estimates?: Record<string, USDEstimate>
  Snapshot: {
    MonitorCheckedAt?: number
    ArchiveCheckedAt?: number
    Balances?: Record<string, { Value: string; At: number }>
    History?: Activity[]
    HistoryTotal?: number
    HistoryHasMore?: boolean
    HistoryAt: number
    HistoryRevision?: number
    Through?: number
    HistoryStart?: number
    HistoryComplete?: boolean
    IncomingStart?: number
    IncomingThrough?: number
    IncomingArchiveThrough?: number
    Activated?: boolean
    Resources?: TronResources
  }
}
export interface TransactionPage {
  History: Activity[]
  Offset: number
  Total: number
  Open: Account
  Number: number
  Network: string
  Asset: string
  FocusKey?: string
}
export interface TransferView extends WalletView {
  Transfer: { Hash: string; Asset: string; State: string; Warning?: string }
}
export interface Quote {
  QuickAllowed?: boolean
  QuickReason?: string
  LinkedTransfer?: Quote
  Authorized?: boolean
  FeeCeiling?: string
  ID: string
  Network: string
  Asset: string
  From: string
  To: string
  Amount: string
  Fee: string
  FeeDetail: string
  Tron?: { Resources: TronResources; Energy: number; ShortTRX?: boolean }
  Expires: number
}
export type Request = <T>(action: string, fields?: Record<string, unknown>) => Promise<T>
export class WalletRepairError extends Error {
  constructor(message: string, readonly id: string) { super(message) }
}
export class WalletAPIError extends Error {
  constructor(message: string, readonly retryAt: number, readonly accessDenied: boolean) { super(message) }
}
export const errorText = (err: unknown) => (err instanceof Error ? err.message : '钱包操作失败')
export const states: Record<string, string> = {
  offline: '离线',
  idle: '等待连接',
  ready: '已连接',
  connecting: '连接中',
  retrying: '重连中',
  degraded: '连接异常',
  'waiting-hostkey': '等待主机确认',
  failed: '失败',
  stopped: '已停止',
  unknown: '结果待确认',
  pending: '已广播',
  included: '已入块',
  confirmed: '已确认',
  replaced: '序号已被使用',
  expired: '已过期',
  unverified: '回执待核实',
}

export function useWallet(summary: boolean) {
  const [view, setView] = useState<WalletView | null>(null)
  const [problem, setProblem] = useState('')
  const [generation, setGeneration] = useState(0)
  const port = useRef<ReturnType<typeof Stream> | null>(null)
  const sequence = useRef(0)
  const summaryMode = useRef(summary)
  const poll = useRef<() => Promise<void>>()
  useEffect(() => {
    summaryMode.current = summary
    if (!summary) void poll.current?.()
  }, [summary])
  const isOpen = useRef(false)
  useEffect(() => {
    isOpen.current = !!view?.Open.ID
  }, [view?.Open.ID])
  const pending = useRef(new Map<number, { resolve: (value: any) => void; reject: (error: Error) => void }>())
  const request: Request = useCallback(
    (action, fields = {}) =>
      new Promise((resolve, reject) => {
        const socket = port.current
        if (!socket || socket.readyState !== socket.OPEN) {
          reject(new Error('钱包窗口尚未连接'))
          return
        }
        const Seq = ++sequence.current
        pending.current.set(Seq, { resolve, reject })
        try {
          socket.send(JSON.stringify({ ...fields, Action: action, Seq }))
        } catch {
          pending.current.delete(Seq)
          reject(new Error('钱包窗口连接已关闭'))
        }
      }),
    [],
  )
  useEffect(() => {
    let active = true
    const socket = Stream('wallet')
    port.current = socket
    const disconnect = () => {
      for (const task of pending.current.values()) task.reject(new Error('钱包窗口已关闭'))
      pending.current.clear()
      if (active) {
        setView(null)
        setProblem('钱包窗口连接已断开，请重新连接。')
      }
    }
    const update = async () => {
      if (socket.readyState !== socket.OPEN || pending.current.size !== 0) return
      try {
        const compact = summaryMode.current && isOpen.current
        const next = await request<WalletView>(compact ? 'summary-view' : 'view')
        if (active) {
          if (compact && !summaryMode.current) { void update(); return }
          setView(previous => {
            if (compact && previous?.Open.ID === next.Open.ID && previous.Number === next.Number && previous.Network === next.Network) {
              return { ...next, Payments: previous.Payments, Snapshot: { ...next.Snapshot, History: previous.Snapshot.History } }
            }
            return next
          })
          setProblem('')
        }
      } catch (err) {
        if (active) setProblem(errorText(err))
      }
    }
    socket.binaryType = 'arraybuffer'
    poll.current = update
    socket.onmessage = (event) => {
      const reply = JSON.parse(new TextDecoder().decode(event.data))
      const task = pending.current.get(reply.Seq)
      if (!task) return
      pending.current.delete(reply.Seq)
      if (reply.Error) {
        const retryAt = Number.isSafeInteger(reply.RetryAt) && reply.RetryAt > 0 ? reply.RetryAt : 0
        task.reject(reply.RepairID ? new WalletRepairError(reply.Error, reply.RepairID)
          : new WalletAPIError(reply.Error, retryAt, reply.AccessDenied === true))
      } else task.resolve(reply.Value)
    }
    socket.onopen = () => {
      void update()
    }
    socket.onclose = disconnect
    socket.onerror = disconnect
    const timer = window.setInterval(() => {
      if (isOpen.current) void update()
    }, 2200)
    return () => {
      active = false
      poll.current = undefined
      window.clearInterval(timer)
      socket.onmessage = socket.onopen = socket.onclose = socket.onerror = null
      port.current = null
      disconnect()
      socket.close()
    }
  }, [generation, request])
  return {
    view,
    setView,
    problem,
    request,
    refreshView: () => { void poll.current?.() },
    reopen: () => {
      setView(null)
      setProblem('')
      setGeneration((n) => n + 1)
    },
  }
}
