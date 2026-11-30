package taskengine

import (
	"fmt"
	"math/big"
	"strings"

	"errors"
	"github.com/AvaProtocol/EigenLayer-AVS/core/walletinventory"
	"github.com/AvaProtocol/EigenLayer-AVS/model"
	avsproto "github.com/AvaProtocol/EigenLayer-AVS/protobuf"
	"github.com/AvaProtocol/EigenLayer-AVS/storage"
	storageschema "github.com/AvaProtocol/EigenLayer-AVS/storage/schema"
	badger "github.com/dgraph-io/badger/v4"
	"github.com/ethereum/go-ethereum/common"
)

func UserTaskStoragePrefix(address common.Address) []byte {
	return []byte(fmt.Sprintf("u:%s", strings.ToLower(address.String())))
}

func SmartWalletTaskStoragePrefix(owner common.Address, smartWalletAddress common.Address) []byte {
	return []byte(fmt.Sprintf("u:%s:%s", strings.ToLower(owner.Hex()), strings.ToLower(smartWalletAddress.Hex())))
}

func WorkflowByStatusStoragePrefix(status avsproto.TaskStatus) []byte {
	return storageschema.WorkflowByStatusStoragePrefix(status)
}

// WalletByOwnerPrefix returns the storage prefix for all wallets owned by
// `owner` on chain `chainID`. Used to list wallets for a given user.
func WalletByOwnerPrefix(chainID int64, owner common.Address) []byte {
	return []byte(fmt.Sprintf(
		"w:%d:%s",
		chainID,
		strings.ToLower(owner.String()),
	))
}

// WalletStorageKey returns the primary key for a wallet record. The
// chain ID is the second segment so wallets on different chains
// (different factory addresses, different derived addresses) never
// collide in storage.
func WalletStorageKey(chainID int64, owner common.Address, smartWalletAddress string) string {
	return fmt.Sprintf(
		"w:%d:%s:%s",
		chainID,
		strings.ToLower(owner.Hex()),
		strings.ToLower(smartWalletAddress),
	)
}

// WorkflowStateKey returns the key for one entry of a workflow's durable,
// cross-run mutable state — the `{{state.*}}` store exposed to customCode.
//
// Scoped ONLY by taskID (no owner, no chain): every workflow has an isolated
// namespace, so a user with several monitoring workflows never has their state
// collide, and deleting a workflow can wipe exactly its state (see
// WorkflowStatePrefix). `stateKey` is a client-defined opaque string.
func WorkflowStateKey(taskID, stateKey string) []byte {
	return []byte(fmt.Sprintf("wfstate:%s:%s", taskID, stateKey))
}

// WorkflowStatePrefix returns the scan/cascade-delete prefix for all `{{state.*}}`
// entries of one workflow.
func WorkflowStatePrefix(taskID string) []byte {
	return []byte(fmt.Sprintf("wfstate:%s:", taskID))
}

// WalletBySaltKey returns the secondary index key that maps a
// (chainID, owner, factory, salt) tuple to its current canonical wallet
// address.
//
// The primary wallet record is keyed by the *derived* wallet address
// (`w:<chainID>:<owner>:<address>`), which means that when a factory's
// account implementation is upgraded and `factory.getAddress(owner, salt)`
// starts returning a new address, the new address looks like a brand-new
// wallet to the primary store and a fresh row gets inserted alongside the
// old one. This index lets us cheaply ask "for this (chainID, owner,
// factory, salt) tuple, which derived address is currently canonical?"
// so that the write path can detect the upgrade and mark the old row as
// stale instead of silently accumulating zombies.
//
// Salt is encoded in decimal (matching `(*big.Int).String()`) so the key
// is stable across encodings. The prefix is `wsalt:` (not `w:`) so it does
// not collide with `WalletByOwnerPrefix`.
func WalletBySaltKey(chainID int64, owner common.Address, factory common.Address, salt *big.Int) []byte {
	saltStr := "0"
	if salt != nil {
		saltStr = salt.String()
	}
	return []byte(fmt.Sprintf(
		"wsalt:%d:%s:%s:%s",
		chainID,
		strings.ToLower(owner.Hex()),
		strings.ToLower(factory.Hex()),
		saltStr,
	))
}

