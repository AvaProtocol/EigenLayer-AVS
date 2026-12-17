package taskengine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"

	"github.com/AvaProtocol/EigenLayer-AVS/core/chainio/aa"
	"github.com/dgraph-io/badger/v4"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

type budgetAuthorityCandidate struct {
	Module common.Address `json:"module"`
	Entity uint32         `json:"entity"`
	// Optional provenance lets retired grants recover their original teardown.
	// Missing history falls back to signer-only cleanup.
	Install *budgetAuthorityInstall `json:"install,omitempty"`
}

type budgetAuthorityInstall struct {
	Transaction common.Hash `json:"transaction"`
	Block       BudgetBlock `json:"block"`
	LogIndex    uint        `json:"logIndex"`
}

// Derived inventory only: a candidate is never evidence of live authority.
// Start is hash-anchored; Cursor and Candidates cover complete finalized pages.
// Current registration is checked separately on every call, including cache hits.
type budgetAuthorityInventory struct {
	Version    uint8                      `json:"version"`
	ChainID    int64                      `json:"chainId"`
	Wallet     common.Address             `json:"wallet"`
	Start      BudgetBlock                `json:"start"`
	Cursor     *BudgetBlock               `json:"cursor,omitempty"`
	Candidates []budgetAuthorityCandidate `json:"candidates"`
}

// v1 candidates lacked install provenance. Rebuild derived inventories once so
// already-scanned wallets can recover their original hook teardown as well.
const budgetAuthorityInventoryVersion uint8 = 2

func budgetAuthorityInventoryKey(chain int64, wallet common.Address) []byte {
	return []byte(fmt.Sprintf("budgetauthority:v2:%d:%s", chain, strings.ToLower(wallet.Hex())))
}

// Serialize each wallet's backfill and checkpoints through the caller's
// context, including the lock wait and RPCs. prepareBudgetPolicy already caps
// its lock/RPC stage at one minute; completed finalized pages survive retries.
func (v *pinnedBudgetView) budgetAuthorityCandidates(ctx context.Context, owner, wallet common.Address, code []byte) (map[[24]byte]budgetAuthorityCandidate, error) {
	release, err := v.n.budgetAuthorityLocks.acquire(ctx, budgetGateKey(v.chainID, common.Address{}, wallet))
	if err != nil {
		return nil, err
	}
	defer release()
	inventory, writable, err := v.loadBudgetAuthorityInventory(ctx, wallet)
	if err != nil {
		return nil, err
	}
	if inventory == nil {
		inventory, err = v.newBudgetAuthorityInventory(ctx, owner, wallet, code)
		if err != nil {
			return nil, err
		}
		if writable {
			if err = v.saveBudgetAuthorityInventory(inventory); err != nil {
				return nil, err
			}
		}
	}
	candidates := make(map[[24]byte]budgetAuthorityCandidate, len(inventory.Candidates))
	for _, candidate := range inventory.Candidates {
		candidates[aa.PackModuleEntity(candidate.Module, candidate.Entity)] = candidate
	}
	if inventory.Cursor != nil && inventory.Cursor.Number == v.block.Number {
		return candidates, nil
	}
	if err = v.extendBudgetAuthorityInventory(ctx, inventory, candidates, writable); err != nil {
		return nil, err
	}
	return candidates, nil
}

func (v *pinnedBudgetView) loadBudgetAuthorityInventory(ctx context.Context, wallet common.Address) (*budgetAuthorityInventory, bool, error) {
	raw, err := v.n.db.GetKey(budgetAuthorityInventoryKey(v.chainID, wallet))
	if errors.Is(err, badger.ErrKeyNotFound) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("%w: loading validation inventory: %w", ErrBudgetReadUnavailable, err)
	}
	var inventory budgetAuthorityInventory
	decodeErr := json.Unmarshal(raw, &inventory)
	if decodeErr == nil && !inventory.valid(v.chainID, wallet) {
		decodeErr = errors.New("inventory metadata does not match its wallet, chain or checkpoint")
	}
	if decodeErr != nil {
		// Invalid derived data is rebuilt, never interpreted as an empty scan.
		if v.n.logger != nil {
			v.n.logger.Warn("Rebuilding invalid budget authority inventory", "chain_id", v.chainID, "wallet", wallet.Hex(), "err", decodeErr)
		}
		return nil, true, nil
	}
	anchor := inventory.Start
	if inventory.Cursor != nil {
		anchor = *inventory.Cursor
	}
	if anchor.Number > v.block.Number {
		// An older pinned view cannot use future candidates or regress the
		// durable cursor belonging to a newer view.
		return nil, false, nil
	}
	canonical, err := budgetBlockAt(ctx, v.chain, new(big.Int).SetUint64(anchor.Number))
	if err != nil {
		return nil, false, err
	}
	if canonical.Hash != anchor.Hash {
		return nil, true, nil // Reorg: rebuild both the boundary and inventory.
	}
	return &inventory, true, nil
}

func (c *budgetAuthorityInventory) valid(chain int64, wallet common.Address) bool {
	if c.Version != budgetAuthorityInventoryVersion || c.ChainID != chain || c.Wallet != wallet || c.Start.Hash == (common.Hash{}) {
		return false
	}
	if c.Cursor == nil {
		return len(c.Candidates) == 0
	}
	return c.Cursor.Hash != (common.Hash{}) && c.Cursor.Number >= c.Start.Number
}

