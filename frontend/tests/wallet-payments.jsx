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
function press(name, container = document) {
  const element = button(name, container)
  check(element && !element.disabled, '操作不可用 ' + name)
  element.click()
}
function input(selector, value) {
  const element = find(selector)
  check(element && !element.disabled, '输入不可用 ' + selector)
  Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set.call(element, value)
  element.dispatchEvent(new Event('input', { bubbles: true }))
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
let network = networks[0], quick, payments, energy, waitingRental, quote, original, onCheck, allowPair, expireQuote
let rejectNextAction, batchTaskID, usedRental, api
const token = () => network.Assets[1].Contract
const resources = () => ({ Energy: energy, EnergyLimit: energy, FreeBandwidth: 600, StakedBandwidth: 0, At: Date.now() })
function snapshot() {
  return {
    Open: wallet, Accounts: [wallet], Unlocked: [wallet.ID], Number: 1, Count: 1, PINSet: true,
    Addresses: { EVM: owner.bsc, TRON: owner.tron }, Network: network.ID, Catalog: networks,
    BatchBusy: network.Tron && !!batchTaskID, BatchTaskID: network.Tron ? batchTaskID : '',
    BatchReplayHash: network.Tron && batchTaskID ? '3'.repeat(64) : '',
    Quick: quick, RouteID: 'fixture', RouteState: 'ready', Payments: payments, WaitingRental: waitingRental,
    Rental: network.Tron ? rental : undefined, HistoryAvailable: true, HistoryBlocks: 10000, API: api,
    Snapshot: { Balances: {}, History: [], Resources: network.Tron ? resources() : undefined },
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
  if (q.Action === rejectNextAction) {
    rejectNextAction = undefined
    return reply(undefined, q.Action === 'send' ? '转账报价已失效，请重新确认' : '节点暂时不可用')
  }
  if (q.Action === 'view' || q.Action === 'summary-view') return reply(snapshot())
  if (q.Action === 'set-api') {
    check(q.ID === wallet.ID && q.Network === id && !q.PIN, '节点设置未绑定当前钱包和网络')
    const next = { Choices: api.Choices, Selected: q.Provider, Fallback: q.Fallback }
    if (q.Provider === 'custom') {
      next.RPC = q.RPC ? new URL(q.RPC).origin : api.RPC
      next.IndexerURL = q.IndexerURL ? new URL(q.IndexerURL).origin : api.IndexerURL || next.RPC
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
      Expires: Date.now() + (expireQuote ? -1 : 60000), Fee: network.Tron ? '0 TRX' : '0.00001 BNB', FeeCeiling: network.Tron ? '12' : '0.00001',
      RentalHash: q.RentalHash,
      Tron: network.Tron ? { Resources: resources(), Energy: 65000 } : undefined,
      Authorized: !!q.RentalHash && allowPair && energy >= 65000,
    }
    Object.assign(quote, quickDecision(quote))
    if (!q.RentalHash) original = quote
    return reply(quote)
  }
  if (q.Action === 'quote-rental') {
    check(q.QuoteID === original.ID, '租金未绑定最新转账报价')
    quote = { ID: 'rent-' + commands.length, Network: id, From: owner.tron, To: rental.Address, Amount: rental.Amount, Asset: 'native',
      Fee: '0 TRX', FeeCeiling: '0.35', LinkedTransfer: original,
      Tron: { Resources: resources(), Energy: 0 }, Expires: Date.now() + 60000 }
    Object.assign(quote, quickDecision(original, quote))
    return reply(quote)
  }
  if (q.Action === 'send') {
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
    if (quote.LinkedTransfer) waitingRental = row
    return reply({ ...snapshot(), Transfer: { Hash: hash, Asset: quote.Asset, State: 'pending' } })
  }
  if (q.Action === 'check-rental') {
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
    mockCommand(q, (value, error) => {
      const data = new TextEncoder().encode(JSON.stringify({ Seq: q.Seq, Value: value, Error: error })).buffer
      queueMicrotask(() => socket.onmessage?.({ data }))
    })
  } }
  queueMicrotask(() => socket.onopen?.())
  return socket
}

async function openWallet(key, tron = false, active = false, taskID = '', apiSettings) {
  api = apiSettings
  batchTaskID = taskID
  commands.length = 0
  notices.length = 0
  network = networks[tron ? 1 : 0]
  payments = []
  waitingRental = onCheck = rejectNextAction = undefined
  energy = 0
  usedRental = 0
  allowPair = true
  expireQuote = false
  quick = {
    Contacts: tron ? [
      ...Array.from('ABCDEFGHJKLMNPQRSTUVWXYZ', (letter, i) => ({ Name: `收款人 ${i + 1}`, Address: 'T' + letter.repeat(33), Trusted: false })),
      { Address: recipient.tron, Name: '测试收款', Trusted: true },
    ] : [],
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
    find('button[aria-label^="钱包网络，TRON"]').click()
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
    RetryAt: Date.now() - 1000, RetryReason: 'limit', IndexRetryAt: retry, IndexRetryReason: 'daily' })
  await open()
  check(status().includes('交易索引每日额度已用尽') && status().includes(retryTime) && !status().includes('主节点'),
    '索引额度耗尽时错误标记可用的 PublicNode 主节点')
  select('provider', 'trongrid')
  await until(() => !status(), '更换服务后显示了原节点的限流状态')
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
}
function checkScroll(list) {
  list.scrollTop = list.scrollHeight
  check(list.scrollTop > 0 && list.offsetWidth - list.clientWidth > 2 && getComputedStyle(list).overflowY === 'auto',
    list.getAttribute('aria-label') + ' 缺少可见的独立滚动条')
}
async function quotePayment() {
  press('USDT')
  await until(() => button('USDT').getAttribute('aria-pressed') === 'true', '未选择 USDT')
  press('转账')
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
  check(find('[aria-label="金额"]').value === '5', '选择收款人后丢失金额')
  press('估算手续费')
  await until(() => button('确认转账') || button('确认租用并转账') || (expireQuote && button('重新估算租金')), '未取得报价')
  check(sends().length === 0, '核对前发送了交易')
}

