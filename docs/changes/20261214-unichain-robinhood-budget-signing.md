# Wallet budgets on Unichain and Robinhood Chain

Unichain (130) and Robinhood Chain (4663) now qualify for wallet budget signing. Operators can opt in each chain independently with `wallet_budget_signing_chains`. Both budget switches and the configured Studio discovery signer must be available. `GET /networks` reports the effective signing setting.

Studio supplies an EIP-712 attestation with source `erc20_approval_logs` for these two chains. It covers the wallet’s historical ERC-20 Approval events for the allowed spenders and the current token catalog. The gateway checks the signature, scope and freshness and reads the onchain allowance for each candidate. An incomplete history blocks preparation.

The catalog comes from `@avaprotocol/protocols` 1.3.0. All eight Unichain tokens and all three Robinhood Chain tokens passed the atomic reset, rollback, owner installation and session spend fork tests at blocks 66528187 and 138094680 respectively. CI uses these committed block numbers on every run. The Ethereum and Base jobs use blocks 26437089 and 58780333. The Go factory read and the Foundry execution use the same block and wallet salt. When qualifying a new deployment, update the chain’s block number in `budget_mainnet_fork_test.go` and rerun its proof.

With `ALCHEMY_API_KEY`, the proof uses the gateway’s Alchemy endpoint for that chain. Operators can override the endpoint with `UNICHAIN_RPC_URL` or `ROBINHOOD_RPC_URL`. Each endpoint must serve historical state at the committed block. Alchemy lists the two mainnet subdomains as `unichain-mainnet` and `robinhood-mainnet`. [Alchemy supported chains](https://www.alchemy.com/docs/reference/node-supported-chains)

```sh
WALLET_BUDGET_MAINNET_FORK=1 go test -tags integration ./core/taskengine \
  -run '^TestBudgetAtomicResetAndInstall_MainnetForks/(130|4663)$' -count=1 -v
```

## Production rollout

Studio needs server-side `ALCHEMY_API_KEY` for both networks and `BLOCKSCOUT_API_KEY` for the Unichain history index. Budget installation uses the wallet’s own gas. A sponsored session operation requires separate Gas Manager policy coverage.

The local canary passed Studio partner authentication, fresh-wallet allocation, and signed approval discovery on both networks. Both preparations returned `BUDGET_FEE_INSUFFICIENT_ETH` with a positive `neededWei` and zero `availableWei`. The owner-signed install and confirmed batch send on each network are still pending.

The production configuration already lists both chain IDs. Deploying a gateway with this change activates them immediately. Track the outstanding canary receipts or the operator’s decision to proceed without them before deploying. After deployment, confirm both `walletBudgetSigning` flags through `GET /networks`. [Production rollout record](https://github.com/AvaProtocol/avs-infra/pull/31)