func (v *pinnedBudgetView) newBudgetAuthorityInventory(ctx context.Context, owner, wallet common.Address, code []byte) (*budgetAuthorityInventory, error) {
	from, err := v.budgetAuthorityFromBlock(ctx, owner, wallet, code)
	if err != nil {
		return nil, err
	}
	start, err := budgetBlockAt(ctx, v.chain, new(big.Int).SetUint64(from.Number))
	if err != nil {
		return nil, err
	}
	// A deployment event read from one fork must not anchor an inventory on
	// another: a later start could skip real validation installs.
	if from.Hash != (common.Hash{}) && from.Hash != start.Hash {
		return nil, fmt.Errorf("%w: account deployment event is not on the canonical chain", ErrBudgetReadUnavailable)
	}
	if err = v.VerifyCanonical(ctx); err != nil {
		return nil, err
	}
	return &budgetAuthorityInventory{Version: budgetAuthorityInventoryVersion, ChainID: v.chainID, Wallet: wallet, Start: start}, nil
}

func (v *pinnedBudgetView) saveBudgetAuthorityInventory(inventory *budgetAuthorityInventory) error {
	raw, err := json.Marshal(inventory)
	if err == nil {
		err = v.n.db.Set(budgetAuthorityInventoryKey(v.chainID, inventory.Wallet), raw)
	}
	if err != nil {
		return fmt.Errorf("%w: storing validation inventory: %w", ErrBudgetReadUnavailable, err)
	}
	return nil
}

func (v *pinnedBudgetView) extendBudgetAuthorityInventory(ctx context.Context, inventory *budgetAuthorityInventory, candidates map[[24]byte]budgetAuthorityCandidate, writable bool) error {
	finalized, err := budgetBlockAtTag(ctx, v.chain, "finalized")
	if err != nil {
		return err
	}
	if finalized.Number > v.block.Number {
		finalized = v.block
	}
	from := inventory.Start.Number
	if inventory.Cursor != nil {
		from = inventory.Cursor.Number + 1 // Cursor < pinned block, checked above.
	}
	query := ethereum.FilterQuery{Addresses: []common.Address{inventory.Wallet}, Topics: [][]common.Hash{{budgetValidationInstalled}}}
	if from <= finalized.Number {
		query.FromBlock, query.ToBlock = new(big.Int).SetUint64(from), new(big.Int).SetUint64(finalized.Number)
		err = v.forEachBudgetInventoryLogPage(ctx, query, func(logs []types.Log, end uint64) error {
			for _, log := range logs {
				if candidateErr := addBudgetAuthorityCandidate(inventory.Wallet, candidates, log); candidateErr != nil {
					return candidateErr
				}
			}
			checkpoint, checkpointErr := budgetBlockAt(ctx, v.chain, new(big.Int).SetUint64(end))
			if checkpointErr != nil {
				return checkpointErr
			}
			// This page is persisted before the final check. Confirm its
			// snapshot now so a mid-scan reorg cannot mix an old prefix with
			// a new canonical checkpoint that a later run would trust.
			if canonicalErr := v.VerifyCanonical(ctx); canonicalErr != nil {
				return canonicalErr
			}
			inventory.Cursor = &checkpoint
			inventory.Candidates = sortedBudgetAuthorityCandidates(candidates)
			if writable {
				return v.saveBudgetAuthorityInventory(inventory)
			}
			return nil
		})
		if err != nil {
			return err
		}
		if finalized.Number == v.block.Number {
			return nil
		}
		from = finalized.Number + 1
	}
	// Never persist the unfinalized tail. It is re-read through the pinned
	// head every time, so a reorg cannot hide a new install behind the cursor.
	query.FromBlock, query.ToBlock = new(big.Int).SetUint64(from), new(big.Int).SetUint64(v.block.Number)
	return v.forEachBudgetLog(ctx, query, func(log types.Log) error {
		return addBudgetAuthorityCandidate(inventory.Wallet, candidates, log)
	})
}

func addBudgetAuthorityCandidate(wallet common.Address, candidates map[[24]byte]budgetAuthorityCandidate, log types.Log) error {
	if log.Removed || log.Address != wallet || len(log.Topics) != 3 || log.Topics[0] != budgetValidationInstalled || log.Topics[2].Big().BitLen() > 32 {
		return fmt.Errorf("%w: malformed validation inventory", ErrBudgetReadUnavailable)
	}
	candidate := budgetAuthorityCandidate{Module: common.BytesToAddress(log.Topics[1].Bytes()), Entity: uint32(log.Topics[2].Big().Uint64())}
	if log.TxHash != (common.Hash{}) && log.BlockHash != (common.Hash{}) {
		candidate.Install = &budgetAuthorityInstall{Transaction: log.TxHash, Block: BudgetBlock{Number: log.BlockNumber, Hash: log.BlockHash}, LogIndex: log.Index}
	}
	key := aa.PackModuleEntity(candidate.Module, candidate.Entity)
	prior := candidates[key]
	if prior.Install == nil || candidate.Install != nil && (candidate.Install.Block.Number > prior.Install.Block.Number || candidate.Install.Block.Number == prior.Install.Block.Number && candidate.Install.LogIndex >= prior.Install.LogIndex) {
		candidates[key] = candidate
	}
	return nil
}

func sortedBudgetAuthorityCandidates(candidates map[[24]byte]budgetAuthorityCandidate) []budgetAuthorityCandidate {
	result := make([]budgetAuthorityCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		result = append(result, candidate)
	}
	sort.Slice(result, func(i, j int) bool {
		if result[i].Module == result[j].Module {
			return result[i].Entity < result[j].Entity
		}
		return bytes.Compare(result[i].Module[:], result[j].Module[:]) < 0
	})
	return result
}
