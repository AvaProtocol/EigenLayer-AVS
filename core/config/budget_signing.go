package config

import (
	"slices"

	"github.com/AvaProtocol/EigenLayer-AVS/pkg/logger"
)

const (
	moralisDiscoverySource      = "moralis"
	approvalLogsDiscoverySource = "erc20_approval_logs"
)

// Each qualified signing network must specify the source Studio attests to.
var budgetSigningSources = map[int64]string{
	1:        moralisDiscoverySource,      // Ethereum
	56:       moralisDiscoverySource,      // BNB Chain
	130:      approvalLogsDiscoverySource, // Unichain
	4663:     approvalLogsDiscoverySource, // Robinhood Chain
	8453:     moralisDiscoverySource,      // Base
	42161:    moralisDiscoverySource,      // Arbitrum One
	11155111: moralisDiscoverySource,      // Sepolia
}

// BudgetDiscoverySource returns the expected source and whether the chain is
// qualified for signing. Other chains retain Moralis for unsigned preparation.
func BudgetDiscoverySource(chain int64) (source string, signingQualified bool) {
	if source, ok := budgetSigningSources[chain]; ok {
		return source, true
	}
	return moralisDiscoverySource, false
}

// BudgetSigningEnabledForChain keeps deployment opt-in separate from protocol
// support. Merely upgrading the binary must not enable mainnet signing.
func (c *Config) BudgetSigningEnabledForChain(chain int64) bool {
	if c == nil || !c.WalletBudgetPreparationEnabled || !c.WalletBudgetSigningEnabled {
		return false
	}
	if _, qualified := BudgetDiscoverySource(chain); !qualified {
		return false
	}
	if len(c.WalletBudgetSigningChains) == 0 {
		return chain == 11155111
	}
	return slices.Contains(c.WalletBudgetSigningChains, chain)
}

// Report ignored entries without changing rollout settings or broadening support.
func (c *Config) warnBudgetSigningChains(log logger.Logger) {
	seen := make(map[int64]bool, len(c.WalletBudgetSigningChains))
	for _, chain := range c.WalletBudgetSigningChains {
		if seen[chain] {
			log.Warn("Ignoring duplicate wallet_budget_signing_chains entry", "chain_id", chain)
			continue
		}
		seen[chain] = true
		if _, qualified := BudgetDiscoverySource(chain); !qualified {
			log.Warn("Ignoring unqualified wallet_budget_signing_chains entry", "chain_id", chain)
		}
	}
}
