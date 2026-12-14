package taskengine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
	"time"

	badger "github.com/dgraph-io/badger/v4"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/oklog/ulid/v2"

	"github.com/AvaProtocol/EigenLayer-AVS/core/chainio/aa"
	"github.com/AvaProtocol/EigenLayer-AVS/core/config"
	"github.com/AvaProtocol/EigenLayer-AVS/model"
	avsproto "github.com/AvaProtocol/EigenLayer-AVS/protobuf"
)

// Engine surface for /policies — ownership-gated wrappers over the session
// grant machinery, one per REST operation. The REST layer maps types and
// errors; everything that decides anything lives here.

// Sentinel errors the REST layer maps to specific statuses.
var (
	// ErrWalletNotOwned: the wallet is not the caller's → 404 (existence is
	// not confirmed to non-owners).
	ErrWalletNotOwned = errors.New("wallet is not owned by the caller")
	// ErrSessionEntityTaken: another grant claimed the entity between prepare
	// and submit → 409, prepare again.
	ErrSessionEntityTaken = errors.New("validation entity was taken while the grant was being signed")
	// The signed entity could not be read; retry submit with the same signature.
	ErrSessionEntityUnverified = errors.New("could not verify the signed validation entity on chain")
	// ErrSessionPolicyNotFound → 404.
	ErrSessionPolicyNotFound = errors.New("session policy not found")
	// ErrSessionWalletNotMAv2: grants only validate on Modular Account v2 runners.
	// A legacy SimpleAccount (or missing factory on the wallet record) must be
	// refused at prepare/submit so clients never collect a doomed owner signature.
	// Studio filters Auto to MA v2; this is the gateway belt-and-braces half.
	ErrSessionWalletNotMAv2 = errors.New("session grants require a Modular Account v2 smart wallet; legacy SimpleAccount cannot host session policies")
	// ErrSessionChainNotServed: the grant names a chain this gateway has no
	// config for → 400. Refused at prepare so no owner signature is ever
	// collected for a grant nothing here could send under.
	ErrSessionChainNotServed = errors.New("session grants must name a chain this gateway serves")
	// ErrSessionPolicySupersedeFailed: the new grant is stored and usable, but
	// revoking a previous one failed, so the runner is left ambiguous and
	// execute will refuse it. Distinct from a plain rejection because the
	// submit DID take effect — the client must not retry it (the entity is
	// spent), only clear the named leftovers.
	ErrSessionPolicySupersedeFailed = errors.New("the grant was stored but replacing the previous grant failed")
	// The stored revoke succeeded; only building owner cleanup failed.
	ErrPolicyRevokeCleanupUnavailable = errors.New("grant revoked off-chain but on-chain cleanup payload could not be built")
)

// PolicyValidationError marks authored client-input errors as safe for REST.
// RPC, storage and service configuration errors must never use this wrapper.
type PolicyValidationError struct {
	Cause error
}

func (e *PolicyValidationError) Error() string { return e.Cause.Error() }
func (e *PolicyValidationError) Unwrap() error { return e.Cause }

const SessionPolicyEntityUnverifiedCode = "POLICIES_ENTITY_UNVERIFIED"

// MaxSessionExpiresInSeconds is the largest relative lifetime that converts
// to a time.Duration without overflowing int64. A larger client value wraps
// and becomes a short or negative grant.
const MaxSessionExpiresInSeconds int64 = math.MaxInt64 / int64(time.Second)

// SessionPolicyInput carries one grant's declared shape between prepare and
// submit. On submit every field is the client's echo of what prepare
// returned; nothing in it is trusted — the grant is recomputed from it and
// the signature decides.
type SessionPolicyInput struct {
	Wallet        common.Address
	ChainID       int64
	AgentLabel    string
	Justification string
	Permissions   SessionPermissions

	// BasePolicyID distinguishes an omitted legacy prepare (nil) from a
	// client that believes there is no usable grant (pointer to "").
	BasePolicyID *string
	// DropTaskIDs are enabled tasks this grant may leave uncovered.
	DropTaskIDs []string
	// Addition set means create-or-update: merge with enabled tasks and
	// ignore Permissions until the merge replaces them.
	Addition *PolicyAddition
	// Budget is never echoed through the stateless signature route.
	GasFunding        string
	Budget            *WalletBudgetInput
	ApprovalDiscovery *BudgetApprovalDiscovery
	// ExpiresInSeconds is the new automation's horizon when Addition is
	// set and Addition.ValidUntilMs is zero.
	ExpiresInSeconds int64
	// AffectedOut receives enabled task ids this grant leaves uncovered
	// that DropTaskIDs named. Nil skips the report.
	AffectedOut *[]string
}

