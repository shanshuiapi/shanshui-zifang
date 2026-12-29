import React from 'react'
import { createRoot } from 'react-dom/client'
import { NoticeContext } from '../src/components/Toast'
import { WalletPage } from '../src/wallet/WalletPage'
import { paymentKey } from '../src/wallet/AssetActivity'
import '../src/crystal.css'

const wallet = { ID: 'test-wallet', Name: '测试钱包' }
const owner = { bsc: '0x' + '11'.repeat(20), tron: 'T' + '1'.repeat(33) }
const recipient = { bsc: '0x' + '22'.repeat(20), tron: 'T' + '2'.repeat(33) }
const rental = { Address: 'T' + '3'.repeat(33), Amount: '2.5', Auto: true }
const networks = ['bsc', 'tron'].map(ID => {
  const Tron = ID === 'tron'
  const Native = Tron ? 'TRX' : 'BNB'
  return { ID, Name: ID.toUpperCase(), Tron, Native, Assets: [
    { Symbol: Native, Contract: '', Source: '', Decimals: Tron ? 6 : 18 },
    { Symbol: 'USDT', Contract: Tron ? 'T' + '4'.repeat(33) : '0x' + '44'.repeat(20), Source: '测试', Decimals: Tron ? 6 : 18 },
  ] }
})
const limits = {
  Single: '10', Total: '50', TrustedOnly: true,
  AllowRental: false, RentalSingle: '3', RentalTotal: '10', MaxFee: '0.0002',
}
const root = createRoot(document.getElementById('root'))
const passed = []
const notices = []
const commands = []
const check = (condition, message) => { if (!condition) throw Error(message) }
const find = selector => document.querySelector(selector)
const button = (name, container = document) => [...container.querySelectorAll('button')]
  .find(item => item.textContent.trim() === name || item.getAttribute('aria-label') === name)
const pin = () => find('.wallet-pin')
const modal = () => find('[role="dialog"]')
const sends = () => commands.filter(q => q.Action === 'send')
const passwordFree = () => modal()?.innerText.includes('本次转账无需密码')
const canConfirm = label => button(label)?.disabled === false
const quotes = () => commands.filter(q => q.Action === 'quote')
const rents = () => commands.filter(q => q.Action === 'quote-rental')
const pinChecks = () => commands.filter(q => q.Action === 'check-payment-pin')
const paymentActions = ['check-payment-pin', 'quote', 'quote-rental', 'send', 'check-rental']
const paymentFlow = () => commands.filter(q => paymentActions.includes(q.Action)).map(q => q.Action)
const pause = ms => new Promise(resolve => setTimeout(resolve, ms))
const amountField = '[aria-label="金额"]'
const payRent = `支付 ${rental.Amount} TRX 租金`
function press(name, container = document) {
  const element = button(name, container)
  check(element && !element.disabled, '操作不可用 ' + name)
  element.click()
}
function input(selector, value) {
  const element = find(selector)
  check(element && !element.disabled && !element.readOnly, '输入不可用 ' + selector)
  Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set.call(element, value)
  element.dispatchEvent(new Event('input', { bubbles: true }))
}
function enter(field, options = {}, repeated = false) {
  check(field && !field.disabled && !field.readOnly, '回车目标输入框不可用')
  field.focus()
  const keydown = extra => field.dispatchEvent(new KeyboardEvent('keydown', {
    key: 'Enter', code: 'Enter', keyCode: 13, bubbles: true, cancelable: true, ...extra,
  }))
  keydown(options)
  if (repeated) {
    keydown({ repeat: true })
    keydown({})
  }
}
async function until(test, label) {
  for (let attempt = 0; attempt < 220; attempt++) {
    if (test()) return
    await new Promise(resolve => setTimeout(resolve, 12))
  }
  throw Error(label + ' ' + notices.slice(-2).join(' ') + ' ' + document.body.innerText.slice(-620))
}

// Only the desktop transport is substituted. The real wallet, settings, send,
// rental and transaction views drive the complete sequence of commands.
let network = networks[0], quick, payments, energy, waitingRental, quote, original, onCheck, allowPair, quoteLifetime
let rejectNextAction, batchTaskID, usedRental, api, bscFee, shortTRX, rentalAt
const limitsToReturn = []
const heldReplies = new Map()
function holdReply(action) {
  check(!heldReplies.has(action), '重复拦截命令 ' + action)
  const held = {}
  heldReplies.set(action, held)
  return held
}
const token = () => network.Assets[1].Contract
const resources = () => ({ Energy: energy, EnergyLimit: energy, FreeBandwidth: 600, StakedBandwidth: 0, At: Date.now() })
function snapshot() {
  return {
    Open: wallet, Accounts: [wallet], Unlocked: [wallet.ID], Number: 1, Count: 1, PINSet: true, PaymentRevision: 'fixture-revision',
    Addresses: { EVM: owner.bsc, TRON: owner.tron }, Network: network.ID, Catalog: networks,
    BatchBusy: network.Tron && !!batchTaskID, BatchTaskID: network.Tron ? batchTaskID : '',
    BatchReplayHash: network.Tron && batchTaskID ? '3'.repeat(64) : '',
    Quick: quick, RouteID: 'fixture', RouteState: 'ready', Payments: payments, WaitingRental: waitingRental,
    Rental: network.Tron ? rental : undefined, HistoryAvailable: true, HistoryBlocks: 10000, API: api,
    Snapshot: { Balances: { [token()]: { Value: network.Tron ? '123.987654' : '123.987654321098765432' }, native: { Value: '1' } },
      History: [], Resources: network.Tron ? resources() : undefined },
  }
}
function quickDecision(transfer, rent) {
  if (!quick.Active || transfer.Asset !== token() || transfer.RentalHash) return { QuickAllowed: false }
  const { Limits, Contacts } = quick
  const denied = QuickReason => ({ QuickAllowed: false, QuickReason })
  if (transfer.Expires <= Date.now()) return denied('转账报价已过期')
  if (rent && rent.Expires <= Date.now()) return denied('租金报价已过期')
  if (Limits.TrustedOnly && !Contacts.some(row => row.Trusted && row.Address === transfer.To)) return denied('该收款人未获免密授权')
  if (Number(transfer.Amount) > Number(Limits.Single)) return denied('超过单笔免密上限 ' + Limits.Single + ' USDT')
  if (Number(transfer.Amount) > Number(quick.Remaining)) return denied('今日剩余免密额度仅 ' + quick.Remaining + ' USDT')
  if (rent && !Limits.AllowRental) return denied('本次免密未包含配套能量租赁')
  if (rent && Number(rent.Amount) > Number(Limits.RentalSingle)) return denied('超过单次免密租金上限 ' + Limits.RentalSingle + ' TRX')
  if (rent && Number(rent.Amount) > Number(quick.RemainingRental)) return denied('今日剩余免密租金额度仅 ' + quick.RemainingRental + ' TRX')
  if (Number(transfer.FeeCeiling) + Number(rent?.FeeCeiling || 0) > Number(Limits.MaxFee)) return denied('网络费上限超出免密设置')
  return { QuickAllowed: true }
}
function mockCommand(q, reply) {
  const id = network.ID
  if (q.Action === limitsToReturn[0]?.action) {
    const { wait, denied } = limitsToReturn.shift()
    return reply(undefined, '测试节点受限', { RetryAt: Date.now() + wait, AccessDenied: denied })
  }
  if (q.Action === rejectNextAction) {
    rejectNextAction = undefined
    return reply(undefined, q.Action === 'send' ? '转账报价已失效，请重新确认' : '节点暂时不可用')
  }
  if (q.Action === 'view' || q.Action === 'summary-view') return reply(snapshot())
  if (q.Action === 'check-payment-pin') {
    check(Object.keys(q).every(k => ['Seq', 'Action', 'ID', 'Number', 'Network', 'PaymentRevision', 'PIN'].includes(k)),
      '本地 PIN 校验携带了额外付款信息')
    if (q.PIN !== '123456') return reply(undefined, '支付 PIN 不正确，还可尝试 4 次')
    return reply(true)
  }
  if (q.Action === 'set-api') {
    check(q.ID === wallet.ID && q.Network === id && !q.PIN, '节点设置未绑定当前钱包和网络')
    const next = { Choices: api.Choices, Selected: q.Provider, Fallback: q.Fallback }
    if (q.Provider === 'custom') {
      next.RPC = q.RPC ? new URL(q.RPC).origin : api.RPC
      if (network.Tron) next.IndexerURL = q.IndexerURL ? new URL(q.IndexerURL).origin : api.IndexerURL || next.RPC
    }
    api = next
    return reply(snapshot())
  }
  if (q.Action === 'network') {
    network = networks.find(n => n.ID === q.Network)
    quick = { ...quick, Active: false, Contacts: [], Limits: limits }
    payments = []
    return reply(snapshot())
  }
  if (q.Action === 'cancel') return reply(true)
  if (q.Action === 'batch-list') return reply([])
  if (q.Action === 'transaction-page') {
    const history = payments.filter(p => p.Asset === q.Asset || !q.Asset)
    return reply({ Open: wallet, Number: 1, Network: id, Offset: 0, Asset: q.Asset || '',
      History: history, Total: history.length, FocusKey: history.length ? paymentKey(history[0]) : '' })
  }
  if (q.Action === 'quick-save' || q.Action === 'quick-enable') {
    const next = q.Quick[id]
    quick = { ...quick, ...next, Active: q.Action === 'quick-enable', Revision: next.Revision + 1,
      Remaining: String(Math.max(0, Number(next.Limits.Total) - Number(quick.Used))),
      RemainingRental: next.Limits.AllowRental ? String(Math.max(0, Number(next.Limits.RentalTotal) - usedRental)) : '' }
    return reply(snapshot())
  }
  if (q.Action === 'quick-disable') {
    quick = { ...quick, Active: false }
    return reply(snapshot())
  }
  if (q.Action === 'quote') {
    quote = {
      ID: 'quote-' + commands.length, Network: id, From: owner[id], To: q.To, Amount: q.Amount, Asset: q.Asset,
      Expires: Date.now() + quoteLifetime, Fee: network.Tron ? '0 TRX' : bscFee + ' BNB', FeeCeiling: network.Tron ? '12' : bscFee,
      RentalHash: q.RentalHash,
      Tron: network.Tron ? { Resources: resources(), Energy: 65000, ShortTRX: shortTRX } : undefined,
      Authorized: !!q.RentalHash && allowPair && energy >= 65000,
    }
    Object.assign(quote, quickDecision(quote))
    if (!q.RentalHash) original = quote
    return reply(quote)
  }
  if (q.Action === 'quote-rental') {
    const linked = q.QuoteID ? original : undefined
    if (q.Energy || q.QuoteID) {
      check(q.Energy === original.Tron.Energy, '租金与本次所需能量不符')
      if (original.Asset === token()) check(linked && q.QuoteID === linked.ID, '租金未绑定最新转账报价')
      else check(!q.QuoteID, '其他代币错误获得配套授权')
    }
    quote = { ID: 'rent-' + commands.length, Network: id, From: owner.tron, To: rental.Address, Amount: rental.Amount, Asset: 'native',
      Fee: '0 TRX', FeeCeiling: '0.35', LinkedTransfer: linked,
      Tron: { Resources: resources(), Energy: 0 }, Expires: Date.now() + 60000 }
    if (linked) Object.assign(quote, quickDecision(linked, quote))
    return reply(quote)
  }
  if (q.Action === 'send') {
    check(quote && q.QuoteID === quote.ID && quote.Expires > Date.now(), '提交了无效或过期的报价')
    check(q.UseQuick || q.UsePaired ? !q.PIN : q.PIN === '123456', '提交时 PIN 与授权方式不符')
    if (q.UseQuick) {
      check(quote.QuickAllowed && q.QuoteID === quote.ID, '使用免密签署了未授权的报价')
      const amount = Number((quote.LinkedTransfer || quote).Amount)
      if (quote.LinkedTransfer) usedRental += Number(quote.Amount)
      quick = { ...quick, Used: String(Number(quick.Used) + amount), Remaining: String(Number(quick.Remaining) - amount),
        RemainingRental: quick.Limits.AllowRental ? String(Number(quick.Limits.RentalTotal) - usedRental) : '' }
    }
    const hash = (network.Tron ? '' : '0x') + (quote.LinkedTransfer ? 'b' : 'c').repeat(64)
    const row = { ...quote, At: Date.now(), Hash: hash, Local: true, State: 'pending' }
    payments.unshift(row)
    if (quote.ID.startsWith('rent-')) {
      if (rentalAt !== undefined) row.At = rentalAt
      waitingRental = row
    }
    return reply({ ...snapshot(), Transfer: { Hash: hash, Asset: quote.Asset, State: 'pending' } })
  }
  if (q.Action === 'check-rental') {
    check(waitingRental && q.Hash === waitingRental.Hash, '未按原租单编号核对回执')
    // Hold the receipt to prove the second signature waits for a verified rental.
    onCheck = () => {
      energy = 65000
      waitingRental.State = 'confirmed'
      waitingRental = undefined
      reply(snapshot())
    }
    return
  }
  throw Error('未处理的命令 ' + q.Action)
}
window.walletTestStream = () => {
  const socket = { OPEN: 1, readyState: 1, close() {}, send(raw) {
    const q = JSON.parse(raw)
    // Keep credentials and endpoint paths out of test evidence.
    const { PIN, APIKey, RPC, IndexerURL, ...rest } = q
    commands.push({ ...rest, hasPIN: !!PIN, hasKey: !!APIKey, hasRPC: !!RPC, hasIndexer: !!IndexerURL })
    if (['check-payment-pin', 'quote', 'quote-rental', 'send'].includes(q.Action)) {
      check(q.PaymentRevision === 'fixture-revision' && q.ID === wallet.ID && q.Number === 1 && q.Network === network.ID,
        '付款请求缺少原确认身份或网络')
    }
    if (q.Action === 'quote' || q.Action === 'quote-rental') check(!PIN, '报价命令携带了支付 PIN')
    mockCommand(q, (value, error, flags) => {
      const data = new TextEncoder().encode(JSON.stringify({ Seq: q.Seq, Value: value, Error: error, ...flags })).buffer
      const deliver = () => queueMicrotask(() => socket.onmessage?.({ data }))
      // Delay only the reply. The original command has already reached the wallet.
      const held = heldReplies.get(q.Action)
      if (held) {
        heldReplies.delete(q.Action)
        held.release = deliver
      } else deliver()
    })
  } }
  queueMicrotask(() => socket.onopen?.())
  return socket
}