// LookupCanonicalWalletAddress returns the wallet address currently
// registered as canonical for the given (chainID, owner, factory, salt)
// tuple, or badger.ErrKeyNotFound if none has been recorded yet.
func LookupCanonicalWalletAddress(db storage.Storage, chainID int64, owner common.Address, factory common.Address, salt *big.Int) (common.Address, error) {
	raw, err := db.GetKey(WalletBySaltKey(chainID, owner, factory, salt))
	if err != nil {
		return common.Address{}, err
	}
	return common.HexToAddress(string(raw)), nil
}

// storedWallet reads a legacy/runtime row without materializing another network.
func storedWallet(db storage.Storage, chainID int64, owner common.Address, address string) (*model.SmartWallet, error) {
	raw, err := db.GetKey([]byte(WalletStorageKey(chainID, owner, address)))
	if err != nil {
		return nil, err
	}
	var wallet model.SmartWallet
	if err = wallet.FromStorageData(raw); err != nil {
		return nil, err
	}
	return &wallet, nil
}

// GetWallet resolves a global derived identity on the operation's network.
// Historical recovery records and designated EOAs retain their local shape.
func GetWallet(db storage.Storage, chainID int64, owner common.Address, smartWalletAddress string) (*model.SmartWallet, error) {
	wallet, err := storedWallet(db, chainID, owner, smartWalletAddress)
	if err != nil && !errors.Is(err, badger.ErrKeyNotFound) {
		return nil, err
	}
	if err == nil {
		if !walletinventory.IsDerived(wallet) || wallet.Retired || wallet.StaleDerivation {
			return wallet, nil
		}
		if _, globalErr := walletinventory.Get(db, owner, smartWalletAddress); errors.Is(globalErr, badger.ErrKeyNotFound) {
			return wallet, nil
		} else if globalErr != nil {
			return nil, globalErr
		}
	}
	return walletinventory.Materialize(db, chainID, owner, smartWalletAddress)
}

// StoreWallet updates already admitted MA v2 identities and persists legacy
// runtime/history records. New derived identities must pass inventory.Register.
// It persists the wallet record under its primary key
// (`w:<chainID>:<owner>:<address>`) and, when the wallet has a non-nil
// factory and salt and is not flagged stale, also writes the
// `(chainID, owner, factory, salt)` secondary index entry pointing at
// this wallet's address. Both writes happen in a single BatchWrite so
// the index can never be left dangling.
//
// Stale records (StaleDerivation == true) only update the primary entry —
// the secondary index intentionally continues to point at the new
// canonical wallet for that tuple, not the stale one.
func StoreWallet(db storage.Storage, chainID int64, owner common.Address, wallet *model.SmartWallet) error {
	if walletinventory.IsDerived(wallet) {
		return walletinventory.StoreCompatibility(db, chainID, owner, wallet)
	}
	if wallet.Address == nil {
		return fmt.Errorf("cannot store wallet with nil address")
	}
	walletKey := WalletStorageKey(chainID, owner, wallet.Address.String())
	updatedWalletData, err := wallet.ToJSON()
	if err != nil {
		return fmt.Errorf("failed to marshal wallet for storage (key: %s): %w", walletKey, err)
	}

	// Fast path: no secondary index to update.
	if wallet.StaleDerivation || wallet.Factory == nil || wallet.Salt == nil {
		return db.Set([]byte(walletKey), updatedWalletData)
	}

	indexKey := WalletBySaltKey(chainID, owner, *wallet.Factory, wallet.Salt)
	indexValue := []byte(strings.ToLower(wallet.Address.Hex()))
	return db.BatchWrite(map[string][]byte{
		walletKey:        updatedWalletData,
		string(indexKey): indexValue,
	})
}

// MarkWalletStale flips a wallet record's StaleDerivation and IsHidden
// flags and re-persists it. The secondary index is intentionally NOT
// updated by this call (StoreWallet skips the index for stale records),
// so callers that want the index to point at a fresh canonical wallet
// must call StoreWallet on the new wallet *after* this returns.
func MarkWalletStale(db storage.Storage, chainID int64, owner common.Address, smartWalletAddress string) error {
	wallet, err := GetWallet(db, chainID, owner, smartWalletAddress)
	if err != nil {
		return fmt.Errorf("failed to load wallet to mark stale (%s): %w", smartWalletAddress, err)
	}
	wallet.StaleDerivation = true
	wallet.IsHidden = true
	return StoreWallet(db, chainID, owner, wallet)
}