func (in *SessionPolicyInput) validate() error {
	if in.ChainID <= 0 {
		return fmt.Errorf("chain id %d is not valid", in.ChainID)
	}
	if strings.TrimSpace(in.AgentLabel) == "" {
		return fmt.Errorf("agent label is required")
	}
	return in.Permissions.validate(false) // Structural only; no RPC diagnostic can enter the public wrapper.
}

// bindAndValidatePermissions attaches the session signer, rejects a
// malformed permission set, and logs a contract-recipient exception.
// Prepare calls it once on the legacy full set and again on the merged
// addition, and submit calls it on the echoed set.
func (n *Engine) bindAndValidatePermissions(in *SessionPolicyInput) error {
	if in == nil {
		return &PolicyValidationError{Cause: fmt.Errorf("missing session policy input")}
	}
	if err := n.bindNativeRecipientChecks(in.ChainID, &in.Permissions); err != nil {
		return err
	}
	if err := in.validate(); err != nil {
		return &PolicyValidationError{Cause: err}
	}
	if err := in.Permissions.Validate(); err != nil {
		return err // Chain checks can fail internally; keep them out of public validation copy.
	}
	n.logContractRecipientException(*in)
	return nil
}

// ambiguousLegacyRepair reports whether a stacked grant may be replaced.
// Only an omitted basePolicyId means "I did not prepare against one grant".
// A present id, including "", was a claim about a single base and cannot
// be checked against two.
func ambiguousLegacyRepair(base *string, err error) bool {
	return base == nil && errors.Is(err, ErrSessionPolicyAmbiguous)
}

func (n *Engine) logContractRecipientException(in SessionPolicyInput) {
	if n == nil || n.logger == nil {
		return
	}
	if !in.Permissions.AllowContractRecipient || len(in.Permissions.NativeRecipients) == 0 {
		return
	}
	n.logger.Warn("session grant allows contract native recipients (any-function, ERC-20 uncapped)",
		"chain", in.ChainID, "wallet", in.Wallet.Hex())
}

// sessionSignerAddress is the signer the gateway assigns to new grants: the
// session_signer_private_key address, the same on every chain (see
// configuredSessionSigner for why one key serves every grant).
func (n *Engine) sessionSignerAddress() (common.Address, error) {
	if n.config == nil || n.config.SessionSignerPrivateKey == nil {
		return common.Address{}, fmt.Errorf("no session_signer_private_key configured; cannot assign a session signer")
	}
	return crypto.PubkeyToAddress(n.config.SessionSignerPrivateKey.PublicKey), nil
}

// sessionSignerRetired reports whether policy names a signer this gateway can
// no longer produce, so the grant cannot execute however well it covers a
// workflow. With no session signer configured there is nothing to compare
// against, so nothing is called retired; production always configures one.
func (n *Engine) sessionSignerRetired(policy *model.SessionPolicy) bool {
	if n == nil || policy == nil {
		return false
	}
	configured, err := n.sessionSignerAddress()
	if err != nil {
		return false
	}
	return policy.SessionSigner == nil || *policy.SessionSigner != configured
}

// requireOwnedWallet gates every policy operation on wallet ownership. The
// grant authorizes execution against the wallet, so acting on another
// owner's wallet — even just listing — is refused as not-found.
func (n *Engine) requireOwnedWallet(user *model.User, wallet common.Address) error {
	if user == nil {
		return fmt.Errorf("no authenticated user")
	}
	owned, err := n.userOwnsWalletOnAnyChain(user, wallet)
	if err != nil {
		return fmt.Errorf("checking wallet ownership: %w", err)
	}
	if !owned {
		return ErrWalletNotOwned
	}
	return nil
}