async function openWallet(key, tron = false, active = false, taskID = '', apiSettings, savedContacts) {
  api = apiSettings
  batchTaskID = taskID
  commands.length = 0
  limitsToReturn.length = 0
  notices.length = 0
  network = networks[tron ? 1 : 0]
  payments = []
  rentalAt = waitingRental = onCheck = rejectNextAction = quote = original = undefined
  bscFee = '0.00001'
  shortTRX = false
  energy = 0
  usedRental = 0
  allowPair = true
  quoteLifetime = 60000
  quick = {
    Contacts: savedContacts ?? (tron ? [
      ...Array.from('ABCDEFGHJKLMNPQRSTUVWXYZ', (letter, i) => ({ Name: `收款人 ${i + 1}`, Address: 'T' + letter.repeat(33), Trusted: false })),
      { Address: recipient.tron, Name: '测试收款', Trusted: true },
    ] : active ? [{ Address: recipient.bsc, Name: '测试收款', Trusted: true }] : []),
    Limits: { ...limits, AllowRental: active && tron, MaxFee: tron ? '20' : limits.MaxFee },
    Active: active, Supported: true, Revision: 1, Used: '0', Remaining: limits.Total, RemainingRental: active && tron ? limits.RentalTotal : '',
  }
  root.render(<React.StrictMode><main className="main" style={{ height: '100vh' }} key={key}>
    <NoticeContext.Provider value={message => notices.push(message)}>
      <WalletPage routes={[{ id: 'fixture', name: '测试链路' }]} ensureRoute={async () => true}
        browsers={[]} openBrowser={async () => {}} target={null} clearTarget={() => {}} />
    </NoticeContext.Provider>
  </main></React.StrictMode>)
  await until(() => commands.some(q => q.Action === 'view') && find(`button[aria-label^="钱包网络，${network.Name}"]`) && button('USDT') && !modal(), '钱包未就绪')
}
async function walletNodes() {
  const Choices = [
    { ID: 'trongrid', Name: 'TronGrid', KeyService: 'TronGrid', Indexer: 'TronGrid', Fallbacks: ['publicnode'] },
    { ID: 'publicnode', Name: 'PublicNode', KeyService: 'TronGrid', Indexer: 'TronGrid', Fallbacks: ['trongrid'] },
    { ID: 'tatum', Name: 'Tatum', KeyService: 'Tatum', Indexer: 'Tatum', RequireKey: true },
    { ID: 'custom', Name: '自定义', Indexer: '自定义' },
  ]
  const retry = Date.now() + 120000
  const retryTime = new Date(retry).toLocaleString('zh-CN', { hour12: false })
  await openWallet('api', true, false, '', { Selected: 'trongrid', HasKey: true, Choices,
    Fallback: 'publicnode', Active: 'publicnode', RetryAt: retry, IndexRetryAt: retry })
  async function open() {
    find(`button[aria-label^="钱包网络，${network.Name}"]`).click()
    await until(() => button('API 节点…'), '未找到 API 节点入口')
    press('API 节点…')
    await until(() => find('#wallet-api-settings'), '未打开 API 节点')
  }
  function select(name, value) {
    const field = find(`#wallet-api-settings select[name="${name}"]`)
    field.value = value
    field.dispatchEvent(new Event('change', { bubbles: true }))
  }
  async function save() {
    press('验证并保存')
    await until(() => !modal(), '节点设置未保存')
    return commands.filter(q => q.Action === 'set-api').at(-1)
  }
  const fallback = () => find('select[name="fallback"]')
  const status = () => find('#wallet-api-settings [role="status"]')?.innerText || ''
  const rpc = 'input[name="rpc"]', index = 'input[name="indexer"]'
  await open()
  check(fallback().value === 'publicnode' && fallback().options.length === 2 && status().includes('当前使用 PublicNode') &&
    status().includes('主节点和交易索引限流') && status().split(retryTime).length === 2 && modal().innerText.includes('手动重播'),
    '备用授权范围错误或重复提示同一次限流')
  select('fallback', '')
  const off = await save()
  check(off.Fallback === '' && !off.hasKey && !off.ClearKey, '关闭备用时误删原 Key 或重新授权')
  await open()
  check(!fallback().value, '自动开启了备用节点')
  select('fallback', 'publicnode')
  select('provider', 'tatum')
  await until(() => !fallback() && button('验证并保存').disabled, '未清空备用节点或跳过必填 Key')
  input('#wallet-api-settings input[type="password"]', 'synthetic-credential')
  select('provider', 'custom')
  await until(() => find(rpc), '缺少自定义 RPC 地址')
  check(!find(rpc).value && !fallback() && button('验证并保存').disabled, '自定义服务继承了其他服务的授权')
  for (const value of ['http://node.invalid', 'https://node.invalid/?token=foo', 'https://x:y@node.invalid', 'https://@node.invalid']) {
    input(rpc, value)
    await until(() => button('验证并保存').disabled && modal().querySelector('[role="alert"]'), '未阻止不合规地址')
  }
  input(rpc, 'https://rpc.invalid/private-route')
  input(index, 'https://index.invalid/private-index')
  check(find(rpc).type === 'password' && find(index).type === 'password', '地址路径未掩码')
  const custom = await save()
  check(custom.Provider === 'custom' && custom.hasRPC && custom.hasIndexer && !custom.hasKey && !custom.Fallback,
    '自定义节点携带了上一个服务商的授权')
  await open()
  check(!find(rpc).value && !find(index).value && find(rpc).placeholder.includes('rpc.invalid') &&
    find(index).placeholder.includes('index.invalid') && !modal().outerHTML.includes('private-'), '保存后回显了路径或未展示来源')
  const retain = await save()
  check(!retain.hasRPC && !retain.hasIndexer && retain.Provider === 'custom', '保留地址时写回了脱敏值')
  await open()
  input(rpc, 'https://second.invalid/another-path')
  check(modal().innerText.includes('共用地址的索引随 RPC 更新'), '未说明单独设置索引与共用 RPC 地址的差异')
  const edit = await save()
  check(edit.hasRPC && !edit.hasIndexer, '更新 RPC 时覆盖了原索引设置')
  await open()
  input(rpc, 'https://rpc.invalid/second-path')
  select('provider', 'publicnode')
  await until(() => fallback() && !fallback().value && !find(rpc), '切换服务后保留了敏感字段或备用许可')
  select('fallback', 'trongrid')
  const enabled = await save()
  check(enabled.Fallback === 'trongrid' && enabled.Provider === 'publicnode' && !enabled.hasRPC && !enabled.hasIndexer,
    '备用节点保存范围有误')
  await openWallet('api-index-only', true, false, '', { Selected: 'publicnode', Active: 'publicnode', Choices,
    Usage: [{ Kind: 'monitor', Requests: 13, HTTP429: 2, HTTP403: 1 }, { Kind: 'payment', Requests: 4, HTTP429: 0, HTTP403: 0 }],
    RetryAt: Date.now() - 1000, RetryReason: 'limit', IndexRetryAt: retry, IndexRetryReason: 'daily' })
  await open()
  check(status().includes('交易索引每日额度已用尽') && status().includes(retryTime) && !status().includes('主节点'),
    '索引额度耗尽时错误标记可用的 PublicNode 主节点')
  check(find('.wallet-api-counts summary')?.innerText.includes('17 次'), '节点请求统计总数不正确')
  find('.wallet-api-counts summary').click()
  check(Array.from(find('.wallet-api-counts tbody tr').cells, cell => cell.innerText).join('/') === '入账监控/13/2/1', '节点请求统计分类错误')
  select('provider', 'trongrid')
  await until(() => !status() && !find('.wallet-api-counts'), '更换服务后显示了原节点的限流状态或请求统计')
  press('取消')
  await until(() => !modal(), '未关闭 API 节点窗口')
  const ends = Date.now() + 1000
  await openWallet('api-unavailable', true, false, '', { Selected: 'trongrid', Fallback: 'publicnode', Active: 'publicnode', Choices,
    RetryAt: ends, RetryReason: 'unavailable', IndexRetryAt: ends, IndexRetryReason: 'unavailable' })
  await open()
  check(status().includes('主节点和交易索引暂时不可用') && status().includes('当前使用 PublicNode'), '未显示节点暂时不可用或备用状态')
  const requestCount = commands.length
  await until(() => !status() && find('#wallet-api-settings'), '冷却到期后提示或备用状态仍然可见')
  check(commands.length === requestCount && fallback().value === 'publicnode', '清理过期状态依赖额外请求或清除了备用许可')
  press('取消')
  await until(() => !modal(), '未关闭 API 节点窗口')
  passed.push('RPC fallback consent, cooldown reasons and expiry, custom HTTPS address masking and retained credentials')

  await openWallet('api-bsc', false, false, '', { Selected: 'default', Fallback: 'bnbchain', Choices: [
    { ID: 'default', Name: 'PublicNode', Indexer: 'SQD', Fallbacks: ['bnbchain'] },
    { ID: 'bnbchain', Name: 'BNB Chain 官方', Indexer: 'SQD', Fallbacks: ['default'] },
    { ID: 'custom', Name: '自定义', Indexer: 'SQD' },
  ] })
  await open()
  select('provider', 'custom')
  await until(() => find(rpc), '内置 EVM 网络缺少自定义 RPC')
  check(!find(index) && !fallback() && find(rpc).type === 'password' && modal().innerText.includes('SQD') &&
    !modal().innerText.includes('TronGrid') && button('验证并保存').disabled, '自定义 EVM RPC 显示了不适用的选项')
  input(rpc, 'https://node.invalid:8443/private-evm/')
  const evm = await save()
  check(evm.Network === 'bsc' && evm.hasRPC && !evm.hasIndexer && !evm.hasKey && !evm.Fallback, 'EVM 主节点意外覆盖索引或继承备用授权')
  await open()
  check(!find(rpc).value && find(rpc).placeholder.includes('node.invalid:8443') && !modal().outerHTML.includes('private-evm'),
    'EVM 设置回显了私密 RPC 路径')
  check(!(await save()).hasRPC, '保留 EVM 节点时覆盖了原来的完整地址')
  passed.push('Custom EVM RPC retains chain index and masks private paths')
}
function checkScroll(list) {
  list.scrollTop = list.scrollHeight
  check(list.scrollTop > 0 && list.offsetWidth - list.clientWidth > 2 && getComputedStyle(list).overflowY === 'auto',
    list.getAttribute('aria-label') + ' 缺少可见的独立滚动条')
}
async function openTransfer() {
  press('USDT')
  await until(() => button('USDT').getAttribute('aria-pressed') === 'true', '未选择 USDT')
  press('转账')
  await until(() => find('#wallet-send-to') && find('[aria-label="金额"]'), '未进入转账填写页')
}
async function fillPayment() {
  await openTransfer()
  await until(() => button('从地址簿选择收款地址'), '未显示地址簿')
  input('[aria-label="金额"]', '5')
  press('从地址簿选择收款地址')
  await until(() => find('[role="listbox"][aria-label="常用收款人"]'), '未显示收款人列表')
  const list = find('[role="listbox"][aria-label="常用收款人"]')
  if (network.Tron) checkScroll(list)
  input('[aria-label="搜索收款人"]', '测试收款')
  await until(() => list.querySelectorAll('[role="option"]').length === 1, '收款人筛选失败')
  list.querySelector('[role="option"]').click()
  await until(() => find('#wallet-send-to')?.value === recipient[network.ID], '未填入正确的收款地址')
  check(document.activeElement === find(amountField) && find('.payment-payee')?.innerText === '测试收款', '选择联系人后未显示备注或聚焦金额')
  check(find('[aria-label="金额"]').value === '5', '选择收款人后丢失金额')
}
// An old 500 ms idle timer used to quote automatically while typing. Check
// beyond that deadline as well as immediately after the edit or submission.
async function staysIdle(expected = []) {
  const verify = () => check(paymentFlow().join() === expected.join(), '发生了意外付款请求 ' + paymentFlow().join())
  verify()
  await pause(620)
  verify()
}
function checkForm(to = recipient[network.ID], amount = '5') {
  check(find('#wallet-send-form') && find('#wallet-send-to')?.value === to && find(amountField)?.value === amount,
    '转账表单丢失收款地址或金额')
}
function checkLocalForm() {
  const dialog = modal()
  check(!dialog.querySelector('.payment-steps, .payment-processing, .payment-fee, .payment-resource') &&
    !/手续费|网络费|费用|估算|能量|租金|租单/.test(dialog.innerText), '填写时显示了步骤、费用或租用进度')
}
async function fillDirect() {
  await openTransfer()
  input('#wallet-send-to', recipient[network.ID])
  input(amountField, '5')
  await Promise.resolve()
  checkForm()
}
async function processing(held) {
  await until(() => held.release && find('.payment-processing')?.checkVisibility(), '提交后未进入处理页')
  check(!find('#wallet-send-form') && !find('#wallet-send-to') && !pin(), '处理中仍保留付款输入框')
}
async function requireNewPIN(reason) {
  await until(() => find('#wallet-send-form') && pin() && !find('.payment-processing') &&
    (!reason || modal().innerText.includes(reason) || notices.some(text => text.includes(reason))), '未回到 PIN 填写页 ' + (reason || ''))
  checkForm()
  check(!passwordFree() && !pin().value && !canConfirm('确认转账'), '失败后沿用 PIN 或旧免密确认')
}
function invalidKeys(field) {
  for (const options of [{ isComposing: true }, { keyCode: 229 }, { repeat: true },
    { ctrlKey: true }, { altKey: true }, { metaKey: true }, { shiftKey: true }]) {
    enter(field, options)
  }
}
async function confirmTransfer() {
  await openWallet('bsc-enter-once')
  await fillDirect()
  const checked = holdReply('check-payment-pin')
  const estimated = holdReply('quote')
  input('.wallet-pin', '123456')
  enter(pin(), {}, true)
  await processing(checked)
  check(paymentFlow().join() === 'check-payment-pin', 'PIN 校验完成前请求了网络或重复验证')
  checked.release()
  await processing(estimated)
  window.dispatchEvent(new Event('blur'))
  await staysIdle(['check-payment-pin', 'quote'])
  estimated.release()
  await until(() => !modal() && sends().length, '第一次回车后仍需手动确认')
  check(paymentFlow().join() === 'check-payment-pin,quote,send' && sends()[0].QuoteID === original.ID &&
    sends()[0].hasPIN && !sends()[0].UseQuick, '重复按键触发多笔付款或使用了错误报价')
  passed.push('one Enter validates PIN locally, then sends once after a delayed quote despite repeated keys')
}