func WorkflowStorageKey(id string, status avsproto.TaskStatus) []byte {
	return storageschema.WorkflowStorageKey(id, status)
}

func TaskUserKey(t *model.Workflow) []byte {
	return []byte(fmt.Sprintf(
		"u:%s:%s:%s",
		strings.ToLower(t.Owner),
		strings.ToLower(t.SmartWalletAddress),
		t.Key(),
	))
}

func TaskExecutionPrefix(taskID string) []byte {
	return []byte(fmt.Sprintf("history:%s", taskID))
}

func TaskExecutionKey(t *model.Workflow, executionID string) []byte {
	return taskExecutionKeyByID(t.Id, executionID)
}

func taskExecutionKeyByID(taskID, executionID string) []byte {
	return []byte(fmt.Sprintf("history:%s:%s", taskID, executionID))
}

// Chain-scoped storage key variants for gateway mode.
// These prefix keys with chain_id to prevent collisions when multiple chains share one DB.

func ChainWorkflowStorageKey(chainID int64, id string, status avsproto.TaskStatus) []byte {
	return storageschema.ChainWorkflowStorageKey(chainID, id, status)
}

func ChainWorkflowByStatusStoragePrefix(chainID int64, status avsproto.TaskStatus) []byte {
	return storageschema.ChainWorkflowByStatusStoragePrefix(chainID, status)
}

func ChainTaskUserKey(chainID int64, t *model.Workflow) []byte {
	return []byte(fmt.Sprintf(
		"u:%d:%s:%s:%s",
		chainID,
		strings.ToLower(t.Owner),
		strings.ToLower(t.SmartWalletAddress),
		t.Key(),
	))
}

func ChainTaskExecutionPrefix(chainID int64, taskID string) []byte {
	return []byte(fmt.Sprintf("history:%d:%s", chainID, taskID))
}

func ChainTaskExecutionKey(chainID int64, t *model.Workflow, executionID string) []byte {
	return []byte(fmt.Sprintf(
		"history:%d:%s:%s",
		chainID,
		t.Id,
		executionID,
	))
}

func TaskTriggerKey(t *model.Workflow, executionID string) []byte {
	return []byte(fmt.Sprintf(
		"trigger:%s:%s",
		t.Id,
		executionID,
	))
}

// Pending execution queue (per task) — used to tie pre-created execution IDs
// to operator-triggered executions in FIFO order
func PendingExecutionPrefix(taskID string) []byte {
	return []byte(fmt.Sprintf("pending:%s:", taskID))
}

func PendingExecutionKey(t *model.Workflow, executionID string) []byte {
	return []byte(fmt.Sprintf("pending:%s:%s", t.Id, executionID))
}

// ExecutionIdFromStorageKey extracts the execution id from either a legacy
// (history:{taskID}:{executionID}) or chain-scoped
// (history:{chainID}:{taskID}:{executionID}) history key.
func ExecutionIdFromStorageKey(key []byte) string {
	parsed, err := ParseExecutionKey(key)
	if err != nil && err != ErrLegacyKey {
		return ""
	}
	return parsed.ExecutionID
}

// ExecutionIdFromPendingKey parses a pending key. Format never gained a
// chain prefix; kept on byte offsets.
func ExecutionIdFromPendingKey(key []byte) string {
	// key layout: pending:01JG2FE5MDVKBPHEG0PEYSDKAC:01JG2FE5MFKTH0754RGF2DMVY7
	// "pending:" = 8 bytes, task id = 26 bytes, colon = 1 => start at 8+26+1 = 35
	return string(key[35:])
}

// TaskIdFromExecutionStorageKey extracts the task id from either legacy or
// chain-scoped history keys.
func TaskIdFromExecutionStorageKey(key []byte) string {
	parsed, err := ParseExecutionKey(key)
	if err != nil && err != ErrLegacyKey {
		return ""
	}
	return parsed.TaskID
}