// requireServedChain refuses a grant naming a chain this gateway does not
// serve.
//
// The chain arrives in the request body, unsigned — a weaker input than the
// JWT `aud` that ResolveUserChainID already validates against this same set,
// and for the same reason: grants are stored chain-scoped (SessionPolicyKey,
// sp:<chainID>:*), so an unserved chain writes records no read path here ever
// comes back for.
//
// Refused rather than resolved to the default chain, which is what
// ResolveUserChainID does for a wallet read. Falling back is the wrong remedy
// for a grant — worse than the bug: the owner asks for one chain, signs a
// prompt naming it, and is handed spending authority on another. The chain is
// knowable here, before anything is asked of the wallet, so this fails ahead
// of the signing prompt rather than at the first send — where the grant reads
// as active and the failure names neither the chain nor the mismatch.
//
// Skipped when no positive chain is configured at all: knownChainIDs() is
// then [0] (placeholder configs), and every real chain would be refused.
//
// The refusal names only the chain the caller asked for. Which OTHER chains
// this gateway serves is gateway-wide config, and this check runs before
// wallet ownership is established (deliberately — it is the cheap one), so
// echoing the set would hand it to any authenticated caller rather than to
// the wallet's owner. It goes to the log instead, where an operator
// debugging a refusal can still see it.
func (n *Engine) requireServedChain(chainID int64) error {
	served := n.knownChainIDs()
	configured := false
	for _, id := range served {
		if id > 0 {
			configured = true
			break
		}
	}
	if !configured || n.isChainConfigured(chainID) {
		return nil
	}
	n.logger.Warn("session grant refused: chain not served",
		"requested_chain_id", chainID, "served_chain_ids", served)
	return fmt.Errorf("%w: chain %d", ErrSessionChainNotServed, chainID)
}

// requireMAv2SessionWallet refuses prepare/submit when the target runner is
// not Modular Account v2. Session policies install ERC-6900 modules; a v0.6
// SimpleAccount cannot validate them and would only produce opaque AA23 later.
func (n *Engine) requireMAv2SessionWallet(user *model.User, chainID int64, wallet common.Address) error {
	if err := n.requireOwnedWallet(user, wallet); err != nil {
		return err
	}
	rec, err := n.lookupOwnedWalletRecord(user, chainID, wallet)
	if err != nil {
		return fmt.Errorf("loading wallet %s for session grant: %w", wallet.Hex(), err)
	}
	if rec != nil && rec.IsEOA7702() {
		if err := rec.ValidateEOA7702Shape(); err != nil {
			return fmt.Errorf("%w: %v", ErrSessionWalletNotMAv2, err)
		}
		if rec.Delegate == nil || *rec.Delegate != config.SMA7702Delegate() {
			return fmt.Errorf("%w: eoa_7702 delegate is not the canonical SMA-7702", ErrSessionWalletNotMAv2)
		}
		if *rec.Address != user.Address {
			return fmt.Errorf("%w: eoa_7702 runner must be the owner EOA", ErrSessionWalletNotMAv2)
		}
		if err := n.assertEOA7702OnChain(context.Background(), chainID, wallet); err != nil {
			return err
		}
		return nil
	}
	if rec == nil || rec.Factory == nil || *rec.Factory == (common.Address{}) {
		return fmt.Errorf("%w: no factory recorded for %s", ErrSessionWalletNotMAv2, wallet.Hex())
	}
	if aa.RequireMAv2Factory(*rec.Factory) != nil {
		return fmt.Errorf("%w: wallet %s uses factory %s",
			ErrSessionWalletNotMAv2, wallet.Hex(), rec.Factory.Hex())
	}
	return nil
}

// lookupOwnedWalletRecord loads the stored smart-wallet row for (owner, wallet),
// preferring the grant's chainID then falling back to any known chain for
// CREATE2 records. eoa_7702 rows from another chain are skipped — designation
// is per-chain. badger.ErrKeyNotFound is "missing" (nil, nil); any other DB
// error is returned.
func (n *Engine) lookupOwnedWalletRecord(user *model.User, chainID int64, wallet common.Address) (*model.SmartWallet, error) {
	if n.db == nil || user == nil {
		return nil, fmt.Errorf("storage unavailable")
	}
	try := func(id int64) (*model.SmartWallet, error) {
		rec, err := GetWallet(n.db, id, user.Address, wallet.Hex())
		if err != nil {
			if errors.Is(err, badger.ErrKeyNotFound) {
				return nil, nil
			}
			return nil, err
		}
		return rec, nil
	}
	if chainID > 0 {
		rec, err := try(chainID)
		if err != nil {
			return nil, err
		}
		if rec != nil {
			return rec, nil
		}
	}
	for _, id := range n.knownChainIDs() {
		if id == chainID {
			continue
		}
		rec, err := try(id)
		if err != nil {
			return nil, err
		}
		if rec == nil {
			continue
		}
		// 7702 designation is per-chain. A Sepolia eoa_7702 row must not
		// authorize policies:* on Base (CREATE2 addresses are the ones
		// that are chain-invariant).
		if rec.IsEOA7702() {
			continue
		}
		return rec, nil
	}
	return nil, nil
}