async function quoteCooldown() {
  const waiting = () => find('.payment-processing')?.textContent.includes('秒后重新查询')
  await openWallet('quote-cooldown')
  await fillDirect()
  limitsToReturn.push({ action: 'quote', wait: 1350 })
  input('.wallet-pin', '123456')
  enter(pin(), {}, true)
  await until(() => waiting() && canConfirm('取消'), '首次报价受限未显示可取消倒计时')
  check(!pin() && !sends().length && quotes().length === 1, '等待时重复付款或显示 PIN')
  await until(() => !modal() && sends().length, '短期限流结束后未继续原转账')
  check(paymentFlow().join() === 'check-payment-pin,quote,quote,send' && sends()[0].QuoteID === quote.ID &&
    quotes().every(q => q.To === recipient.bsc && q.Amount === '5') && sends()[0].hasPIN, '重查改变了金额、收款人或签名次数')
  passed.push('short cooldown retries only the original quote once and sends once')

  await openWallet('rent-quote-cancel', true)
  await fillDirect()
  limitsToReturn.push({ action: 'quote-rental', wait: 400 })
  input('.wallet-pin', '123456')
  enter(pin())
  await until(waiting, '租金报价受限没有倒计时')
  press('取消', modal())
  await until(() => !modal(), '未取消报价等待')
  await staysIdle(['check-payment-pin', 'quote', 'quote-rental'])
  passed.push('canceling the paired rent countdown discards the pending payment')

  await openWallet('paired-quote-limit', true, true)
  await fillDirect()
  limitsToReturn.push({ action: 'quote-rental', wait: 250 }, { action: 'quote', wait: 200 })
  enter(find(amountField))
  await until(() => onCheck, '租金报价冷却结束后未继续')
  check(rents().length === 2 && rents().every(q => q.QuoteID === original.ID) && sends().length === 1 && sends()[0].UseQuick,
    '重查租金丢失原报价或更改了免密授权')
  onCheck()
  await requireNewPIN('测试节点受限')
  await staysIdle(['quote', 'quote-rental', 'quote-rental', 'send', 'check-rental', 'quote'])
  passed.push('the paired token and rent share one retry budget across the receipt')

  for (const test of ['too-long', 'denied', 'expired', 'send']) {
    const linked = test === 'expired'
    await openWallet('no-retry-' + test, linked)
    await fillDirect()
    if (linked) quoteLifetime = 1500
    limitsToReturn.push({ action: linked ? 'quote-rental' : test === 'send' ? 'send' : 'quote',
      wait: test === 'too-long' ? 36000 : linked ? 3000 : 200, denied: test === 'denied' })
    input('.wallet-pin', '123456')
    enter(pin())
    await requireNewPIN(linked ? '等待期间过期' : '测试节点受限')
    const expected = ['check-payment-pin', 'quote']
    if (linked) expected.push('quote-rental')
    if (test === 'send') expected.push('send')
    await staysIdle(expected)
    check(!payments.length, '限流或授权失效后出现额外付款')
  }
  passed.push('long waits, denied access, expiring linked quotes and send failures never auto-retry')
}

