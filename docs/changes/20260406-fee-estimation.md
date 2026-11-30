# Fee Estimation

## Overview

Workflow fees have three components, each with its own unit:

| Component | Unit | Purpose |
|-----------|------|---------|
| `execution_fee` | USD | Flat per-run platform fee |
| `cogs[]` | WEI | Per-node operational costs (gas, future: external API) |
| `value_fee` | PERCENTAGE | Effective value-fee rate, currently 0% |

Every fee field uses the `Fee{amount, unit}` structure — self-describing, no implicit units. Non-execution nodes (logic, reads, API calls) have **no fees**.

## Value-Capture Tiers

The gateway assigns tier 1 when a workflow contains an ETH transfer or contract write, including inside a loop. The matched rule is `default_on_chain_execution`. Other workflows get an unspecified tier and the rule `no_on_chain_execution`. A future override must match a fixed protocol and method or Skill template.

The configured schedule for future billing defaults to 0.03%, 0.09% and 0.18% for tiers 1, 2 and 3 respectively. For display, read the effective percentage from `valueFee.fee` and the monetary cost from `valueFee.chargeAmount`. With billing disabled, these are 0% and 0 wei for every tier.

### Reading executions across versions

- A missing `valueFee` means no fee result is available, as on a pending execution.
- A stored V1 execution with a `valueFee` but no `enabled` field carries an informational percentage. Those runs accrued zero value fee, including records that show 0.03%.
- New estimates and completed runs explicitly return `enabled: false` while billing is disabled. The REST schema retains the legacy `llm` enum member for SDK compatibility. The gateway emits `ruleBased`.

## What has no fee

| Node type | Fee | Reason |
|-----------|-----|--------|
| `contract_read` | Free | Read-only, no capital touched |
| `rest_api` | Free (value-capture), but may incur external API COGS | Off-chain call |
| `graphql_query` | Free | Off-chain query |
| `custom_code` | Free | Logic/computation only |
| `branch` | Free | Control flow |
| `filter` | Free | Data filtering |
| `balance` | Free | Read-only check |

## Operational costs (COGS)

Gas costs are estimated per on-chain node via `estimateCOGS()`, returned as `NodeCOGS` entries with `Fee{amount, unit: "WEI"}`. Gas estimation is independent of the value-capture tier.

Default gas estimates:
- `contract_write` — 150,000 gas units
- `eth_transfer` — 50,000 gas units
- `loop` — 300,000 gas units

Smart wallet creation (if the user's wallet doesn't exist yet) is included as a COGS entry with `cost_type: "walletCreation"` (canonical REST value — see `core/taskengine/fee_enums.go` and OpenAPI enum `NodeCOGSCostType`).

**External API costs (future):** When a workflow calls a paid external API (e.g., X/Twitter search), that COGS will be estimated and included in the `cogs[]` array.

## Configuration

Omitted fee rates use their defaults. Explicit zero values are preserved. The `tiers` settings are reserved for future billing.

```yaml
fee_rates:
  execution_fee_usd: 0.02   # Flat per-execution platform fee
  tiers:
    tier_1: 0.03             # Value-capture group 1
    tier_2: 0.09             # Value-capture group 2
    tier_3: 0.18             # Value-capture group 3
```

**Beta (free):**
```yaml
fee_rates:
  execution_fee_usd: 0.0
  tiers:
    tier_1: 0.0
    tier_2: 0.0
    tier_3: 0.0
```

## Billing & Settlement

The API returns fees in mixed units — each field is self-describing via `Fee.unit`.

### Enforcement split

| Component | Unit | Enforcement | Rationale |
|-----------|------|-------------|-----------|
| `execution_fee` | USD | **Converted to ETH at execution time, included in UserOp** | Reverts if insufficient balance |
| `cogs` (gas, API) | WEI | **Atomic in UserOp** — native token cost | Blockchain rejects if insufficient |
| `value_fee` | PERCENTAGE | Disabled. The charge is 0 wei. | No value-fee accrual |

No account balance system or prepaid deposits. The blockchain enforces hard costs — if the smart wallet doesn't have enough ETH, the UserOp reverts automatically.

### Proposed settlement flow for future billing

```
1. Build UserOp:
   - Include workflow contract calls
   - Include execution_fee (converted USD→ETH) + COGS transfer to Ava

2. Submit to bundler:
   - Sufficient balance → executes → fees collected atomically
   - Insufficient balance → reverts → nothing happens

3. After execution, calculate value_fee:
   - value_fee_eth = (tier_percentage × tx_value) / eth_price
   - Track as outstanding balance (may go negative)

4. If outstanding value_fee not repaid:
   - Block future executions until settled
```

## Implementation

### Key files

| File | Purpose |
|------|---------|
| `core/taskengine/fee_estimator.go` | `EstimateFees()`, `estimateCOGS()`, `classifyWorkflowValue()`, `buildCOGSFromSteps()` |
| `core/config/config.go` | `FeeRatesConfig` struct, YAML parsing with pointer fields |
| `protobuf/avs.proto` | `Fee`, `NativeToken`, `NodeCOGS`, `ValueFee`, `EstimateFeesResp`, `Execution` |
| `config/archived/aggregator.example.yaml` | Reference YAML with fee config |

### Fee estimation flow

```
EstimateFees(req)
  ├─ resolveRunnerAndWalletCreation() → runner address + wallet creation COGS (if needed)
  ├─ execution_fee                    → Fee{amount: "0.02", unit: "USD"}
  ├─ estimateCOGS()                   → NodeCOGS[] with Fee{amount, unit: "WEI"} per on-chain node
  ├─ classifyWorkflowValue()          → ValueFee{fee: Fee{amount, unit: "PERCENTAGE"}, tier, ...}
  └─ response                         → flat EstimateFeesResp (no totals, client computes)
```