// PrepareSessionPolicy allocates a grant and returns what the owner signs.
//
// No grant is stored, and an abandoned prepare leaves no grant behind. It is
// not entirely free of writes, though: the teardown check reads each candidate
// entity on chain and records TornDownAt for any the owner already cleared by
// hand. That write only syncs storage to what the chain already says, and is
// idempotent, so repeated or abandoned prepares are still safe — but a caller
// cannot assume prepare touches nothing.
//
// Takes the runner's write lock for the same reason submit does. Beyond
// serialising that write against a concurrent submit, it makes lock ownership
// uniform across everything that reaches dropClearedTeardownTargets, which is
// what lets that path use the non-locking marker: the mutex is not reentrant,
// and taking it twice wedges the shard instead of failing.
func (n *Engine) PrepareSessionPolicy(user *model.User, in SessionPolicyInput) (*PreparedSessionGrant, error) {
	return n.PrepareSessionPolicyWithContext(context.Background(), user, in)
}

//nolint:gocyclo // Existing legacy compositor; context only adds the separate budget dispatch.
func (n *Engine) PrepareSessionPolicyWithContext(ctx context.Context, user *model.User, in SessionPolicyInput) (*PreparedSessionGrant, error) {
	if in.Budget != nil || in.ApprovalDiscovery != nil {
		return n.prepareBudgetPolicy(ctx, user, in)
	}
	if in.GasFunding != "" {
		return nil, budgetInputError("gasFunding requires a budget preparation")
	}
	if in.ExpiresInSeconds < 0 || in.ExpiresInSeconds > MaxSessionExpiresInSeconds {
		return nil, &PolicyValidationError{Cause: fmt.Errorf("expiresInSeconds must be between 0 and %d", MaxSessionExpiresInSeconds)}
	}
	// An addition is merged under the lock, so its permissions are not
	// known yet. A legacy prepare still validates the echoed set first.
	if in.Addition == nil {
		if err := n.bindAndValidatePermissions(&in); err != nil {
			return nil, err
		}
	}
	if err := n.requireServedChain(in.ChainID); err != nil {
		return nil, err
	}
	if err := n.requireMAv2SessionWallet(user, in.ChainID, in.Wallet); err != nil {
		return nil, err
	}
	signer, err := n.sessionSignerAddress()
	if err != nil {
		return nil, err
	}

	// Read the current grant's leftover before taking the write lock. The
	// lock also blocks sends and preflight on this runner, so a slow eth_call
	// stays outside it. Submit re-reads while holding the lock; a spend in
	// this gap is SESSION_POLICY_BASE_CHANGED.
	var preCurrent *model.SessionPolicy
	var preRemainder *GrantRemainder
	preparedAt := time.Now()
	if in.Addition != nil {
		preCurrent, err = ActiveSessionPolicyForWallet(n.db, in.ChainID, user.Address, in.Wallet)
		if err != nil {
			return nil, err
		}
		// A stale base is already known from this load. Checking it before
		// the remainder read keeps an RPC failure from hiding
		// SESSION_POLICY_BASE_CHANGED. The check under the lock still
		// runs, for a grant that changes after this load.
		if in.BasePolicyID != nil && !policyIDMatches(*in.BasePolicyID, preCurrent) {
			return nil, newBaseChanged(preCurrent)
		}
		if preCurrent != nil {
			if isWalletBudget(preCurrent) {
				return n.prepareBudgetPolicy(ctx, user, in)
			}
			readCtx, cancel := context.WithTimeout(context.Background(), occupancyProbeTimeout)
			rem, readErr := n.resolveGrantRemainder(readCtx, preCurrent, in.Wallet)
			cancel()
			if readErr != nil {
				return nil, readErr
			}
			cloned := rem.clone()
			preRemainder = &cloned
		}
	}

	lock := sessionAuthorityLock(in.ChainID, user.Address, in.Wallet)
	lock.Lock()
	defer lock.Unlock()
	if err = budgetHoldPresent(n.db, in.ChainID, user.Address, in.Wallet); err != nil {
		return nil, err
	}
	if err := n.refuseBudgetStatelessReplacement(user, in); err != nil {
		return nil, err
	}

	teardownTargets, teardowns, teardownErr := n.resolveTeardowns(in.ChainID, user.Address, in.Wallet)
	if teardownErr != nil {
		return nil, teardownErr
	}

	var current *model.SessionPolicy
	if in.Addition != nil || in.BasePolicyID != nil {
		current, err = activeSessionPolicyLocked(n.db, in.ChainID, user.Address, in.Wallet)
		if err != nil {
			return nil, err
		}
	}
	if in.BasePolicyID != nil && !policyIDMatches(*in.BasePolicyID, current) {
		return nil, newBaseChanged(current)
	}
	var changes *PolicyChanges
	var kept []*avsproto.Task
	if in.Addition != nil {
		// The grant changed between the pre-lock read and this lock. The
		// base check above already refused a client that named the old id.
		// A prepare that did not name one merges against whoever is current,
		// and that read has to be for this grant.
		if !sameGrantID(preCurrent, current) {
			readCtx, cancel := context.WithTimeout(context.Background(), occupancyProbeTimeout)
			rem, readErr := n.resolveGrantRemainder(readCtx, current, in.Wallet)
			cancel()
			if readErr != nil {
				return nil, readErr
			}
			if current == nil {
				preRemainder = nil
			} else {
				cloned := rem.clone()
				preRemainder = &cloned
			}
		}
		tasks, listErr := n.enabledTasksForRunner(user.Address, in.Wallet)
		if listErr != nil {
			return nil, listErr
		}
		var dropped []string
		kept, dropped = tasksExceptDropped(workflowTasks(tasks), in.DropTaskIDs)
		priorOpt, priorErr := priorDelegatedMergeOption(n.db, in.ChainID, user.Address, in.Wallet, current)
		if priorErr != nil {
			return nil, priorErr
		}
		merged, ch, mergeErr := MergeSkillGrantWithRemainder(current, preRemainder, *in.Addition, kept, in.ChainID, preparedAt, time.Duration(in.ExpiresInSeconds)*time.Second, n.selfFundedGrantFeeOption(in.ChainID), priorOpt, WithTeardowns(teardowns))
		if mergeErr != nil {
			return nil, mergeErr
		}
		if in.AffectedOut != nil {
			*in.AffectedOut = dropped
		}
		in.Permissions = merged
		changes = &ch
		if err := n.bindAndValidatePermissions(&in); err != nil {
			return nil, err
		}
	}

	prepared, err := PrepareSessionGrant(n.db, in.ChainID, signer, strings.ToLower(ulid.Make().String()), SessionGrantRequest{
		Owner:             user.Address,
		Wallet:            in.Wallet,
		AgentLabel:        in.AgentLabel,
		Justification:     in.Justification,
		ValidUntil:        in.Permissions.ValidUntilMs,
		HooksFor:          in.Permissions.HooksFor,
		TeardownCheck:     n.teardownVerifier(),
		TeardownCtx:       context.Background(),
		OccupancyCheck:    n.occupancyFor(in.ChainID),
		OccupancyCtx:      context.Background(),
		Teardowns:         teardownTargets,
		TeardownsResolved: true,
	})
	if err != nil {
		return nil, err
	}
	attachDeclaredPermissions(prepared.Policy, in.Permissions)
	if changes != nil {
		prepared.SkillChanges = changes
		echo := in.Permissions
		prepared.EchoPermissions = &echo
		n.rememberSkillPrepare(prepared.Policy.ID, skillPrepareSnapshot{
			owner:      user.Address,
			wallet:     in.Wallet,
			chainID:    in.ChainID,
			addition:   *in.Addition,
			expiresIn:  time.Duration(in.ExpiresInSeconds) * time.Second,
			preparedAt: preparedAt,
			remainder:  preRemainder,
			tasks:      cloneTasks(kept),
		})
	}
	return prepared, nil
}

