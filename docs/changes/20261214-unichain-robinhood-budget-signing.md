# Wallet budgets on Unichain and Robinhood Chain

Unichain (130) and Robinhood Chain (4663) now qualify for wallet budget signing. Operators can opt in each chain independently with `wallet_budget_signing_chains`. Both budget switches and the configured Studio discovery signer must be available. `GET /networks` reports the effective signing setting.

Studio supplies an EIP-712 attestation with source `erc20_approval_logs` for these two chains. It covers the wallet’s historical ERC-20 Approval events for the allowed spenders and the current token catalog. The gateway checks the signature, scope and freshness and reads the onchain allowance for each candidate. An incomplete history blocks preparation.

The catalog comes from `@avaprotocol/protocols` 1.3.0. All eight Unichain tokens and all three Robinhood Chain tokens passed the atomic reset, rollback, owner installation and session spend fork tests at blocks 66528187 and 138094680 respectively. CI repeats the proofs using a pinned block on each run. Operators can run them locally with `ALCHEMY_API_KEY` or `UNICHAIN_RPC_URL` and `ROBINHOOD_RPC_URL`.

```sh
WALLET_BUDGET_MAINNET_FORK=1 go test -tags integration ./core/taskengine \
  -run '^TestBudgetAtomicResetAndInstall_MainnetForks/(130|4663)$' -count=1 -v
```

For rollout, configure Studio’s server-side `ALCHEMY_API_KEY` for both networks and `BLOCKSCOUT_API_KEY` for the Unichain finalized history index. Verify fresh-wallet setup and a self-funded batch send on each network through a canary gateway with that chain enabled. After successful inclusion, add the verified chain ID to the existing production signing list in `avs-infra`, then confirm its `walletBudgetSigning` value in `GET /networks`. Budget installation uses the wallet’s own gas. A sponsored session operation requires separate Gas Manager policy coverage.

A local gateway canary passed Studio partner authentication, fresh-wallet allocation and signed approval discovery with live Unichain and Robinhood Chain RPCs. Preparation returned `BUDGET_FEE_INSUFFICIENT_ETH` with a positive `neededWei` and zero `availableWei` for both wallets. This check reaches the funding prompt. Completing the live rollout requires an owner-signed install and a confirmed batch send on each network.
