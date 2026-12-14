# BalanceNode reads Unichain, Robinhood Chain and HyperEVM through Zerion

- **Date**: 2026-12-13
- **Status**: Implemented
- **Branch**: feat/zerion-balance-fallback
- **Related**: avs-infra `chains/unichain.md`, `chains/robinhood.md`; studio#2167 (Studio's own Zerion fallback); AvaProtocol/protocols#44

## Problem

The BalanceNode reads balances only through the Moralis Data API, which does not index Unichain (130), Robinhood Chain (4663) or HyperEVM (999). `normalizeChainID` returned `unsupported chain` for them. Every Skill that starts with a BalanceNode failed its first step on those chains: Batch send to wallets (one-time and recurring), the Uniswap swaps, Wallet Sweep and the stop-loss.

## Decision

Zerion is the BalanceNode's provider for those three chains. Every chain Moralis indexes stays on Moralis. GoldRush (Covalent) was the alternative and was not chosen.

- **Routing.** `runBalance` tries the Moralis map first, then `zerionChainIDMap`. A chain in neither still fails with `unsupported chain`. Zerion chain ids: `unichain`, `robinhood`, `hyperevm`, confirmed with `GET /v1/chains/` on 2026-12-13.
- **Key.** `macros.secrets.zerion_api_key` (env `ZERION_API_KEY`) is a platform secret. Like `moralis_api_key`, it is kept out of `apContext.configVars`. If the key is empty, the node fails with a clear error.
- **Request.** `GET /v1/wallets/{address}/positions/` with `filter[positions]=only_simple`, the chain id, `currency=usd` and `filter[trash]=only_non_trash` (`no_filter` when spam is included). Auth is Basic, with the key as the username.
  - The read follows `links.next` up to five pages of 100. More than that fails as incomplete instead of truncating, matching the Moralis path.
  - A 429 gets one retry after `ratelimit-reset`, capped at two seconds.
- **Output.** The token maps are the same as on the Moralis path:
  - Each token carries symbol, name, raw and formatted balance, decimals and tokenAddress. The native coin uses the `0xEeee…EEeE` sentinel.
  - `usdPrice` and `usdValue` appear only when Zerion has them.
  - The `tokenAddresses` filter, its zero-balance smart default and the min-USD filter behave as before.
  - Zerion lists only held positions, so a requested token the wallet doesn't hold comes back as a zero-balance `UNKNOWN` row, like Moralis's Phase 3.

## Accepted limitations

- Zerion has no approvals endpoint. The BalanceNode doesn't need one; Studio's approval scans keep skipping these chains.
- The key is the free tier of the Zerion account. Its rate-limit headers on 2026-12-13 showed 1 request/second and 300 calls a day. Paid plans start at $149/month.

## Rollout

- Set `ZERION_API_KEY` on the Railway gateway and add `zerion_api_key: "${ZERION_API_KEY}"` under `macros.secrets` in `railway/configs/gateway-railway.yaml` (avs-infra). This is the same key Studio uses in Vercel.
- If the key isn't set, the three chains fail with "zerion API key is not configured", where they now fail with `unsupported chain`. Moralis chains are unaffected.

## Verification

- `go test ./core/taskengine/ -run 'Zerion|TestBalanceNode|Secret'` passes. It covers chain routing, field mapping, pagination, the trash, min-USD and token filters, the synthesized unheld token, the 429 retry, the missing key and the platform-secret denylist.
- After rollout, run a BalanceNode with `nodes.run` on 130 and 4663 for a wallet with a known balance, and compare the result with the explorer.