// selfFundedGrantFeeOption prices native gas into a grant when this chain
// does not sponsor UserOps. A sponsored chain, or an engine with no smart
// wallet config, keeps the cap as the ETH the workflow sends.
// resolveTeardowns is the set this runner's next install tears down, with
// already-cleared grants filtered and marked first (resolveTeardownTargets).
// One prepare or submit prices it into every merge and coverage check and
// hands the same set to PrepareSessionGrant. Callers hold the runner lock.
func (n *Engine) resolveTeardowns(chainID int64, owner, runner common.Address) ([]*model.SessionPolicy, []grantGasShape, error) {
	targets, err := resolveTeardownTargets(context.Background(), n.db, chainID, owner, runner, n.teardownVerifier())
	if err != nil {
		return nil, nil, err
	}
	return targets, teardownShapes(targets), nil
}

func (n *Engine) selfFundedGrantFeeOption(chainID int64) mergeOption {
	return WithSelfFundedGrantFee(chainID, n.selfFundedGrantFee(chainID))
}

func (n *Engine) selfFundedGrantFee(chainID int64) *big.Int {
	if n == nil {
		return nil
	}
	cfg := n.ResolveSmartWalletConfig(chainID)
	if cfg == nil || cfg.SponsorshipPolicyID() != "" {
		return nil
	}
	return NativeGrantMaxFee(chainID)
}

