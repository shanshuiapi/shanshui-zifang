// Use exact base units for both the payment form and the batch editor.
export function amountUnits(value: string, decimals: number) {
  if (!/^\d{1,78}(?:\.\d+)?$/.test(value)) return 0n
  const [whole, fraction = ''] = value.split('.')
  if (fraction.length > decimals) return 0n
  return BigInt(whole + fraction.padEnd(decimals, '0'))
}

// Format only. The wallet validates the address checksum before any RPC.
export function hasAddressFormat(value: string, tron: boolean) {
  return tron ? /^T[1-9A-HJ-NP-Za-km-z]{33}$/.test(value) : /^0x[0-9a-fA-F]{40}$/.test(value) && !/^0x0{40}$/.test(value)
}