async function receiptCooldown() {
  await openWallet('rent-receipt-cooldown', true)
  await fillDirect()
  limitsToReturn.push({ action: 'check-rental', wait: 550 }, { action: 'check-rental', wait: 200, denied: true })
  input('.wallet-pin', '123456')
  enter(pin())
  await until(() => modal()?.innerText.includes('自动检查原租单'), '租单没有按节点冷却时间等待')
  check(button('检查到账')?.disabled && sends().length === 1, '冷却期间允许提前查询或再次付款')
  await until(() => modal()?.innerText.includes('已暂停自动检查') && canConfirm('检查到账'), '拒绝授权后仍自动查询租单')
  await staysIdle(['check-payment-pin', 'quote', 'quote-rental', 'send', 'check-rental', 'check-rental'])
  press('检查到账')
  await until(() => onCheck, '手动检查未恢复原租单核验')
  onCheck()
  await until(() => !modal() && sends().length === 2, '正确租单回执后未完成原转账')
  check(rents().length === 1 && sends()[1].UsePaired, '租单核验重试导致重复租用或错误授权')
  passed.push('rental receipt honors the node deadline, stops on access denial and resumes on manual check')
}

async function receiptDeadline() {
  await openWallet('rent-expired-receipt', true)
  await fillDirect()
  rentalAt = Date.now() - 301_000
  allowPair = false
  input('.wallet-pin', '123456')
  enter(pin())
  const paused = () => modal()?.innerText.includes('已满 5 分钟') && canConfirm('检查到账')
  await until(paused, '旧租单重新开启了自动查询')
  check(!paymentFlow().includes('check-rental'), '旧租单打开时不应查询节点')
  limitsToReturn.push({ action: 'check-rental', wait: 450 })
  press('检查到账')
  await until(() => modal()?.innerText.includes('后可手动检查原租单') && button('检查到账')?.disabled, '手动查询没有遵守节点冷却')
  await until(paused, '冷却结束后没有恢复手动检查')
  await staysIdle(['check-payment-pin', 'quote', 'quote-rental', 'send', 'check-rental'])
  press('检查到账')
  await until(() => onCheck, '旧租单无法手动核对')
  onCheck()
  await requireNewPIN()
  check(sends().length === 1 && rents().length === 1 && quotes().at(-1).RentalHash === payments[0].Hash,
    '旧租单再次支付租金、丢失原哈希或沿用失效授权')
  passed.push('expired rent stays manual through cooldown and still requires a valid paired grant')
}

async function receiptBackoff() {
  await openWallet('rent-error-backoff', true)
  await fillDirect()
  rentalAt = 0
  const delays = []
  const realNow = Date.now
  const realTimer = window.setTimeout
  let now = realNow()
  // Run the five-minute receipt schedule without delaying the Edge test suite.
  Date.now = () => now
  window.setTimeout = (callback, ms, ...args) => {
    if (!(ms >= 4000 && ms <= 60_000)) return realTimer(callback, ms, ...args)
    delays.push(ms)
    return realTimer(() => { now += ms; callback(...args) }, 0)
  }
  try {
    for (let i = 0; i < 8; i++) limitsToReturn.push({ action: 'check-rental', wait: 0 })
    input('.wallet-pin', '123456')
    enter(pin())
    await until(() => modal()?.innerText.includes('已满 5 分钟') && canConfirm('检查到账'), '缺失交易时间的租单没有按首次显示时间停止')
    check(delays.join() === '8000,16000,32000,60000,60000,60000,60000,4000', '租单查询退避或截止时间错误 ' + delays)
    check(!limitsToReturn.length && !onCheck && sends().length === 1 && notices.filter(text => text.includes('测试节点受限')).length === 1,
      '连续查询失败重复提示、额外查询或重复付款')
  } finally {
    Date.now = realNow
    window.setTimeout = realTimer
  }
  passed.push('rental read failures back off to one minute and stop five minutes from first display without a timestamp')
}

async function wrongPIN() {
  await openWallet('bsc-wrong-pin')
  await fillDirect()
  input('.wallet-pin', '000000')
  enter(pin(), {}, true)
  await requireNewPIN('支付 PIN 不正确')
  await staysIdle(['check-payment-pin'])
  check(document.activeElement === pin(), '错误 PIN 返回表单后未聚焦支付 PIN')
  input('.wallet-pin', '123456')
  await until(() => canConfirm('确认转账'), '输入正确 PIN 后未恢复确认操作')
  check(pinChecks().length === 1 && !quotes().length, '仅输入新 PIN 就启动了重试')
  enter(pin())
  await until(() => !modal() && sends().length, '更正 PIN 后无法继续转账')
  check(paymentFlow().join() === 'check-payment-pin,check-payment-pin,quote,send' && sends()[0].hasPIN,
    'PIN 出错后查询了网络或重复发送')
  passed.push('invalid PIN stays local and clears only the PIN, a new confirmation can retry')
}