func workflowTasks(tasks []*model.Workflow) []*avsproto.Task {
	out := make([]*avsproto.Task, 0, len(tasks))
	for _, task := range tasks {
		if task != nil && task.Task != nil {
			out = append(out, task.Task)
		}
	}
	return out
}

// SubmitSessionPolicy verifies the owner's signature over a deterministic
// re-preparation of the grant, stores it as pending, and REPLACES whatever the
// runner had before. superseded lists the grants it revoked to do so.
//
// The client's echo is input, never truth: the install calldata, digest, and
// carrier nonce are all recomputed here from the declared permissions and the
// pinned (policyID, entityID, deadline). A tampered echo either fails
// signature recovery or is a differently-shaped grant that must survive full
// validation on its own merits — there is no path on which stored bytes
// diverge from what the owner's wallet displayed and signed.
//
// Replacement is unconditional rather than a flag the client sets. The send
// path uses exactly one grant per runner and refuses the rest, so a stacked
// second grant is unusable by construction — an opt-in would only mean the
// default leaves the wallet broken, and every client that never learned the
// flag (scripts, partners) would keep recreating the dual-grant failure.
// Scoping is per runner, matching what the send path resolves; it is
// deliberately NOT per capability, which would permit a pair the send path
// then refuses.
//
// The write lock spans the entity re-check, the store, and the supersede.
// Store-then-supersede is the order that matters on a crash: it can leave two
// usable grants, which fails closed and is repaired by granting again, whereas
// superseding first can leave zero — working authority destroyed for a
// replacement that never landed.
func (n *Engine) SubmitSessionPolicy(
	user *model.User,
	in SessionPolicyInput,
	policyID string,
	entityID uint32,
	deadline uint64,
	ownerSignature []byte,
) (policy *model.SessionPolicy, superseded []string, err error) {
	if err := n.refuseLegacyBudgetInput(user, in); err != nil {
		return nil, nil, err
	}
	if err := n.bindAndValidatePermissions(&in); err != nil {
		return nil, nil, err
	}
	// Submit re-derives the grant from the client's echo, so it re-checks the
	// chain too: prepare's verdict does not carry over to a body that names a
	// different one.
	if err := n.requireServedChain(in.ChainID); err != nil {
		return nil, nil, err
	}
	if err := n.requireMAv2SessionWallet(user, in.ChainID, in.Wallet); err != nil {
		return nil, nil, err
	}
	if _, err := ulid.ParseStrict(strings.ToUpper(policyID)); err != nil {
		return nil, nil, &PolicyValidationError{Cause: fmt.Errorf("policy id %q is not a ULID", policyID)}
	}
	if deadline <= uint64(time.Now().Unix()) {
		return nil, nil, &PolicyValidationError{Cause: fmt.Errorf("the signing window (deadline %d) has expired; prepare the grant again", deadline)}
	}
	signer, err := n.sessionSignerAddress()
	if err != nil {
		return nil, nil, err
	}

	lock := sessionAuthorityLock(in.ChainID, user.Address, in.Wallet)
	lock.Lock()
	defer lock.Unlock()
	if err = budgetHoldPresent(n.db, in.ChainID, user.Address, in.Wallet); err != nil {
		return nil, nil, err
	}
	if err := n.refuseBudgetStatelessReplacement(user, in); err != nil {
		return nil, nil, err
	}

	teardownTargets, teardowns, teardownErr := n.resolveTeardowns(in.ChainID, user.Address, in.Wallet)
	if teardownErr != nil {
		return nil, nil, teardownErr
	}
	teardownOpt := WithTeardowns(teardowns)

	current, err := activeSessionPolicyLocked(n.db, in.ChainID, user.Address, in.Wallet)
	if err != nil {
		// A stacked wallet has no single base. A legacy submit (no
		// basePolicyId) is how that state gets repaired: the new grant
		// replaces every usable one. A client that named a base cannot
		// be checked against two grants, so that error stands.
		if !ambiguousLegacyRepair(in.BasePolicyID, err) {
			return nil, nil, err
		}
		current = nil
	}
	if in.BasePolicyID != nil && !policyIDMatches(*in.BasePolicyID, current) {
		return nil, nil, newBaseChanged(current)
	}
	tasks, err := n.enabledTasksForRunner(user.Address, in.Wallet)
	if err != nil {
		return nil, nil, err
	}
	usableID := ""
	if current != nil {
		usableID = current.ID
	}
	snap := n.skillPrepareFor(policyID)
	var dropped []string
	if snap != nil && snap.matches(user.Address, in) {
		// One timeout for every token and the native cap. The write lock is
		// held, and it also blocks sends and preflight on this runner.
		readCtx, cancel := context.WithTimeout(context.Background(), occupancyProbeTimeout)
		var remPtr *GrantRemainder
		if current != nil {
			rem, readErr := n.resolveGrantRemainder(readCtx, current, in.Wallet)
			cancel()
			if readErr != nil {
				return nil, nil, readErr
			}
			cloned := rem.clone()
			remPtr = &cloned
		} else {
			cancel()
		}
		kept, _ := tasksExceptDropped(workflowTasks(tasks), in.DropTaskIDs)
		feeOpt := n.selfFundedGrantFeeOption(in.ChainID)
		priorOpt, priorErr := priorDelegatedMergeOption(n.db, in.ChainID, user.Address, in.Wallet, current)
		if priorErr != nil {
			return nil, nil, priorErr
		}
		merged, _, mergeErr := MergeSkillGrantWithRemainder(current, remPtr, snap.addition, kept, in.ChainID, snap.preparedAt, snap.expiresIn, feeOpt, priorOpt, teardownOpt)
		if mergeErr != nil {
			return nil, nil, skillSubmitMergeError(current, mergeErr, snap.tasks, kept)
		}
		if !sameSessionPermissions(merged, in.Permissions) {
			return nil, nil, explainSkillDrift(current, snap, remPtr, kept, in.Permissions, feeOpt, priorOpt, teardownOpt)
		}
		if current != nil {
			dropped, err = classifyCarriedCoverage(current, *remPtr, in, workflowTasks(tasks), time.Now(), feeOpt, teardownOpt)
		} else {
			dropped, err = classifyRunnerCoverage(in, workflowTasks(tasks), time.Now(), usableID, feeOpt, teardownOpt)
		}
	} else {
		dropped, err = classifyRunnerCoverage(in, workflowTasks(tasks), time.Now(), usableID, n.selfFundedGrantFeeOption(in.ChainID), teardownOpt)
	}
	if err != nil {
		return nil, nil, err
	}
	if in.AffectedOut != nil {
		*in.AffectedOut = dropped
	}

	prepared, err := PrepareSessionGrant(n.db, in.ChainID, signer, strings.ToLower(policyID), SessionGrantRequest{
		EntityID:          &entityID,
		Owner:             user.Address,
		Wallet:            in.Wallet,
		AgentLabel:        in.AgentLabel,
		Justification:     in.Justification,
		ValidUntil:        in.Permissions.ValidUntilMs,
		HooksFor:          in.Permissions.HooksFor,
		Deadline:          deadline,
		TeardownCheck:     n.teardownVerifier(),
		TeardownCtx:       context.Background(),
		OccupancyCheck:    n.occupancyFor(in.ChainID),
		OccupancyCtx:      context.Background(),
		Teardowns:         teardownTargets,
		TeardownsResolved: true,
	})
	if err != nil {
		return nil, nil, err
	}
	attachDeclaredPermissions(prepared.Policy, in.Permissions)

	stored, err := SubmitSessionGrant(n.db, prepared, ownerSignature)
	if err != nil {
		return nil, nil, err
	}
	n.forgetSkillPrepare(policyID)
	superseded, err = supersedeUsablePolicies(n.db, in.ChainID, user.Address, in.Wallet, stored.ID)
	if err != nil {
		// The grant landed; the runner is ambiguous. Say so rather than
		// returning a 201 the send path will refuse.
		return nil, superseded, fmt.Errorf("%w: %w", ErrSessionPolicySupersedeFailed, err)
	}
	return stored, superseded, nil
}