// TaskIdFromTaskStatusStorageKey extracts the task id from either legacy
// (u:{owner}:{wallet}:{taskID}) or chain-scoped
// (u:{chainID}:{owner}:{wallet}:{taskID}) user-task keys.
func TaskIdFromTaskStatusStorageKey(key []byte) []byte {
	parsed, err := ParseUserTaskKey(key)
	if err != nil && err != ErrLegacyKey {
		return nil
	}
	return []byte(parsed.TaskID)
}

func SecretStorageKey(secret *model.Secret) (string, error) {
	user := secret.User
	if user == nil {
		return "", fmt.Errorf("Secret is missing required user field")
	}

	key := ""
	if secret.WorkflowID != "" {
		// Ensure the workflow belongs to this user
		key = string(SecretStorageKeyForWorkflow(user, secret.Name, secret.WorkflowID))
	} else if secret.OrgID != "" {
		key = string(SecretStorageKeyForOrg(user, secret.OrgID, secret.Name))
	} else {
		key = string(SecretStorageKeyForUser(user, secret.Name))
	}
	return key, nil
}

func SecretStorageKeyForUser(u *model.User, name string) string {
	return fmt.Sprintf(
		"secret:_:%s:_:%s",
		strings.ToLower(u.Address.Hex()),
		name,
	)
}
func SecretStorageKeyForOrg(u *model.User, org string, name string) string {
	return fmt.Sprintf(
		"secret:%s:%s:_:%s",
		org,
		strings.ToLower(u.Address.Hex()),
		name,
	)
}
func SecretStorageKeyForWorkflow(u *model.User, name string, workflow string) string {
	return fmt.Sprintf(
		"secret:_:%s:%s:%s",
		strings.ToLower(u.Address.Hex()),
		workflow,
		name,
	)
}
func SecretStoragePrefix(u *model.User) string {
	return fmt.Sprintf("secret:_:%s", strings.ToLower(u.Address.Hex()))
}

// A key had this format secret:<org>:0xd7050816337a3f8f690f8083b5ff8019d50c0e50:<workflow-id>:telebot2
// example secret:_:0xd7050816337a3f8f690f8083b5ff8019d50c0e50:_:telebot2            secret for all workflow
// example secret:_:0xd7050816337a3f8f690f8083b5ff8019d50c0e50:workflow1234:telebot2 secret for workflow1234
func SecretNameFromKey(key string) *model.Secret {
	parts := strings.Split(key, ":")
	secretWithNameOnly := &model.Secret{
		Name: parts[4],
	}

	if parts[1] != "_" {
		secretWithNameOnly.OrgID = parts[1]
	}

	if parts[3] != "_" {
		secretWithNameOnly.WorkflowID = parts[3]
	}

	return secretWithNameOnly
}

// ContractWriteCounterKey returns the key for the contract write counter of a given eoa in our kv store
func ContractWriteCounterKey(eoa common.Address) []byte {
	return []byte(fmt.Sprintf("ct:cw:%s", strings.ToLower(eoa.Hex())))
}

// IsWalletHidden checks if a wallet is marked as hidden.
// It returns true if hidden, false otherwise. If the wallet is not found or an error occurs,
// it returns false and the error (except for badger.ErrKeyNotFound where it still returns false for IsHidden).
func IsWalletHidden(db storage.Storage, chainID int64, owner common.Address, smartWalletAddress string) (bool, error) {
	wallet, err := GetWallet(db, chainID, owner, smartWalletAddress)
	if err != nil {
		if err == badger.ErrKeyNotFound {
			return false, nil // Wallet doesn't exist, so not hidden by our definition, no error to bubble up for this specific check.
		}
		return false, err // Other error
	}
	if wallet == nil { // Should ideally not happen if err is nil, but as a safeguard
		return false, fmt.Errorf("wallet not found but no error returned for %s", smartWalletAddress)
	}
	return wallet.IsHidden, nil
}

