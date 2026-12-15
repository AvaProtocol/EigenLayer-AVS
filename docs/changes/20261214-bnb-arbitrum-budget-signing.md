# Wallet budgets on BNB Chain and Arbitrum One

- **Date**: 2026-12-14
- **Status**: Implemented. Token lists synced from `@avaprotocol/protocols` 1.4.0, which publishes the Arbitrum One catalog.
- **Branch**: feat/bnb-arbitrum-budget-signing
- **Related**: chain expansion plan, Wave 1 (BNB Chain + Arbitrum); #956 and c5c14dc4 (the same change for Unichain and Robinhood Chain); #958 (sponsored budget installs); AvaProtocol/protocols#46 (Arbitrum One catalog); [Unichain and Robinhood Chain entry](20261214-unichain-robinhood-budget-signing.md); AvaProtocol/avs-infra#31

## Problem

Studio's Skills need an owner-signed wallet budget on every chain they run on. BNB Chain (56) and Arbitrum One (42161) already have a gateway chain row, a worker, the Alchemy bundler and Gas Manager, and the MA v2 contracts, but the gateway did not qualify either chain for budget signing. Listing them in `wallet_budget_signing_chains` was ignored with a warning, so `GET /networks` reported `walletBudgetSigning: false` and Studio could not offer budget review there.

## Decision

Both chains are added to `budgetSigningSources` with source `moralis`. Moralis indexes approvals on both, so Studio's approval discovery and its signed attestation need no change. Neither chain is enabled by this binary alone: production still opts in each chain in `wallet_budget_signing_chains` (avs-infra).

### BNB Chain

All 17 tokens in `tokenwhitelist/bnb-mainnet.json` (`@avaprotocol/protocols` 1.3.0) passed the fork proof at block 139412280, and all 17 are in `budgetAutomaticResetTokens[56]`: BNBx, BTCB, Cake, ETH, FDUSD, LBTC, LINK, slisBNB, SolvBTC, sUSDe, USD1, USDC, USDe, USDT, WBNB, wstETH and XVS. None of them reverts on `approve(spender, 0)`, so the Ethereum exclusions (BNB and GT) have no BNB Chain counterpart. The Binance-Peg tokens (BTCB, ETH, USDC, USDT) use 18 decimals; the proof is unit-agnostic (it seeds an allowance of 123 base units and installs a 500 base-unit cap), and the catalog already records 18.

`TestBudgetResetTokensMatchExpansionChainCatalogs` now covers BNB Chain, so any change to its catalog in a later protocols release fails the unit suite until the changed tokens are proved and listed.

### Arbitrum One

The catalog is `tokenwhitelist/arbitrum.json` from AvaProtocol/protocols#46, mapped to chain 42161 in `catalogFileNameToChainID` and `whitelistFileForChain`. All 26 tokens passed the fork proof at block 533409697 (`ARBITRUM_RPC_URL` or Alchemy `arb-mainnet`), each in its own forge run, and all 26 are in `budgetAutomaticResetTokens[42161]`: AAVE, ARB, cbBTC, cbETH, DAI, ezETH, FDUSD, FRAX, GHO, LINK, LUSD, PYUSD, rETH, rsETH, tBTC, UNI, USD₮0, USDC, USDC.e, USDe, USDG, USDS, WBTC, weETH, WETH and wstETH. None reverts on `approve(spender, 0)`, and none was paused or blocked the fixture wallet at that block. `TestBudgetResetTokensMatchExpansionChainCatalogs` covers 42161 as well.

The proof ran on the catalog built from #46 before its release. The committed `arbitrum.json` comes from the published package (`PROTOCOLS_VERSION` and `make sync-tokens`), because the drift check rejects a hand-written file. The published 1.4.0 `arbitrum.json` is byte-identical to the file proved here, and 1.4.0 leaves `bnb-mainnet.json` unchanged, so no proof was rerun. A later release that changes either catalog needs the affected proofs rerun before merging.