async function quickEnter(highFee) {
  await openWallet('bsc-enter-quick-' + highFee, false, true)
  if (highFee) bscFee = '0.001'
  const held = holdReply('quote')
  await fillDirect()
  await until(() => !pin() && passwordFree(), '受信收款人未在本地显示免密提示')
  const amount = find(amountField)
  invalidKeys(amount)
  await staysIdle()
  enter(amount, {}, true)
  await processing(held)
  check(paymentFlow().join() === 'quote', '免密确认重复报价或错误校验 PIN')
  held.release()
  if (highFee) {
    await requireNewPIN('网络费上限超出免密设置')
    await staysIdle(['quote'])
    check(document.activeElement === pin(), '实际网络费超限返回表单后未聚焦支付 PIN')
    input('.wallet-pin', '123456')
    await until(() => canConfirm('确认转账'), '输入 PIN 后未恢复确认操作')
    check(!sends().length && !pinChecks().length, '仅补全 PIN 就执行了旧免密确认')
    enter(pin())
  }
  await until(() => !modal() && sends().length, '金额框回车或补输 PIN 回车后未付款')
  check(paymentFlow().join() === (highFee ? 'quote,check-payment-pin,quote,send' : 'quote,send') &&
    sends()[0].QuoteID === quote.ID && sends()[0].hasPIN === highFee && !!sends()[0].UseQuick === !highFee,
    '费用核实后支付授权方式错误或重复付款')
  passed.push(highFee ? 'network fee over the quick limit requires a fresh PIN submission' :
    'Enter in the amount field authorizes one eligible quick payment without PIN validation')
}

async function existingRentalOnly() {
  await openWallet('tron-existing-rental', true)
  await fillDirect()
  input('.wallet-pin', '123456')
  enter(pin())
  await until(() => onCheck && sends().length === 1, '未进入配套租金回执页')
  press('查看租金交易')
  await until(() => !modal() && find('[aria-label="钱包交易记录"]'), '未打开租金交易')
  check(commands.some(q => q.Action === 'cancel'), '离开配套付款未撤销授权')
  press('资产')
  await until(() => button('USDT'), '没有返回资产页')
  onCheck = undefined
  const before = paymentFlow()
  await fillDirect()
  checkLocalForm()
  await staysIdle(before)
  input('.wallet-pin', '123456')
  enter(pin())
  await until(() => button('查看已有租单'), '缺少已有租单入口')
  check(!button('先租用能量'), '已有租单仍显示重复租用入口')
  press('查看已有租单')
  await until(() => onCheck, '没有核对已有租单')
  onCheck()
  await requireNewPIN()
  await staysIdle([...before, 'check-payment-pin', 'quote', 'check-rental'])
  check(sends().length === 1 && rents().length === 1 && !pin()?.value, '查看已有租单造成重复付款或复用 PIN')
  if (modal()) press('关闭', modal())
  await until(() => !modal(), '未退出原租单')
  passed.push('viewing an existing TRON lease checks its receipt without triggering payment')
}

async function confirmByButton(outcome, holdAt = 'quote') {
  const tron = holdAt === 'quote-rental'
  await openWallet('submit-' + outcome + '-' + holdAt, tron)
  const held = holdReply(holdAt)
  const expected = ['check-payment-pin']
  if (holdAt !== 'check-payment-pin') expected.push('quote')
  if (tron) expected.push('quote-rental')
  if (outcome === 'error') rejectNextAction = 'quote'
  if (outcome === 'expired') quoteLifetime = -1
  await fillDirect()
  input('.wallet-pin', '123456')
  await until(() => canConfirm('确认转账'), '填写后无法点击确认转账')
  const confirm = button('确认转账')
  confirm.click()
  confirm.click()
  await processing(held)
  check(paymentFlow().join() === expected.join(), '重复点击导致重复验证或报价')
  if (outcome === 'cancel') {
    press(canConfirm('取消') ? '取消' : '关闭', modal())
    await until(() => !find('.payment-processing'), '未能取消等待中的转账')
  }
  held.release()
  if (outcome === 'success') {
    await until(() => !modal() && sends().length, '点击确认后报价完成仍需再次手动提交')
    check(paymentFlow().join() === 'check-payment-pin,quote,send' && sends()[0].QuoteID === quote.ID && sends()[0].hasPIN,
      '点击确认使用了错误报价或重复付款')
    passed.push('double click submits exactly one transfer after PIN validation and quoting')
    return
  }
  if (outcome !== 'cancel') await requireNewPIN(outcome === 'error' ? '节点暂时不可用' : undefined)
  await staysIdle(expected)
  if (modal()) press('关闭', modal())
  await until(() => !modal(), '未能关闭转账窗口')
  passed.push('submission discarded after ' + outcome + ' at ' + holdAt + ', no late payment or automatic retry')
}

function checkDefaultLimits() {
  const form = find('#wallet-quick-form')
  const fields = [...form.querySelectorAll('input[inputmode="decimal"], input[type="number"]')].filter(field => field.checkVisibility())
  check(fields.length === 2 && fields[0].closest('label').innerText.includes('单笔免密上限（USDT）') &&
    fields[1].closest('label').innerText.includes('每日免密上限（USDT）'), '免密配置默认应只展示单笔和每日两项额度')
  const advanced = form.querySelector('details.quick-advanced')
  check(advanced && !advanced.open && advanced.querySelector('input[inputmode="decimal"]'), '网络费上限应默认折叠')
}

async function earlyTransferPIN() {
  await openWallet('bsc-early-pin')
  await openTransfer()
  check(pin() && !original, '未开启免密时应在首屏显示支付 PIN')
  input('#wallet-send-to', '0x123')
  input(amountField, '5')
  input('.wallet-pin', '123456')
  enter(pin())
  await until(() => notices.includes('请核对收款地址'), '提交无效地址时缺少提示')
  check(document.activeElement === find('#wallet-send-to'), '无效地址未定位到地址输入框')
  input('#wallet-send-to', recipient.bsc)
  input(amountField, '0.0000000000000000001')
  input('.wallet-pin', '123456')
  enter(pin())
  await until(() => notices.includes('请核对金额和资产精度'), '提交超出资产精度的金额时缺少提示')
  check(document.activeElement === find(amountField), '金额精度错误未定位到金额输入框')
  check(!paymentFlow().length, '无效输入触发了付款请求')
  input(amountField, '5')
  input('.wallet-pin', '123456')
  invalidKeys(pin())
  await staysIdle()
  checkLocalForm()
  check(pin()?.value === '123456' && !pin().disabled && !pin().readOnly, '输入法或长按误确认转账，或清空了 PIN')
  input(amountField, '6')
  await until(() => pin()?.value === '', '修改金额未清空 PIN')
  input('.wallet-pin', '123456')
  const nextAddress = '0x' + '33'.repeat(20)
  input('#wallet-send-to', nextAddress)
  await until(() => pin()?.value === '', '修改收款地址未清空 PIN')
  input('.wallet-pin', '123456')
  window.dispatchEvent(new Event('blur'))
  await until(() => pin()?.value === '', '失焦未清空未提交的 PIN')
  input('.wallet-pin', '123456')
  await staysIdle()
  check(!commands.some(q => q.hasPIN), '确认前外发了 PIN')
  press('确认转账')
  await until(() => !modal() && sends().length === 1, '手动确认后未转账')
  check(original.To === nextAddress && original.Amount === '6' && paymentFlow().join() === 'check-payment-pin,quote,send' &&
    sends()[0].hasPIN && !sends()[0].UseQuick && sends()[0].QuoteID === original.ID, '支付 PIN 未绑定最终地址或金额')
  passed.push('typing and modifying a transfer stays local, IME and modified Enter never submit, edits and blur clear PIN')
}

async function localBalance() {
  const second = '0x' + 'Aa'.repeat(20)
  await openWallet('balance-and-picker', false, true, '', undefined, [
    { Address: recipient.bsc, Name: '测试收款', Trusted: true }, { Address: second, Name: '第二位', Trusted: false },
  ])
  press('转账')
  await until(() => find('#wallet-send-form'), '未进入主币付款')
  check(!button('填入全部代币余额'), '未预扣费用时为主币提供了全部填入')
  press('取消', modal())
  await until(() => !modal(), '主币弹窗未关闭')
  await openTransfer()
  input('#wallet-send-to', ` ${second.toLowerCase()} `)
  await until(() => find('.payment-payee')?.innerText === '第二位', '地址大小写不同未识别已保存的联系人')
  press('从地址簿选择收款地址')
  await until(() => find('[aria-label="搜索收款人"]'), '地址簿未就绪')
  const search = find('[aria-label="搜索收款人"]')
  invalidKeys(search)
  check(search.isConnected, '合成输入或组合键误选联系人')
  check(find('[role="option"][data-highlighted="true"]')?.value === second, '默认选中了错误的联系人')
  enter(search)
  await until(() => document.activeElement === find(amountField) && find(amountField), '未进入金额框')
  check(find('#wallet-send-to').value === second, '回车替换了原收款人')
  input('#wallet-send-to', recipient.bsc)
  input(amountField, '5')
  await until(passwordFree, '输入受信人的免密金额没有提示')
  press('填入全部代币余额')
  await until(() => pin() && !passwordFree(), '全部填入没有重新判断免密条件')
  checkForm(recipient.bsc, '123.987654321098765432')
  check(document.activeElement === find(amountField), '填入余额后未聚焦金额')
  input('.wallet-pin', '123456')
  press('填入全部代币余额')
  await until(() => !pin().value, '金额快捷操作保留了原 PIN')
  input('#wallet-send-to', owner.bsc)
  await until(() => !find('.payment-payee'), '修改收款地址后仍显示原联系人')
  await staysIdle()
  press('取消', modal())
  await until(() => !modal(), '未关闭转账')
  passed.push('keyboard selection, exact token balance fill and local authorization refresh without payment')
}