function checkDefaultLimits() {
  const form = find('#wallet-quick-form')
  const fields = [...form.querySelectorAll('input[inputmode="decimal"], input[type="number"]')].filter(field => field.checkVisibility())
  check(fields.length === 2 && fields[0].closest('label').innerText.includes('单笔免密上限（USDT）') &&
    fields[1].closest('label').innerText.includes('每日免密上限（USDT）'), '免密配置默认应只展示单笔和每日两项额度')
  const advanced = form.querySelector('details.quick-advanced')
  check(advanced && !advanced.open && advanced.querySelector('input[inputmode="decimal"]'), '网络费上限应默认折叠')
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
  await quotePayment()
  check(!pin() && modal().innerText.includes('本次可免密支付'), '符合条件的报价仍要求 PIN')
  const first = original.ID
  press('返回修改')
  await until(() => find('[aria-label="金额"]'), '金额不可修改')
  input('[aria-label="金额"]', '12')
  press('估算手续费')
  await until(pin, '超限后未恢复 PIN')
  check(original.ID !== first && original.Amount === '12' && !modal().innerText.includes('本次可免密支付'), '超限后复用旧报价')
  check(modal().innerText.includes('超过单笔免密上限 8 USDT'), '超限未显示本次授权的单笔上限')
  input('.wallet-pin', '123456')
  press('返回修改')
  await until(() => find('[aria-label="金额"]'), '未重新进入编辑页')
  input('[aria-label="金额"]', '5')
  press('估算手续费')
  await until(() => button('确认转账') && !pin(), '新报价不支持免密')
  check(!sends().length, '修改金额前后自动签名')
  press('确认转账')
  await until(() => !modal() && sends().length && find('[aria-label="钱包交易记录"]'), '支付后未定位交易')
  check(sends().length === 1 && sends()[0].UseQuick && !sends()[0].hasPIN && sends()[0].QuoteID === original.ID,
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
  passed.push('wallet task entry, trusted address editing, bounded grant, quote invalidation, one manual quick payment and revocation')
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
  press('估算手续费')
  await until(() => pin() && modal().innerText.includes('今日剩余免密额度仅 4 USDT'), '超过今日剩余额度时未提示并要求 PIN')
  press('返回修改')
  await until(() => find('[aria-label="金额"]'), '超出日额度后未返回编辑页')
  input('[aria-label="金额"]', '4')
  press('估算手续费')
  await until(() => button('确认转账') && !pin() && modal().innerText.includes('今日剩余 4 USDT'), '刚好用满今日余额时无法免密')
  check(sends().length === 1 && quick.Used === '5', '重新估算错误地扣减了额度')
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
  await quotePayment()
  check(!pin() && modal().innerText.includes('本次可免密支付'), '合并设置未用于转账')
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
  press('估算手续费')
  await until(() => button('确认转账') && pin(), '首次报价应要求支付 PIN')
  const first = original.ID
  press('开启免密')
  const trust = '[aria-label="允许当前收款人免密"]'
  const note = '[aria-label="当前收款人备注"]'
  await until(() => find(trust), '未展示当前收款人的授权选项')
  check(!find(trust).checked && button('开启免密').disabled, '新地址未经选择就已受信')
  find(trust).click()
  await until(() => find(note), '新收款人缺少备注字段')
  input(note, '本次收款')
  input('.quick-grid input[inputmode=decimal]', '7')
  input('.wallet-pin', '123456')
  press('开启免密')
  await until(() => button('确认转账') && button('管理免密') && !pin(), '授权后未重新报价并等待手动确认')
  const actions = commands.filter(q => q.Action === 'quick-enable' || q.Action === 'quick-save')
  check(actions.length === 1 && actions[0].Action === 'quick-enable' && actions[0].hasPIN, '地址簿与限额应使用一次 PIN 授权')
  const profile = actions[0].Quick.bsc
  check(profile.Limits.Single === '7' && profile.Limits.TrustedOnly && profile.Contacts.length === 1 &&
    profile.Contacts[0].Address === recipient.bsc && profile.Contacts[0].Name === '本次收款' && profile.Contacts[0].Trusted, '授权丢失收款人或放宽了范围')
  check(original.ID !== first && original.To === recipient.bsc && original.Amount === '6' && !sends().length, '更新免密后未刷新原报价或自动扣款')
  press('返回修改')
  await until(() => find('#wallet-send-to'), '无法修改收款人')
  input('#wallet-send-to', '0x' + '33'.repeat(20))
  press('估算手续费')
  await until(() => pin() && modal().innerText.includes('该收款人未获免密授权'), '地址簿中存在其他受信地址时误放行新地址')
  check(!sends().length, '变更收款人时自动付款')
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
  await quotePayment()
  check(pin() && modal().innerText.includes('本次免密未包含配套能量租赁'), '租金未授权时未显示 PIN 原因')
  const transferID = original.ID
  const rentalID = quote.ID
  press('管理免密')
  await until(() => button('更新免密'), '配套租金确认页未打开免密设置')
  const advanced = find('details.quick-advanced')
  if (!advanced.open) advanced.querySelector('summary').click()
  const allowRental = advanced.querySelector('.quick-fee input[type="checkbox"]')
  check(allowRental && !allowRental.checked, '租金授权默认选中')
  allowRental.click()
  await until(() => find('.quick-provider')?.innerText.includes(rental.Address), '未展示将绑定的租金地址')
  input('.wallet-pin', '123456')
  press('更新免密')
  await until(() => button('确认租用并转账') && !pin() && modal().innerText.includes('本次转账及租金可免密支付'), '更新免密后未返回配套确认页')
  const grant = commands.filter(q => q.Action === 'quick-enable').at(-1)
  check(grant.hasPIN && grant.To === rental.Address && grant.Amount === rental.Amount && grant.Quick.tron.Limits.AllowRental,
    '租金授权未绑定原服务和租金')
  check(original.ID !== transferID && quote.ID !== rentalID && quote.LinkedTransfer.ID === original.ID &&
    original.To === recipient.tron && original.Amount === '5' && !sends().length, '更新配套授权时复用旧报价、变更付款意图或自动扣款')
  press('关闭')
  await until(() => !modal(), '未关闭租金确认窗口')
  passed.push('TRON missing rental grant explains PIN and reauthorizing refreshes both quotes without payment')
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
  expireQuote = true
  await quotePayment()
  const previousID = original.ID
  expireQuote = false
  press('重新估算租金')
  await until(() => button('确认租用并转账'), '未恢复配套租金报价')
  const rent = commands.filter(q => q.Action === 'quote-rental').at(-1)
  check(original.ID !== previousID && rent.QuoteID === original.ID && original.Amount === '5' && original.To === recipient.tron,
    '重新估算租金未刷新并保留原转账')
  check(!sends().length, '重新估算时发送了交易')
  const preLockID = original.ID
  rejectNextAction = 'send'
  input('.wallet-pin', '123456')
  press('确认租用并转账')
  await until(() => notices.some(text => text.includes('已失效')), '未提示锁屏后报价失效')
  press('重新估算网络费')
  await until(() => original.ID !== preLockID && commands.some(q => q.Action === 'quote-rental' && q.QuoteID === original.ID)
    && button('确认租用并转账'), '锁屏后仍在使用旧转账报价')
  check(!payments.length && !pin().value, '锁屏后重估发生付款或保留了支付 PIN')
  press('关闭')
  await until(() => !modal(), '未关闭租用窗口')
  passed.push('expired or invalidated paired quote refreshes the original USDT quote before a new rent quote')
}

async function retryPaidRental() {
  await openWallet('tron-paid-retry', true)
  await quotePayment()
  input('.wallet-pin', '123456')
  press('确认租用并转账')
  await until(() => onCheck, '未查询租金回执')
  rejectNextAction = 'quote'
  onCheck()
  await until(() => button('估算手续费') && notices.includes('节点暂时不可用'), '付款后报价失败未恢复手动估算')
  energy = 1000
  press('估算手续费')
  await until(() => button('重新估算'), '租金已付，能量不足时无法重新估算')
  check(!button('先租用能量') && sends().length === 1, '已付租金后再次引导付款')
  energy = 65000
  press('重新估算')
  await until(() => button('确认转账') && pin(), '手动估算后未等待用户确认')
  check(quote.Authorized && sends().length === 1 && commands.filter(q => q.Action === 'quote-rental').length === 1,
    '手动估算时自动扣款或重复租用')
  input('.wallet-pin', '123456')
  press('确认转账')
  await until(() => !modal() && sends().length === 2, '手动确认后未提交代币交易')
  check(sends()[1].hasPIN && !sends()[1].UsePaired && sends()[1].QuoteID === quote.ID, '手动确认提交了错误的报价')
  passed.push('manual re-estimation after a paid rental keeps its hash, checks energy and waits for confirmation')
}

async function tronPayment(active, expired) {
  await openWallet(`tron-${active}-${expired}`, true, active)
  allowPair = !expired
  await quotePayment()
  const rentID = quote.ID
  const rentQuote = commands.find(q => q.Action === 'quote-rental')
  check(rentQuote.QuoteID === original.ID && rentQuote.Energy === 65000 && rentQuote.Network === 'tron', '租金未绑定原转账')
  const text = modal().innerText
  for (const value of [rental.Address, recipient.tron, '5 USDT', '2.5 TRX', '12 TRX', '0.35 TRX']) {
    check(text.includes(value), '租金确认缺少 ' + value)
  }
  check(!!pin() === !active, '配套租金 PIN 要求错误')
  if (!active) input('.wallet-pin', '123456')
  press('确认租用并转账')
  await until(() => onCheck, '未查询租金回执')
  check(sends().length === 1 && sends()[0].QuoteID === rentID, '租金到账前提前发出代币')
  check(sends()[0].hasPIN === !active && sends()[0].UseQuick === active, '租金的授权方式错误')
  if (active) check(quick.Used === '5' && quick.RemainingRental === '7.5', '签署配套租金时未同时计入 USDT 和租金额度')
  onCheck()
  await until(() => commands.some(q => q.Action === 'quote' && q.RentalHash), '未重新模拟 USDT')
  const next = commands.find(q => q.Action === 'quote' && q.RentalHash)
  check(next.To === recipient.tron && next.Amount === '5' && next.RentalHash === 'b'.repeat(64), '重新报价时付款意图变化')
  if (expired) {
    await until(pin, '授权失效后未要求重新输入 PIN')
    check(sends().length === 1 && button('确认转账'), '授权失效后仍然自动付款')
    check(modal().innerText.includes('代币交易费用上限') && modal().innerText.includes(quote.FeeCeiling + ' TRX'), '重新确认时缺少代币费用上限')
    press('关闭')
    await until(() => !modal(), '未关闭转账窗口')
    passed.push('invalidated TRON paired authorization falls back to PIN after rent, without sending USDT or paying rent twice')
    return
  }
  await until(() => sends().length === 2 && !modal(), '未自动完成配套转账')
  const tokenSend = sends()[1]
  check(tokenSend.UsePaired && !tokenSend.hasPIN && !tokenSend.UseQuick && tokenSend.QuoteID === quote.ID,
    '代币付款未使用独立的配套授权')
  check(commands.filter(q => q.Action === 'quote-rental').length === 1, '配套转账重复租用')
  if (active) check(quick.Used === '5' && quick.RemainingRental === '7.5', '第二次签名重复扣减当日额度')
  passed.push(active ? 'TRON paired quick grant, one rental, verified receipt, auto-submit exact token quote' :
    'TRON paired approval, one PIN, one rental, verified receipt, second signature without PIN reuse')
}

export async function run() {
  await walletNodes()
  await bscPayment()
  await combinedGrant()
  await inlineBscGrant()
  await inlineTronRentalGrant()
  await tronBusy()
  await retryExpiredRentalQuote()
  await retryPaidRental()
  await tronPayment(false, false)
  await tronPayment(true, false)
  await tronPayment(false, true)
  root.unmount()
  return passed
}
