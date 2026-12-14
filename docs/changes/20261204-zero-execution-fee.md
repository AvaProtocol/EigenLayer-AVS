# Pause the gateway execution fee

**Date** 2026-12-04

**Status** Prepared for rollout

**Branch** `fix/disable-execution-fee-pricing`

**Related** [Wave C native-token pricing](20260902-wave-c-polygon-hyperliquid-maps.md)

The v0.7 sponsored send path collects no flat execution fee. The executor still converted that fee from USD before running a workflow. On HyperEVM (999), this rejected a zero-value WHYPE approval before its first step because the gateway has no HYPE/USD price source.

The executor now runs writes and native transfers without converting an execution fee. The Railway gateway config sets `fee_rates.execution_fee_usd` to zero for quotes and execution records on every chain. The configured credit limit still applies to outstanding balances, including on 999. This supersedes the execution-fee preflight described in the Wave C change.

Local verification passed with `make test/unit`, including the race detector. The fee-estimate test returns `0.000000 USD`. The executor tests reach a mocked UserOp send on chain 999, and the credit-limit test rejects an unpriceable outstanding balance.

To verify the rollout, check a fee estimate and a run record for a zero USD execution fee. Run the SDK sponsored-write test and match its successful zero approval to an EntryPoint receipt with a nonzero paymaster.