async function standaloneRentalPIN(byKey) {
  await openWallet('tron-standalone-rental-' + byKey, true, true)
  const held = holdReply('quote-rental')
  press('租用能量')
  await until(() => pin() && button(payRent), '单独租用能量未在首屏显示 PIN 或本地租金')
  check(!canConfirm(payRent) && !passwordFree(), '单独租金误用配套免密')
  input('.wallet-pin', '123456')
  invalidKeys(pin())
  await staysIdle()
  check(pin()?.value === '123456' && canConfirm(payRent), '租金 PIN 丢失或无法确认')
  if (byKey) enter(pin(), {}, true)
  else press(payRent)
  await processing(held)
  check(paymentFlow().join() === 'check-payment-pin,quote-rental' && !quote.LinkedTransfer,
    '单独租金未先核实 PIN 或误用配套授权')
  held.release()
  await until(() => onCheck, '单独租金未进入回执核实')
  check(sends().length === 1 && sends()[0].hasPIN && !sends()[0].UseQuick && sends()[0].QuoteID === quote.ID,
    '单独租金未使用原 PIN 或报价')
  onCheck()
  await until(() => !modal(), '单独租金回执后未关闭')
  check(paymentFlow().join() === 'check-payment-pin,quote-rental,send,check-rental', '单独租金触发额外付款或重复报价')
  passed.push('standalone TRON rent stays local until PIN confirmation via ' + (byKey ? 'Enter' : 'button'))
}

async function bscPayment() {
  await openWallet('bsc')
  press('地址簿与支付')
  await until(() => button('添加收款人'), '未进入地址簿')
  press('添加收款人')
  await until(() => find('.quick-contact'), '未添加联系人')
  input('.quick-contact-head input:not([type])', '测试收款')
  input('.quick-contact input[maxlength="64"]', recipient.bsc)
  await until(() => !find('.quick-contact input[type=checkbox]').disabled, '地址未生效')
  check(!pin(), '普通备注不应要求支付 PIN')
  find('.quick-contact input[type=checkbox]').click()
  await until(pin, '修改信任名单需 PIN')
  input('.wallet-pin', '123456')
  input('.quick-contact input[maxlength="64"]', owner.bsc)
  await until(() => !find('.quick-contact input[type=checkbox]').checked && !pin(), '更新地址后未清理信任状态')
  input('.quick-contact input[maxlength="64"]', recipient.bsc)
  find('.quick-contact input[type=checkbox]').click()
  await until(pin, '重新标记信任未显示 PIN')
  check(!pin().value, '此前 PIN 被意外复用')
  input('.wallet-pin', '123456')
  press('保存地址簿')
  await until(() => !modal(), '保存地址簿失败')
  const save = commands.find(q => q.Action === 'quick-save')
  check(save.hasPIN && save.Quick.bsc.Contacts[0].Address === recipient.bsc && save.Quick.bsc.Contacts[0].Trusted, '保存的联系人或 PIN 状态错误')
  press('地址簿与支付')
  await until(() => button('开启免密'), '未展示免密配置')
  checkDefaultLimits()
  input('.wallet-pin', '123456')
  input('.quick-grid input[inputmode=decimal]', '8')
  await until(() => !pin().value, '修改额度后保留了旧 PIN')
  input('.wallet-pin', '123456')
  press('开启免密')
  await until(() => button('免密中 · 支付设置') && !modal(), '授权未生效')
  const grant = commands.find(q => q.Action === 'quick-enable')
  check(grant.hasPIN && grant.Number === 1 && grant.ID === wallet.ID && grant.Network === 'bsc' && grant.Quick.bsc.Limits.Single === '8', '授权对象或额度错误')
  check(!('Minutes' in grant.Quick.bsc.Limits) && !('Count' in grant.Quick.bsc.Limits), '授权仍携带旧的时间或笔数限制')
  await fillPayment()
  check(!pin() && passwordFree(), '额度内未显示本地免密提示')
  const amount = find(amountField)
  amount.focus()
  input(amountField, '12')
  await until(() => pin() && !passwordFree(), '超限后未恢复 PIN')
  check(document.activeElement === amount, '输入超限金额时弹出的 PIN 抢走了金额框焦点')
  check(modal().innerText.includes('超过单笔免密上限 8 USDT'), '超限未显示本次授权的单笔上限')
  input('.wallet-pin', '123456')
  await staysIdle()
  input(amountField, '5')
  await until(() => canConfirm('确认转账') && !pin() && passwordFree(), '改回额度内金额后未恢复免密')
  await staysIdle()
  press('确认转账')
  await until(() => !modal() && sends().length && find('[aria-label="钱包交易记录"]'), '支付后未定位交易')
  check(paymentFlow().join() === 'quote,send' && sends()[0].UseQuick && !sends()[0].hasPIN && sends()[0].QuoteID === original.ID,
    '免密提交未绑定最终报价或仍然携带 PIN')
  press('转账任务')
  await until(() => modal()?.getAttribute('aria-label') === '转账任务' && button('新建任务', modal()) &&
    !button('新建任务', modal()).disabled && commands.some(q => q.Action === 'batch-list'), '未打开任务弹窗')
  const list = commands.find(q => q.Action === 'batch-list')
  check(list.ID === wallet.ID && list.Number === 1 && list.Network === 'bsc', '任务请求账户错误')
  press('关闭', modal())
  await until(() => !modal() && find('[aria-label="钱包交易记录"] [data-selected="true"]'), '关闭任务未返回选中的交易')
  check(find('[aria-label="筛选交易资产"]').value === token(), '关闭任务后交易资产筛选丢失')
  press('免密中 · 支付设置')
  await until(() => button('关闭免密'), '没有关闭免密入口')
  check(modal().innerText.includes('已用 5 USDT') && modal().innerText.includes('今日剩余 45 USDT'), '首次免密付款后未显示当日用量')
  input('.quick-limits label:nth-child(2) input', '9')
  input('.wallet-pin', '123456')
  press('更新免密')
  await until(() => !modal() && quick.Limits.Total === '9', '每日免密上限未更新')
  press('免密中 · 支付设置')
  await until(() => button('关闭免密'), '未进入更新后的免密设置')
  check(modal().innerText.includes('已用 5 USDT') && modal().innerText.includes('今日剩余 4 USDT'), '更新免密重置了今日已用额度')
  press('关闭免密')
  await until(() => !modal() && button('地址簿与支付'), '关闭免密后未恢复默认状态')
  passed.push('wallet task entry, trusted address editing, local limits, one manual quick payment and revocation')
  press('地址簿与支付')
  await until(() => button('开启免密'), '关闭后无法重新开启免密')
  check(modal().innerText.includes('已用 5 USDT') && modal().innerText.includes('今日剩余 4 USDT'), '关闭免密后今日用量消失')
  input('.wallet-pin', '123456')
  press('开启免密')
  await until(() => !modal() && quick.Active, '未恢复免密')
  press('资产')
  await until(() => button('USDT'), '未返回资产列表')
  press('USDT')
  await until(() => button('USDT').getAttribute('aria-pressed') === 'true', '未选中 USDT')
  press('转账')
  await until(() => find('#wallet-send-to') && modal().innerText.includes('今日剩余 4 USDT'), '重开后转账页未保留今日剩余额度')
  input('#wallet-send-to', recipient.bsc)
  input('[aria-label="金额"]', '5')
  await until(() => pin() && modal().innerText.includes('今日剩余免密额度仅 4 USDT'), '超过今日剩余额度时未提示并要求 PIN')
  check(!passwordFree(), '超过今日免密额度后仍显示免密承诺')
  input('[aria-label="金额"]', '4')
  await until(() => canConfirm('确认转账') && !pin() && passwordFree() && modal().innerText.includes('今日剩余 4 USDT'), '刚好用满今日余额时无法免密')
  await staysIdle(['quote', 'send'])
  check(quick.Used === '5', '填写金额时错误地扣减了额度')
  press('关闭')
  await until(() => !modal(), '未关闭每日额度报价页')
  passed.push('single and daily inputs, usage survives grant update and re-enable, exact daily boundary remains eligible')
}

async function combinedGrant() {
  await openWallet('combined-grant')
  press('地址簿与支付')
  await until(() => button('添加收款人'), '无法编辑名单')
  press('添加收款人')
  await until(() => find('.quick-contact'), '未添加收款人')
  input('.quick-contact-head input:not([type])', '测试收款')
  input('.quick-contact input[maxlength="64"]', recipient.bsc)
  await until(() => !find('.quick-contact input[type=checkbox]').disabled, '地址未生效')
  find('.quick-contact input[type=checkbox]').click()
  await until(() => button('继续设置免密'), '新增受信人后缺少免密入口')
  press('继续设置免密')
  await until(() => button('开启免密') && modal().innerText.includes(recipient.bsc), '未展示新增的受信地址')
  input('.quick-grid input[inputmode=decimal]', '7')
  input('.wallet-pin', '123456')
  press('地址簿')
  await until(() => find('.quick-contact input[type=checkbox]')?.checked && !pin().value, '切换名单未保留受信人或未清空 PIN')
  press('小额免密')
  await until(() => find('.quick-limits input')?.value === '7', '切换后额度丢失')
  input('.wallet-pin', '123456')
  press('开启免密')
  await until(() => !modal() && quick.Active, '合并授权未生效')
  check(commands.filter(q => q.hasPIN).length === 1 && !commands.some(q => q.Action === 'quick-save') && !sends().length,
    '合并授权时重复使用 PIN、单独保存或触发了付款')
  await fillPayment()
  check(!pin() && passwordFree(), '合并设置未用于转账')
  await staysIdle()
  press('关闭')
  await until(() => !modal(), '未关闭合并设置的报价页')
  passed.push('address book and limits share one authorization, tab changes clear PIN and retain edits')
}