### Gas funding after #958

A budget preparation is wallet-funded unless the request sets `gasFunding: sponsored`. A sponsored request needs the chain's Alchemy Gas Manager policy (`SponsorshipPolicyID`), and fails with `BUDGET_SPONSORSHIP_UNAVAILABLE` rather than falling back to the wallet. The production chain rows for 56 and 42161 use the Alchemy bundler and inherit the shared policy ID, so a sponsored install is possible on both once signing is enabled, provided the policy covers those networks and accepts the owner operation. Studio requests `gasFunding: sponsored` by default for Skill activation and offers a wallet-funded install only after a sponsorship refusal, so sponsorship on 56 and 42161 is the path every fresh wallet takes. A wallet-funded install pays in the native token: BNB on BNB Chain, ETH on Arbitrum. `wallet_budget_max_fee_wei` is one value in native wei, so its 0.005 default is 0.005 BNB on BNB Chain. The funding refusal keeps the code `BUDGET_FEE_INSUFFICIENT_ETH` for existing clients, and its detail names the chain's native coin (`services.NativeTokenSymbol`): "Add BNB for network fees" on BNB Chain, where Binance-Peg ETH cannot pay gas.

## Alternatives considered

- **Keep 42161 out of `budgetSigningSources` until its catalog ships.** Rejected: the source does not depend on the token list. While the catalog was pending, the missing 42161 entry failed the catalog-match test and the 42161 fork proof, which blocked a merge. Signing would still have needed the avs-infra opt-in, and without a catalog every Arbitrum ERC-20 route is refused as unsupported, which fails closed.
- **A sentinel address under 42161 while the catalog was pending.** Rejected: it would put a fake token in a runtime table that `budgetResetTokenTested` reads. The missing entry failed the same tests without that.

## Verification

```sh
go build ./...
go vet ./core/config/ ./core/taskengine/ ./aggregator/rest/
go test ./core/config/ ./aggregator/rest/ -count=1
WALLET_BUDGET_MAINNET_FORK=1 go test -tags integration ./core/taskengine \
  -run '^TestBudgetAtomicResetAndInstall_MainnetForks/(56|42161)$' -count=1 -v -timeout 30m
```

The BNB Chain proof passed with 17 tokens at block 139412280 and the Arbitrum One proof with 26 tokens at block 533409697. Each token on both chains was also proved in its own forge run, and a negative control (Ethereum BNB at block 26437089) failed with "wrong reset refusal", which shows a per-token failure is detected. The factory, SemiModularAccount implementation, SingleSignerValidation, Allowlist, TimeRange and NativeTokenLimit modules and EntryPoint v0.7 are deployed on both chains, and the factory reports the pinned implementation.

## Production rollout

The Arbitrum One catalog is published (`@avaprotocol/protocols` 1.4.0) and synced here. The production opt-in is already in place: avs-infra b873baa lists 56 and 42161 in `wallet_budget_signing_chains`, and it was synced to Railway on 2026-12-14. Until this binary is live, the production gateway ignores both entries as unqualified (`walletBudgetSigning: false`). Releasing it therefore turns budget signing on for both chains at once.

1. Release the gateway, then confirm `walletBudgetSigning: true` for 56 and 42161 in `GET /networks`.
2. Run the canary on each chain right after, in Studio's default funding mode:
   - Start from a smart wallet with zero native balance.
   - Prepare with `gasFunding: sponsored` and assert the preparation returns `signing.gasFunding == "sponsored"`.
   - Sign, submit and confirm the owner-signed install receipt, with the paymaster on the receipt.
   - Fund the wallet separately and run one batch send.

   A wallet-funded install alone does not prove this: it passes even when sponsorship fails for every fresh wallet on that chain.

To release the gateway without enabling either chain, remove it from `wallet_budget_signing_chains` in avs-infra and sync that first.