// ListSessionPoliciesForWallet returns the wallet's policies, newest first.
func (n *Engine) ListSessionPoliciesForWallet(user *model.User, chainID int64, wallet common.Address) ([]*model.SessionPolicy, error) {
	if err := n.requireOwnedWallet(user, wallet); err != nil {
		return nil, err
	}
	all, err := ListSessionPolicies(n.db, chainID, user.Address)
	if err != nil {
		return nil, err
	}
	out := make([]*model.SessionPolicy, 0, len(all))
	for _, p := range all {
		if p.Runner != nil && *p.Runner == wallet {
			out = append(out, p)
		}
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i] // ULID keys scan oldest-first
	}
	return out, nil
}

// GetSessionPolicyByID returns one policy, or ErrSessionPolicyNotFound.
func (n *Engine) GetSessionPolicyByID(user *model.User, chainID int64, wallet common.Address, policyID string) (*model.SessionPolicy, error) {
	policies, err := n.ListSessionPoliciesForWallet(user, chainID, wallet)
	if err != nil {
		return nil, err
	}
	for _, p := range policies {
		if strings.EqualFold(p.ID, policyID) {
			return p, nil
		}
	}
	return nil, ErrSessionPolicyNotFound
}

// RevokeSessionPolicyByID revokes one policy.
//
//   - deleted: always false after #763 B. Records are retained so the
//     entity stays reserved even when the grant had no InstallCall.
//   - cleanupRequired + cleanup: applied grant still installed on chain; owner
//     must execute the returned uninstallValidation call (#717 AC3).
//   - neither: pending grant retained as revoked so a late install can mark
//     AppliedAt and later cleanup; no entity is known on chain yet.
//
// Takes the runner's write lock for the same reason submit does: it changes
// which grant the send path will resolve, and must not interleave with a
// submit deciding the same question.
func (n *Engine) RevokeSessionPolicyByID(user *model.User, chainID int64, wallet common.Address, policyID string) (deleted, cleanupRequired bool, cleanup *OnChainRevokeCleanup, err error) {
	if err := n.requireOwnedWallet(user, wallet); err != nil {
		return false, false, nil, err
	}
	lock := sessionAuthorityLock(chainID, user.Address, wallet)
	lock.Lock()
	defer lock.Unlock()

	if err = budgetHoldPresent(n.db, chainID, user.Address, wallet); err != nil {
		return false, false, nil, err
	}
	policy, err := n.GetSessionPolicyByID(user, chainID, wallet, policyID)
	if err != nil {
		return false, false, nil, err
	}
	deleted, cleanupRequired, err = RevokeSessionGrant(n.db, policy)
	if err != nil {
		return false, false, nil, err
	}
	if cleanupRequired {
		built, buildErr := BuildOnChainRevokeCleanup(policy)
		if buildErr != nil {
			return false, true, nil, fmt.Errorf("%w: %w", ErrPolicyRevokeCleanupUnavailable, buildErr)
		}
		return false, true, built, nil
	}
	// Whether the record was removed is reported by RevokeSessionGrant rather
	// than re-derived here: inferring it from the policy's shape stays correct
	// only while "applied implies InstallCall" holds, and a caller that reads
	// deleted=true for a record still sitting in storage has no way to notice.
	return deleted, false, nil, nil
}