// SetWalletHiddenStatus sets the hidden status of a specified wallet.
func SetWalletHiddenStatus(db storage.Storage, chainID int64, owner common.Address, smartWalletAddress string, hidden bool, limits ...int) error {
	limit := walletinventory.DefaultLimit
	if len(limits) > 0 {
		limit = limits[0]
	}
	if _, err := walletinventory.Get(db, owner, smartWalletAddress); err == nil {
		_, err = walletinventory.SetHidden(db, owner, smartWalletAddress, hidden, limit)
		return err
	} else if !errors.Is(err, badger.ErrKeyNotFound) {
		return err
	}

	wallet, err := GetWallet(db, chainID, owner, smartWalletAddress)
	if err != nil {
		// If wallet not found, and we intend to "unhide" (which is a no-op) or "hide" (which means creating it as hidden).
		// For simplicity, let's assume for now that SetWalletHiddenStatus operates on existing wallets.
		// If the requirement is to create a wallet if it doesn't exist and set its hidden status, this logic needs expansion.
		return fmt.Errorf("failed to get wallet %s to set hidden status: %w", smartWalletAddress, err)
	}
	if wallet == nil {
		return fmt.Errorf("wallet not found for %s but no error on GetWallet", smartWalletAddress)
	}
	if walletinventory.IsDerived(wallet) && !wallet.Retired && !wallet.StaleDerivation {
		// A missing global row must not let a leftover chain-only record use
		// the trusted compatibility writer to bypass restore admission. Hiding
		// can adopt it as hidden even at capacity. Recheck visibility afterwards
		// in case a concurrent registration won before this adoption.
		wallet.IsHidden = hidden
		if _, err = walletinventory.Register(db, chainID, owner, wallet, limit); err != nil {
			return err
		}
		_, err = walletinventory.SetHidden(db, owner, smartWalletAddress, hidden, limit)
		return err
	}

	if wallet.IsHidden == hidden {
		return nil // No change needed
	}

	// IsHidden is the only field written. Retired stays set, so unhiding
	// a retired wallet does not put it back in ListWallets.
	wallet.IsHidden = hidden
	return StoreWallet(db, chainID, owner, wallet)
}

// Fee ledger storage keys

// FeeLedgerKey returns the key for a user's outstanding value fee balance on
// a specific chain. Format: "fl:<chainID>:<owner_hex>" → JSON-encoded
// FeeLedgerEntry. Each chain maintains its own ledger so per-chain billing
// settlement is unambiguous.
func FeeLedgerKey(chainID int64, owner common.Address) []byte {
	return []byte(fmt.Sprintf("fl:%d:%s", chainID, strings.ToLower(owner.Hex())))
}

// FeeRecordKey returns the key for an individual fee record (audit trail).
// Format: "fr:<chainID>:<owner_hex>:<execution_id>" → JSON-encoded FeeRecord.
func FeeRecordKey(chainID int64, owner common.Address, executionID string) []byte {
	return []byte(fmt.Sprintf("fr:%d:%s:%s", chainID, strings.ToLower(owner.Hex()), executionID))
}

// FeeRecordPrefix returns the prefix for all fee records for an owner on
// a specific chain.
func FeeRecordPrefix(chainID int64, owner common.Address) []byte {
	return []byte(fmt.Sprintf("fr:%d:%s:", chainID, strings.ToLower(owner.Hex())))
}

// SessionPolicyChainPrefix scans every session policy on a chain, any owner.
// Used by the #763 drift sweep. Same `sp:` namespace as SessionPolicyPrefix.
func SessionPolicyChainPrefix(chainID int64) []byte {
	return []byte(fmt.Sprintf("sp:%d:", chainID))
}

// SessionPolicyPrefix scans every session policy an owner holds on a chain.
// Fresh `sp:` namespace — additive, no migration (avs-infra §7.4a).
func SessionPolicyPrefix(chainID int64, owner common.Address) []byte {
	return []byte(fmt.Sprintf(
		"sp:%d:%s:",
		chainID,
		strings.ToLower(owner.Hex()),
	))
}

// SessionPolicyKey is the primary key for one grant.
//
// Keyed by OWNER, not by wallet, because that is who the grant belongs to and
// who lists them. The wallet lives in the record's Runner field, so resolving
// "the grant for this wallet" is a prefix scan plus a filter — see
// core/taskengine/session_policy.go. Note this means entity-id uniqueness is
// per account while the key is per owner; allocation has to account for that.
func SessionPolicyKey(chainID int64, owner common.Address, policyID string) []byte {
	return []byte(fmt.Sprintf(
		"sp:%d:%s:%s",
		chainID,
		strings.ToLower(owner.Hex()),
		policyID,
	))
}
