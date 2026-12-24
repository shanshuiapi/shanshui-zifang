import { amountUnits } from './paymentInput'
import { checkExpiry, type PaymentAttempt } from './usePaymentSubmit'
import { assetKey, type Asset, type Network, type Quote, type WalletView } from './useWallet'

type Transfer = {
  wallet: WalletView
  network: Network
  asset: Asset
  to: string
  amount: string
  rentalHash?: string
}

export async function quoteTransfer(attempt: PaymentAttempt, { wallet, network, asset, to, amount, rentalHash }: Transfer) {
  const token = assetKey(asset)
  const transfer = await attempt.quote('quote', {
    Asset: token, To: to, Amount: amount, ...(rentalHash && { RentalHash: rentalHash }),
  })
  const from = network.Tron ? wallet.Addresses.TRON : wallet.Addresses.EVM
  const matches = (a: string, b: string) => network.Tron ? a === b : a.toLowerCase() === b.toLowerCase()
  if (transfer.Network !== network.ID || transfer.Asset !== token || transfer.LinkedTransfer ||
      !matches(transfer.From, from) || !matches(transfer.To, to) || (network.Tron && !transfer.Tron) ||
      amountUnits(transfer.Amount, asset.Decimals) !== amountUnits(amount, asset.Decimals)) {
    throw new Error('转账信息已变化，请重新确认')
  }
  return transfer
}

export async function quoteRental(attempt: PaymentAttempt, wallet: WalletView, energy = 0, transfer?: Quote) {
  if (transfer) checkExpiry(transfer)
  const rental = await attempt.quote('quote-rental', { Energy: energy, QuoteID: transfer?.ID ?? '' })
  const preset = wallet.Rental
  if (!preset || rental.Network !== wallet.Network || rental.Asset !== 'native' || rental.From !== wallet.Addresses.TRON ||
      rental.To !== preset.Address || rental.Amount !== preset.Amount || !rental.Tron ||
      (transfer ? rental.LinkedTransfer?.ID !== transfer.ID : !!rental.LinkedTransfer)) {
    throw new Error('能量租金已变化，请重新确认')
  }
  if (rental.Tron.ShortTRX) throw new Error('TRX 余额不足以支付租金和网络费')
  return rental
}