// attachDeclaredPermissions records the grant's declared shape on the policy
// for the manage screen and revocation cleanup. Display data — the signed
// truth is Grant.InstallCall.
func attachDeclaredPermissions(policy *model.SessionPolicy, perms SessionPermissions) {
	if policy == nil {
		return
	}
	policy.AllowedActions = perms.AllowedActions
	policy.NativeRecipients = perms.NativeRecipients
	policy.DelegatedNativeRecipients = perms.DelegatedNativeRecipients
	policy.AllowContractRecipient = perms.AllowContractRecipient
	if perms.NativeSpendCap != nil {
		native := *perms.NativeSpendCap
		native.GrantedCap = native.Amount
		policy.NativeSpendCap = &native
	}
	if perms.SpendCap != nil {
		spendCap := *perms.SpendCap
		spendCap.GrantedCap = spendCap.Amount
		policy.ERC20SpendCap = &spendCap
	}
	// Only persist the list when the client sent it. A singular-only grant
	// must not grow erc20SpendCaps: the schema says the array is present when
	// the grant capped more than the alias field.
	if len(perms.SpendCaps) == 0 {
		return
	}
	stored := make([]model.ERC20SpendCap, len(perms.SpendCaps))
	for i, cap := range perms.SpendCaps {
		stored[i] = cap
		stored[i].GrantedCap = cap.Amount
	}
	policy.ERC20SpendCaps = stored
	if policy.ERC20SpendCap != nil {
		return
	}
	first := stored[0]
	policy.ERC20SpendCap = &first
}