### Proto messages

```protobuf
message Fee {
  string amount = 1;    // Numeric value as string
  string unit = 2;      // "USD", "WEI", "PERCENTAGE"
}

message NativeToken {
  string symbol = 1;    // e.g., "ETH"
  int32 decimals = 2;   // e.g., 18
}

message NodeCOGS {
  string node_id = 1;
  string cost_type = 2; // "gas", "externalApi", "walletCreation" (canonical REST values)
  Fee fee = 3;           // {amount: "150000000000000", unit: "WEI"}
  string gas_units = 4;
}

message ValueFee {
  Fee fee = 1;                       // effective percentage
  ExecutionTier tier = 2;
  string value_base = 3;            // "input_token_value"
  string classification_method = 4; // "ruleBased"
  float confidence = 5;
  string reason = 6;
  optional bool enabled = 7;
  Fee charge_amount = 8;
  string matched_rule = 9;
}
```

### EstimateFeesResp example responses

**Workflow 1: Alert-only** (contract_read → branch → rest_api)
```json
{
  "success": true,
  "chain_id": "11155111",
  "native_token": { "symbol": "ETH", "decimals": 18 },
  "execution_fee": { "amount": "0.020000", "unit": "USD" },
  "cogs": [],
  "value_fee": {
    "fee": { "amount": "0", "unit": "PERCENTAGE" },
    "enabled": false,
    "charge_amount": { "amount": "0", "unit": "WEI" },
    "tier": "EXECUTION_TIER_UNSPECIFIED",
    "value_base": "",
    "classification_method": "ruleBased",
    "confidence": 1.0,
    "matched_rule": "no_on_chain_execution",
    "reason": "Workflow has no on-chain execution nodes"
  },
  "discounts": [],
  "pricing_model": "v1"
}
```

**Workflow 2: Simple swap** (contract_read → branch → contract_write)
```json
{
  "success": true,
  "chain_id": "11155111",
  "native_token": { "symbol": "ETH", "decimals": 18 },
  "execution_fee": { "amount": "0.020000", "unit": "USD" },
  "cogs": [
    {
      "node_id": "write1",
      "cost_type": "gas",
      "fee": { "amount": "2575744500000", "unit": "WEI" },
      "gas_units": "150000"
    }
  ],
  "value_fee": {
    "fee": { "amount": "0", "unit": "PERCENTAGE" },
    "enabled": false,
    "charge_amount": { "amount": "0", "unit": "WEI" },
    "tier": "EXECUTION_TIER_1",
    "value_base": "input_token_value",
    "classification_method": "ruleBased",
    "confidence": 1.0,
    "matched_rule": "default_on_chain_execution",
    "reason": "On-chain execution defaults to tier 1. Value-fee billing is disabled."
  },
  "discounts": [],
  "pricing_model": "v1"
}
```

**Workflow 3: Liquidation protection** (contract_read → branch → contract_write → eth_transfer, new wallet)
```json
{
  "success": true,
  "chain_id": "11155111",
  "native_token": { "symbol": "ETH", "decimals": 18 },
  "execution_fee": { "amount": "0.020000", "unit": "USD" },
  "cogs": [
    {
      "node_id": "repay1",
      "cost_type": "gas",
      "fee": { "amount": "2575744500000", "unit": "WEI" },
      "gas_units": "150000"
    },
    {
      "node_id": "transfer1",
      "cost_type": "gas",
      "fee": { "amount": "858581500000", "unit": "WEI" },
      "gas_units": "50000"
    },
    {
      "node_id": "_wallet_creation",
      "cost_type": "walletCreation",
      "fee": { "amount": "6730592094800", "unit": "WEI" }
    }
  ],
  "value_fee": {
    "fee": { "amount": "0", "unit": "PERCENTAGE" },
    "enabled": false,
    "charge_amount": { "amount": "0", "unit": "WEI" },
    "tier": "EXECUTION_TIER_1",
    "value_base": "input_token_value",
    "classification_method": "ruleBased",
    "confidence": 1.0,
    "matched_rule": "default_on_chain_execution",
    "reason": "On-chain execution defaults to tier 1. Value-fee billing is disabled."
  },
  "discounts": [],
  "pricing_model": "v1",
  "warnings": ["Gas estimates use conservative fallback values. Actual costs may vary."]
}
```

### Execution response (after task runs)

The `Execution` message uses the same `Fee`/`NodeCOGS`/`ValueFee` structure:

```protobuf
message Execution {
  Fee execution_fee = 7;            // Fee{amount: "0.020000", unit: "USD"}
  repeated NodeCOGS cogs = 9;      // Actual gas from step receipts (via buildCOGSFromSteps)
  ValueFee value_fee = 10;         // Workflow-level value fee (via buildValueFee)
}
```

- `execution_fee` — always populated from config (known upfront)
- `cogs[]` — populated from actual step-level gas receipts after execution (real costs, not estimates)
- `value_fee` — populated after execution based on step composition (nil for pending executions where steps are unknown)
- Step-level gas tracking (`gas_used`, `gas_price`, `total_gas_cost` per step) is preserved as raw execution data

### Proposed total once value-fee billing is enabled

```
Total per execution = execution_fee + Σ(cogs) + (value_fee.percentage × tx_value)
                      |_______atomic (in UserOp)_______|   |____post-paid____|
```

`execution_fee` and `cogs` are known at estimation time. `value_fee` depends on actual transaction value at execution time. Today the value-fee charge is zero for every workflow.
