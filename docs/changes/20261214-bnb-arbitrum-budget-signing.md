# Wallet budgets on BNB Chain and Arbitrum One

- **Date**: 2026-12-14
- **Status**: In progress. BNB Chain is implemented; Arbitrum One waits for its token catalog.
- **Branch**: feat/bnb-arbitrum-budget-signing
- **Related**: chain expansion plan, Wave 1 (BNB Chain + Arbitrum); #956 and c5c14dc4 (the same change for Unichain and Robinhood Chain); #958 (sponsored budget installs); [Unichain and Robinhood Chain entry](20261214-unichain-robinhood-budget-signing.md); AvaProtocol/avs-infra#31

## Problem

Studio's Skills need an owner-signed wallet budget on every chain they run on. BNB Chain (56) and Arbitrum One (42161) already have a gateway chain row, a worker, the Alchemy bundler and Gas Manager, and the MA v2 contracts, but the gateway did not qualify either chain for budget signing. Listing them in `wallet_budget_signing_chains` was ignored with a warning, so `GET /networks` reported `walletBudgetSigning: false` and Studio could not offer budget review there.

## Decision

Both chains are added to `budgetSigningSources` with source `moralis`. Moralis indexes approvals on both, so Studio's approval discovery and its signed attestation need no change. Neither chain is enabled by this binary alone: production still opts in each chain in `wallet_budget_signing_chains` (avs-infra).

### BNB Chain

All 17 tokens in `tokenwhitelist/bnb-mainnet.json` (`@avaprotocol/protocols` 1.3.0) passed the fork proof at block 139412280, and all 17 are in `budgetAutomaticResetTokens[56]`: BNBx, BTCB, Cake, ETH, FDUSD, LBTC, LINK, slisBNB, SolvBTC, sUSDe, USD1, USDC, USDe, USDT, WBNB, wstETH and XVS. None of them reverts on `approve(spender, 0)`, so the Ethereum exclusions (BNB and GT) have no BNB Chain counterpart. The Binance-Peg tokens (BTCB, ETH, USDC, USDT) use 18 decimals; the proof is unit-agnostic (it seeds an allowance of 123 base units and installs a 500 base-unit cap), and the catalog already records 18.

`TestBudgetResetTokensMatchExpansionChainCatalogs` now covers BNB Chain, so any change to its catalog in a later protocols release fails the unit suite until the changed tokens are proved and listed.

### Arbitrum One

Everything that does not depend on the token list is wired: the signing source, the fork case pinned at block 533409697 (`ARBITRUM_RPC_URL` or Alchemy `arb-mainnet`), the CI fork matrix, the Solidity chain guard, the `GET /networks` test and the example config. The token list is a deliberate placeholder that fails if left in:

- `budgetAutomaticResetTokens` has no 42161 entry, so the 42161 fork proof fails with "each chain must run an owner install and metered session spend".
- `TestBudgetResetTokensMatchExpansionChainCatalogs` fails with "missing catalog for chain 42161 (Arbitrum One is a pending placeholder)".

To finish: release the Arbitrum catalog in `@avaprotocol/protocols` with sidecar file name `arbitrum` (the drift check rejects a hand-written `tokenwhitelist/*.json`), bump `PROTOCOLS_VERSION` and run `make sync-tokens`, map `arbitrum.json` in `catalogFileNameToChainID` and `whitelistFileForChain`, run the fork proof for every catalog token at the pinned block, and list the passing tokens under 42161. If that release also changes `bnb-mainnet.json`, rerun the BNB Chain proof.

A preflight on the pinned Arbitrum block passed for native USDC, USD₮0, WETH and ARB. It shows the harness works on Arbitrum; it does not qualify those tokens, which wait for the released catalog.

### Gas funding after #958

A budget preparation is wallet-funded unless the request sets `gasFunding: sponsored`. A sponsored request needs the chain's Alchemy Gas Manager policy (`SponsorshipPolicyID`), and fails with `BUDGET_SPONSORSHIP_UNAVAILABLE` rather than falling back to the wallet. The production chain rows for 56 and 42161 use the Alchemy bundler and inherit the shared policy ID, so a sponsored install is possible on both once signing is enabled, provided the policy covers those networks and accepts the owner operation. A wallet-funded install pays in the native token: BNB on BNB Chain, ETH on Arbitrum. `wallet_budget_max_fee_wei` is one value in native wei, so its 0.005 default is 0.005 BNB on BNB Chain, and the funding refusal keeps the code `BUDGET_FEE_INSUFFICIENT_ETH` there.

## Alternatives considered

- **Keep 42161 out of `budgetSigningSources` until its catalog ships.** Rejected for this branch: the source does not depend on the token list, and the failing placeholder tests block a merge with an empty Arbitrum list. Enabling signing still needs the avs-infra opt-in. If that happened before the catalog, every Arbitrum ERC-20 route would be refused as unsupported, which fails closed.
- **A sentinel address under 42161.** Rejected: it would put a fake token in a runtime table that `budgetResetTokenTested` reads. The missing entry fails the same tests without that.

## Verification

```sh
go build ./...
go vet ./core/config/ ./core/taskengine/ ./aggregator/rest/
go test ./core/config/ ./aggregator/rest/ -count=1
WALLET_BUDGET_MAINNET_FORK=1 go test -tags integration ./core/taskengine \
  -run '^TestBudgetAtomicResetAndInstall_MainnetForks/56$' -count=1 -v -timeout 30m
```

The BNB Chain proof passed with 17 tokens at block 139412280. Each token was also proved in its own forge run, and a negative control (Ethereum BNB at block 26437089) failed with "wrong reset refusal", which shows a per-token failure is detected. The factory, SemiModularAccount implementation, SingleSignerValidation, Allowlist, TimeRange and NativeTokenLimit modules and EntryPoint v0.7 are deployed on both chains, and the factory reports the pinned implementation.

## Production rollout

1. Finish the Arbitrum One step above and release the gateway.
2. Run the canary on each chain: a fresh wallet installs a budget (owner-signed) and runs one batch send.
3. Add 56 and 42161 to `wallet_budget_signing_chains` in avs-infra, run the release script and confirm `walletBudgetSigning: true` for both in `GET /networks`.