async function inlineBscGrant() {
  await openWallet('bsc-inline')
  press('USDT')
  await until(() => button('USDT').getAttribute('aria-pressed') === 'true', '未选择 USDT')
  press('转账')
  await until(() => button('开启免密'), '转账填写页缺少免密入口')
  input('#wallet-send-to', recipient.bsc)
  input('[aria-label="金额"]', '6')
  press('开启免密')
  await until(() => find('#wallet-quick-form') && button('开启免密'), '未直接进入免密设置')
  press('取消')
  await until(() => find('#wallet-send-to')?.value === recipient.bsc && find('[aria-label="金额"]').value === '6', '取消设置后丢失转账信息')
  await staysIdle()
  check(pin(), '未设置免密时应要求支付 PIN')
  input('.wallet-pin', '123456')
  press('开启免密')
  const trust = '[aria-label="允许当前收款人免密"]'
  const note = '[aria-label="当前收款人备注"]'
  await until(() => find(trust), '未展示当前收款人的授权选项')
  check(!pin().value, '转账 PIN 被带入支付设置')
  check(!find(trust).checked && button('开启免密').disabled, '新地址未经选择就已受信')
  find(trust).click()
  await until(() => find(note), '新收款人缺少备注字段')
  input(note, '本次收款')
  input('.quick-grid input[inputmode=decimal]', '7')
  input('.wallet-pin', '123456')
  press('开启免密')
  await until(() => canConfirm('确认转账') && passwordFree() && button('管理免密') && !pin(), '授权后未返回免密填写页')
  const actions = commands.filter(q => q.Action === 'quick-enable' || q.Action === 'quick-save')
  check(actions.length === 1 && actions[0].Action === 'quick-enable' && actions[0].hasPIN, '地址簿与限额应使用一次 PIN 授权')
  const profile = actions[0].Quick.bsc
  check(profile.Limits.Single === '7' && profile.Limits.TrustedOnly && profile.Contacts.length === 1 &&
    profile.Contacts[0].Address === recipient.bsc && profile.Contacts[0].Name === '本次收款' && profile.Contacts[0].Trusted, '授权丢失收款人或放宽了范围')
  checkForm(recipient.bsc, '6')
  await staysIdle()
  input('#wallet-send-to', '0x' + '33'.repeat(20))
  await until(() => pin() && modal().innerText.includes('该收款人未获免密授权'), '地址簿中存在其他受信地址时误放行新地址')
  check(!passwordFree() && !paymentFlow().length, '变更收款人时保留了免密承诺或发起付款')
  press('关闭')
  await until(() => !modal(), '未关闭 BSC 免密转账')
  passed.push('BSC inline trust and limits in one PIN grant, fresh review, and a different recipient requires PIN')
}

async function inlineTronRentalGrant() {
  await openWallet('tron-inline-rental', true)
  press('地址簿与支付')
  await until(() => button('开启免密'), '未进入 TRON 免密设置')
  checkDefaultLimits()
  input('.wallet-pin', '123456')
  press('开启免密')
  await until(() => !modal() && quick.Active, '初始 TRON 免密授权未生效')
  await fillPayment()
  await staysIdle()
  checkLocalForm()
  press('管理免密')
  await until(() => button('更新免密'), '配套租金确认页未打开免密设置')
  check(!pin().value, '转账 PIN 被带入支付设置')
  const advanced = find('details.quick-advanced')
  if (!advanced.open) advanced.querySelector('summary').click()
  const allowRental = advanced.querySelector('.quick-fee input[type="checkbox"]')
  check(allowRental && !allowRental.checked, '租金授权默认选中')
  allowRental.click()
  await until(() => find('.quick-provider')?.innerText.includes(rental.Address), '未展示将绑定的租金地址')
  input('.wallet-pin', '123456')
  press('更新免密')
  await until(() => canConfirm('确认转账') && !pin() && passwordFree(), '更新免密后未返回配套填写页')
  const grant = commands.filter(q => q.Action === 'quick-enable').at(-1)
  check(grant.hasPIN && grant.To === rental.Address && grant.Amount === rental.Amount && grant.Quick.tron.Limits.AllowRental,
    '租金授权未绑定原服务和租金')
  checkForm()
  await staysIdle()
  press('关闭')
  await until(() => !modal(), '未关闭租金确认窗口')
  passed.push('TRON paired rental settings and authorization preserve the form without checking PIN or quoting a payment')
}

async function manualRental() {
  rental.Auto = false
  try {
    for (const rent of [false, true]) {
      await openWallet('manual-rent-' + rent, true, true)
      await fillPayment()
      checkLocalForm()
      check(!button('先租用能量') && !button('直接转账'), '提交前出现了仅应在能量不足时显示的选择')
      await staysIdle()
      press('确认转账')
      await until(() => button('先租用能量') && button('直接转账') && button('返回转账'), '缺少手动租用、直接转账或返回入口')
      check(paymentFlow().join() === 'quote', '未选择付款方式就发起了租金或付款')
      press('返回转账')
      await until(() => find('#wallet-send-form'), '未返回转账填写页')
      checkForm()
      input(amountField, '6')
      await staysIdle(['quote'])
      shortTRX = rent
      press('确认转账')
      await until(() => button('先租用能量'), '修改后未重新核对能量')
      check(!!button('直接转账') === !shortTRX, '直接转账入口未反映 TRX 余额')
      check(original.Amount === '6' && !sends().length, '修改后沿用旧报价或提前付款')
      if (rent) {
        press('先租用能量')
        await until(() => onCheck, '选择先租用后未提交租金')
        check(sends().length === 1 && rents().length === 1 && rents()[0].QuoteID === original.ID, '手动租用绑定了错误的转账')
        onCheck()
        await until(() => !modal() && sends().length === 2, '手动租用后未完成转账')
        check(sends()[1].UsePaired && !pinChecks().length, '手动配套续付未使用原授权')
      } else {
        press('直接转账')
        await until(() => !modal() && sends().length === 1, '直接转账未完成')
        check(!rents().length && sends()[0].UseQuick && sends()[0].QuoteID === original.ID, '直接转账触发租金或错误授权')
      }
    }
    passed.push('manual TRON energy choice after submission, return and edit, direct and paired payments')
  } finally {
    rental.Auto = true
  }
}

async function tronBusy() {
  await openWallet('tron-busy', true, false, 'active-task')
  check(button('转账').disabled && button('租用能量').disabled && button('租用设置').disabled &&
    !button('转账任务').disabled && !button('查看任务').disabled, '波场任务期间的付款或任务入口状态错误')
  press('地址簿与支付')
  await until(() => button('开启免密')?.disabled, '波场任务期间仍可开启免密')
  press('地址簿')
  await until(() => find('.quick-contact-list'), '波场任务期间无法查看地址簿')
  checkScroll(find('.quick-contact-list'))
  input('[aria-label="搜索地址簿"]', recipient.tron)
  await until(() => document.querySelectorAll('.quick-contact').length === 1, '地址簿按地址筛选失败')
  check(!button('添加收款人').disabled && !button('保存地址簿').disabled, '地址簿维护被锁定')
  press('关闭', modal())
  await until(() => !modal(), '未关闭地址簿')

  payments = ['other-task', batchTaskID, batchTaskID].map((TaskID, i) => ({
    TaskID, Hash: String(i + 1).repeat(64), Asset: token(), Amount: '1', From: owner.tron, To: recipient.tron,
    At: Date.now() - i, Local: true, State: 'unknown', CanRetry: true,
  }))
  press('交易记录')
  await until(() => button('重播原交易')?.disabled, '允许重播其他任务的交易')
  find('[aria-label="钱包交易记录"] tbody tr:nth-child(2)').click()
  await until(() => find('[aria-label="钱包详情"]').innerText.includes('222222') && button('重播原交易')?.disabled, '允许重播当前任务的其他签名')
  find('[aria-label="钱包交易记录"] tbody tr:last-child').click()
  await until(() => button('重播原交易') && !button('重播原交易').disabled, '允许恢复的原签名无法重播')
  find('button[aria-label^="钱包网络，TRON"]').click()
  await until(() => find('[role="menuitemradio"][aria-label="BSC"]'), '未找到 BSC 网络')
  press('BSC')
  await until(() => find('button[aria-label^="钱包网络，BSC"]') && !button('转账').disabled, '切换至 BSC 后仍不可转账')
  check(!button('查看任务') && !button('转账任务').disabled, '切换网络后残留波场任务占用提示')
  passed.push('scrollable address book, scoped TRON payment and retry controls, switching to BSC')
}

async function retryExpiredRentalQuote() {
  await openWallet('tron-expired-quote', true)
  quoteLifetime = -1
  await fillPayment()
  input('.wallet-pin', '123456')
  enter(pin())
  await requireNewPIN('已过期')
  await staysIdle(['check-payment-pin', 'quote'])
  const previousID = original.ID
  quoteLifetime = 60000
  rejectNextAction = 'send'
  input('.wallet-pin', '123456')
  enter(pin())
  await requireNewPIN('已失效')
  check(original.ID !== previousID && rents()[0].QuoteID === original.ID && original.Amount === '5' && original.To === recipient.tron,
    '重新估算租金未刷新并保留原转账')
  check(!payments.length && sends().length === 1 && pinChecks().length === 2, '授权失效后自动支付或未重新校验 PIN')
  press('关闭')
  await until(() => !modal(), '未关闭租用窗口')
  passed.push('expired or invalidated TRON quote clears the PIN and never reuses a previous quote')
}

async function rentalQuickFallback(enoughEnergy) {
  await openWallet('tron-rent-pin-' + enoughEnergy, true)
  if (enoughEnergy) energy = 65000
  press('地址簿与支付')
  await until(() => button('开启免密'), '未进入 TRON 免密设置')
  input('.wallet-pin', '123456')
  press('开启免密')
  await until(() => !modal() && quick.Active && !quick.Limits.AllowRental, '未开启仅限 USDT 的免密')
  await fillPayment()
  check(passwordFree() && !pin(), '未核实能量需求前不应强制要求租金 PIN')
  enter(find(amountField))
  if (enoughEnergy) {
    await until(() => !modal() && sends().length, '已有足够能量时未直接使用 USDT 免密付款')
    check(paymentFlow().join() === 'quote,send' && sends()[0].UseQuick && !sends()[0].hasPIN &&
      sends()[0].QuoteID === original.ID && quick.Used === '5' && usedRental === 0,
      '能量充足时仍校验 PIN、支付租金或错误扣减额度')
    passed.push('USDT-only quick approval sends directly when the account already has sufficient energy')
    return
  }
  await requireNewPIN('本次免密未包含配套能量租赁')
  check(!sends().length && !pinChecks().length && quotes().length === 1, '租金未授权时仍付款或使用了设置 PIN')
  const prior = paymentFlow()
  input('.wallet-pin', '123456')
  await staysIdle(prior)
  enter(pin())
  await until(() => onCheck, '补输 PIN 后未进入租金回执核实')
  check(sends().length === 1 && sends()[0].hasPIN && !sends()[0].UseQuick && pinChecks().length === 1 &&
    rents().at(-1).QuoteID === original.ID && sends()[0].QuoteID === quote.ID, '租金未使用新 PIN 和当前原始转账')
  onCheck()
  await until(() => !modal() && sends().length === 2, '回执后未完成配套付款')
  check(sends()[1].UsePaired && !sends()[1].hasPIN && pinChecks().length === 1, '续付重复使用或校验了 PIN')
  passed.push('USDT-only quick approval requires a fresh PIN confirmation if a rental is needed')
}

async function separateTokenRent() {
  const asset = { Symbol: 'DEMO', Contract: 'T' + '6'.repeat(33), Source: '', Decimals: 6 }
  networks[1].Assets.push(asset)
  try {
    await openWallet('tron-separate-rent', true)
    press('DEMO')
    await until(() => button('DEMO').getAttribute('aria-pressed') === 'true', '未选择其他代币')
    press('转账')
    await until(() => find('#wallet-send-to'), '未进入其他代币转账')
    input('#wallet-send-to', recipient.tron)
    input(amountField, '5')
    input('.wallet-pin', '123456')
    enter(pin())
    await until(() => find('#pay-tron-rent') && pin(), '其他代币没有单独确认租金')
    check(!pin().value && !canConfirm(payRent) && paymentFlow().join() === 'check-payment-pin,quote', '其他代币转账 PIN 被用于租金')
    input('.wallet-pin', '123456')
    enter(pin())
    await until(() => onCheck, '单独支付后未核对租金')
    check(!rents()[0].QuoteID && sends().length === 1 && sends()[0].hasPIN, '其他代币租金错误使用配套授权')
    onCheck()
    await requireNewPIN()
    check(quotes().length === 1 && sends().length === 1, '单独租金到账后擅自续付代币')
    input('.wallet-pin', '123456')
    enter(pin())
    await until(() => !modal() && sends().length === 2, '其他代币手动转账失败')
    check(quotes()[1].Asset === asset.Contract && quotes()[1].RentalHash && sends()[1].hasPIN && !sends()[1].UsePaired && rents().length === 1,
      '其他代币转账重复租用或复用授权')
    passed.push('a separate TRC-20 rental and token payment each require their own confirmation')
  } finally {
    networks[1].Assets.pop()
  }
}

async function tronPayment(mode) {
  const quickPayment = mode === 'quick'
  await openWallet('tron-' + mode, true, quickPayment)
  allowPair = mode !== 'expired'
  const transfer = holdReply('quote')
  const rent = holdReply('quote-rental')
  await fillPayment()
  check(passwordFree() === quickPayment && !!pin() === !quickPayment, 'TRON 本地免密状态有误')
  checkLocalForm()
  if (!quickPayment) input('.wallet-pin', '123456')
  check(!paymentFlow().length, '确认前已发起转账请求')
  enter(quickPayment ? find(amountField) : pin(), {}, true)
  await processing(transfer)
  const expected = quickPayment ? ['quote'] : ['check-payment-pin', 'quote']
  check(paymentFlow().join() === expected.join(), 'TRON 原始转账请求顺序错误')
  transfer.release()
  await processing(rent)
  check(paymentFlow().join() === [...expected, 'quote-rental'].join(), '租金报价返回前提前付款')
  const rentID = quote.ID
  check(rents()[0].QuoteID === original.ID && rents()[0].Energy === 65000 && rents()[0].Network === 'tron', '租金未绑定原转账')
  rent.release()
  await until(() => onCheck, '未查询租金回执')
  check(sends().length === 1 && sends()[0].QuoteID === rentID, '租金到账前提前发出代币')
  check(sends()[0].hasPIN === !quickPayment && !!sends()[0].UseQuick === quickPayment, '租金授权方式错误')
  if (quickPayment) check(quick.Used === '5' && quick.RemainingRental === '7.5', '签署配套租金时未同时计入 USDT 和租金额度')
  if (mode === 'retry') rejectNextAction = 'quote'
  onCheck()
  await until(() => quotes().length === 2, '收到已核实的租金回执后未重新模拟 USDT')
  const next = quotes()[1]
  check(next.To === recipient.tron && next.Amount === '5' && next.RentalHash === 'b'.repeat(64), '重新报价时付款意图变化')
  if (mode === 'retry' || mode === 'expired') {
    await requireNewPIN(mode === 'retry' ? '节点暂时不可用' : undefined)
    check(sends().length === 1 && pinChecks().length === 1, '重新核验失败后仍然自动付款或校验 PIN')
    if (mode === 'retry') {
      press('返回修改', modal())
      await until(() => find('#wallet-send-to')?.readOnly === false && find(amountField)?.readOnly === false,
        '返回修改未开放原转账输入框')
      checkForm()
      energy = 1000
      input('.wallet-pin', '123456')
      enter(pin())
      await until(() => quotes().length === 3, '未重新估算已付租金的转账')
      check(quotes()[2].RentalHash === next.RentalHash, '返回修改未变更地址或金额，却丢失了原租金编号')
      await requireNewPIN()
      check(!button('先租用能量') && sends().length === 1 && rents().length === 1, '已付租金后再次引导付款')
      energy = 65000
    }
    input('.wallet-pin', '123456')
    press('确认转账')
    await until(() => !modal() && sends().length === 2, '手动确认后未提交代币交易')
    check(quotes().slice(1).every(q => q.RentalHash === next.RentalHash && q.Amount === next.Amount && q.To === next.To),
      '重试时丢失已付租金编号或付款意图')
    check(rents().length === 1 && sends()[1].hasPIN && !sends()[1].UsePaired && sends()[1].QuoteID === quote.ID &&
      pinChecks().length === quotes().length - 1, '手动继续错误复用配套授权、重复租用或未重新核验 PIN')
    passed.push('TRON ' + mode + ' after rent preserves its hash and requires a fresh PIN for manual continuation')
    return
  }
  await until(() => sends().length === 2 && !modal(), '未自动完成配套转账')
  const tokenSend = sends()[1]
  check(tokenSend.UsePaired && !tokenSend.hasPIN && !tokenSend.UseQuick && tokenSend.QuoteID === quote.ID,
    '代币付款未使用独立的配套授权')
  check(paymentFlow().join() === [...expected, 'quote-rental', 'send', 'check-rental', 'quote', 'send'].join(),
    '配套转账重复租用、校验 PIN 或额外付款')
  if (quickPayment) check(quick.Used === '5' && quick.RemainingRental === '7.5', '第二次签名重复扣减当日额度')
  passed.push('one TRON ' + mode + ' confirmation, one rental and verified receipt, then one paired transfer')
}

export async function run() {
  await walletNodes()
  await earlyTransferPIN()
  await localBalance()
  await confirmTransfer()
  await quoteCooldown()
  await receiptCooldown()
  await receiptDeadline()
  await receiptBackoff()
  await wrongPIN()
  await quickEnter(false)
  await quickEnter(true)
  for (const outcome of ['success', 'cancel', 'error', 'expired']) await confirmByButton(outcome)
  await confirmByButton('cancel', 'check-payment-pin')
  await confirmByButton('cancel', 'quote-rental')
  await standaloneRentalPIN(false)
  await standaloneRentalPIN(true)
  await bscPayment()
  await combinedGrant()
  await inlineBscGrant()
  await inlineTronRentalGrant()
  await manualRental()
  await tronBusy()
  await existingRentalOnly()
  await retryExpiredRentalQuote()
  await rentalQuickFallback(false)
  await rentalQuickFallback(true)
  await separateTokenRent()
  for (const mode of ['pin', 'quick', 'expired', 'retry']) await tronPayment(mode)
  root.unmount()
  return passed
}
