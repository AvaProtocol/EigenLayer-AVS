package rest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"
	"github.com/labstack/echo/v4"

	"github.com/AvaProtocol/EigenLayer-AVS/aggregator/rest/generated"
	restmw "github.com/AvaProtocol/EigenLayer-AVS/aggregator/rest/middleware"
	"github.com/AvaProtocol/EigenLayer-AVS/core/taskengine"
	"github.com/AvaProtocol/EigenLayer-AVS/model"
	"github.com/AvaProtocol/EigenLayer-AVS/pkg/erc4337/userop"
)

// /wallets/{address}/policies — the grant screen's backend.
//
// Granting is prepare → sign → submit (master doc §7.5 as reshaped by
// §7.4a): prepare allocates and returns the EIP-712 payload, the owner's
// wallet signs it, submit verifies and persists. Prepare stores nothing;
// submit trusts nothing — the grant is recomputed from the echoed fields and
// the signature is the only authority.
//
// Every handler authorizes via ensurePermission (LevelUserRefusePartner):
// partner assertions are refused; user JWT is required.

// policyChainID resolves the chain: explicit value wins, then the JWT's
// audience chain. Zero means unresolvable (single-chain deployments have an
// aud; a request with neither is malformed).
func policyChainID(ctx echo.Context, explicit *int64) int64 {
	if explicit != nil && *explicit > 0 {
		return *explicit
	}
	if authed := restmw.UserFromContext(ctx); authed != nil {
		return authed.ChainID
	}
	return 0
}

// policyAuth is the shared preamble: permission level for the operation,
// then path-address validation.
func (s *Server) policyAuth(ctx echo.Context, op string, address generated.EthereumAddress) (*model.User, common.Address, error) {
	p, err := s.ensurePermission(ctx, op)
	if err != nil {
		return nil, common.Address{}, err
	}
	if !common.IsHexAddress(string(address)) {
		return nil, common.Address{}, badRequest("POLICIES_BAD_ADDRESS", "Invalid wallet address",
			"The {address} path parameter must be a valid 0x-prefixed hex address.")
	}
	return p.User, common.HexToAddress(string(address)), nil
}

// PrepareWalletPolicy allocates a grant and returns the payload to sign.
func (s *Server) PrepareWalletPolicy(ctx echo.Context, address generated.EthereumAddress) error {
	user, wallet, err := s.policyAuth(ctx, OpPrepareWalletPolicy, address)
	if err != nil {
		return err
	}
	var req generated.PreparePolicyRequest
	if err := ctx.Bind(&req); err != nil {
		return badRequest("POLICIES_BAD_BODY", "Invalid request body", err.Error())
	}
	budget, err := budgetInputFromAPI(req.Budget)
	if err != nil {
		return mapPolicyError(err)
	}
	discovery, err := budgetDiscoveryFromAPI(req.ApprovalDiscovery)
	if err != nil {
		return mapPolicyError(err)
	}
	// Matches the published contract (openapi.yaml minimum: 60, maximum:
	// MaxSessionExpiresInSeconds). A sub-minute grant expires before its
	// first operation can mine. A value past the maximum overflows
	// time.Duration and would wrap into a short grant.
	if req.Budget == nil && req.ApprovalDiscovery == nil && req.ExpiresInSeconds < 60 {
		return badRequest("POLICIES_BAD_EXPIRY", "Invalid expiry", "expiresInSeconds must be at least 60.")
	}
	if req.ExpiresInSeconds > taskengine.MaxSessionExpiresInSeconds {
		return badRequest("POLICIES_BAD_EXPIRY", "Invalid expiry",
			fmt.Sprintf("expiresInSeconds must be at most %d.", taskengine.MaxSessionExpiresInSeconds))
	}
	var affected []string
	in := taskengine.SessionPolicyInput{
		Wallet:            wallet,
		ChainID:           req.ChainId,
		AgentLabel:        req.AgentLabel,
		Justification:     deref(req.Justification),
		BasePolicyID:      req.BasePolicyId,
		DropTaskIDs:       derefStrings(req.DropTaskIds),
		ExpiresInSeconds:  req.ExpiresInSeconds,
		AffectedOut:       &affected,
		Budget:            budget,
		ApprovalDiscovery: discovery,
	}
	if req.GasFunding != nil {
		in.GasFunding = string(*req.GasFunding)
	}
	if req.Add != nil {
		// The addition is a fragment. Top-level permission fields are the
		// legacy full set and are ignored once add is present.
		addition, err := additionFromAPI(*req.Add)
		if err != nil {
			return badRequest("POLICIES_BAD_PERMISSIONS", "Invalid permissions", err.Error())
		}
		in.Addition = &addition
	} else if req.Budget == nil {
		perms, err := permissionsFromAPI(req.AllowedActions, req.Erc20SpendCap, req.Erc20SpendCaps, req.NativeRecipients, req.NativeSpendCap, req.AllowContractRecipient, req.DelegatedNativeRecipients, nowMs()+req.ExpiresInSeconds*1000)
		if err != nil {
			return badRequest("POLICIES_BAD_PERMISSIONS", "Invalid permissions", err.Error())
		}
		in.Permissions = perms
	}

	prepared, err := s.engine.PrepareSessionPolicyWithContext(ctx.Request().Context(), user, in)
	if err != nil {
		return mapPolicyError(err)
	}
	if prepared.BudgetPreparation != nil {
		out, mappingErr := budgetPreparationToAPI(prepared.BudgetPreparation)
		if mappingErr != nil {
			return mappingErr
		}
		return ctx.JSON(http.StatusOK, out)
	}

	policy := prepared.Policy
	typedData, err := typedDataJSON(policy)
	if err != nil {
		return err
	}
	out := generated.PreparedPolicy{
		PolicyId:      generated.Ulid(policy.ID),
		ChainId:       generated.ChainId(policy.ChainID),
		EntityId:      int64(policy.EntityID),
		SessionSigner: generated.EthereumAddress(policy.SessionSigner.Hex()),
		Deadline:      int64(policy.Grant.Deadline),
		ValidUntil:    policy.ValidUntil,
		Digest:        prepared.Digest.Hex(),
		TypedData:     typedData,
	}
	applySkillPrepare(&out, prepared)
	if len(affected) > 0 {
		out.AffectedTaskIds = &affected
	}
	return ctx.JSON(http.StatusOK, out)
}

// SubmitWalletPolicy verifies the owner's signature and stores the grant.
func (s *Server) SubmitWalletPolicy(ctx echo.Context, address generated.EthereumAddress) error {
	user, wallet, err := s.policyAuth(ctx, OpSubmitWalletPolicy, address)
	if err != nil {
		return err
	}
	var req generated.SubmitPolicyRequest
	if err := ctx.Bind(&req); err != nil {
		return badRequest("POLICIES_BAD_BODY", "Invalid request body", err.Error())
	}
	if req.Budget != nil {
		budget, err := budgetInputFromAPI(req.Budget)
		if err != nil {
			return mapPolicyError(err)
		}
		// Never reinterpret an owner-budget intent as a stateless grant, even
		// when the caller sends all of the old fields alongside it.
		_, _, err = s.engine.SubmitSessionPolicy(user, taskengine.SessionPolicyInput{
			Wallet: wallet, ChainID: int64(req.ChainId), AgentLabel: req.AgentLabel, Budget: budget,
		}, string(req.PolicyId), uint32(req.EntityId), uint64(req.Deadline), nil)
		if err != nil {
			return mapPolicyError(err)
		}
		return fmt.Errorf("budget intent unexpectedly accepted by stateless submit")
	}
	signature := common.FromHex(req.Signature)
	if len(signature) != 65 {
		return badRequest("POLICIES_BAD_SIGNATURE", "Invalid signature",
			"signature must be 65 hex-encoded bytes (r ++ s ++ v).")
	}
	if req.EntityId <= 0 || req.EntityId > int64(^uint32(0)) {
		return badRequest("POLICIES_BAD_ENTITY", "Invalid entity id", "entityId is out of range.")
	}
	if req.Deadline <= 0 {
		return badRequest("POLICIES_BAD_DEADLINE", "Invalid deadline", "deadline must be positive.")
	}
	perms, err := permissionsFromAPI(req.AllowedActions, req.Erc20SpendCap, req.Erc20SpendCaps, req.NativeRecipients, req.NativeSpendCap, req.AllowContractRecipient, req.DelegatedNativeRecipients, req.ValidUntil)
	if err != nil {
		return badRequest("POLICIES_BAD_PERMISSIONS", "Invalid permissions", err.Error())
	}

	var affected []string
	policy, superseded, err := s.engine.SubmitSessionPolicy(user, taskengine.SessionPolicyInput{
		Wallet:        wallet,
		ChainID:       int64(req.ChainId),
		AgentLabel:    req.AgentLabel,
		Justification: deref(req.Justification),
		Permissions:   perms,
		BasePolicyID:  req.BasePolicyId,
		DropTaskIDs:   derefStrings(req.DropTaskIds),
		AffectedOut:   &affected,
	}, string(req.PolicyId), uint32(req.EntityId), uint64(req.Deadline), signature)
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("Policy submit refused", "policy_id", string(req.PolicyId), "chain_id", int64(req.ChainId), "entity_id", req.EntityId, "error", err)
		}
		return mapPolicyError(err)
	}
	resp := s.submitPolicyToAPI(policy, superseded)
	if len(affected) > 0 {
		resp.AffectedTaskIds = &affected
	}
	return ctx.JSON(http.StatusCreated, resp)
}

// ListWalletPolicies lists the wallet's grants, newest first.
func (s *Server) ListWalletPolicies(ctx echo.Context, address generated.EthereumAddress, params generated.ListWalletPoliciesParams) error {
	user, wallet, err := s.policyAuth(ctx, OpListWalletPolicies, address)
	if err != nil {
		return err
	}
	chainID := policyChainID(ctx, (*int64)(params.ChainId))
	if chainID <= 0 {
		return badRequest("POLICIES_BAD_CHAIN_ID", "Chain unresolvable",
			"Provide ?chainId= or authenticate with a chain-scoped token.")
	}
	policies, err := s.engine.ListSessionPoliciesForWallet(user, chainID, wallet)
	if err != nil {
		return mapPolicyError(err)
	}
	items := make([]generated.SessionPolicy, 0, len(policies))
	readCtx, cancel := context.WithTimeout(ctx.Request().Context(), 10*time.Second)
	defer cancel()
	for _, p := range policies {
		items = append(items, s.policyReadToAPI(readCtx, p))
	}
	return ctx.JSON(http.StatusOK, generated.SessionPolicyList{Items: items})
}

// GetWalletPolicy returns one grant.
func (s *Server) GetWalletPolicy(ctx echo.Context, address generated.EthereumAddress, policyID generated.Ulid, params generated.GetWalletPolicyParams) error {
	user, wallet, err := s.policyAuth(ctx, OpGetWalletPolicy, address)
	if err != nil {
		return err
	}
	chainID := policyChainID(ctx, (*int64)(params.ChainId))
	if chainID <= 0 {
		return badRequest("POLICIES_BAD_CHAIN_ID", "Chain unresolvable",
			"Provide ?chainId= or authenticate with a chain-scoped token.")
	}
	policy, err := s.engine.GetSessionPolicyByID(user, chainID, wallet, string(policyID))
	if err != nil {
		return mapPolicyError(err)
	}
	return ctx.JSON(http.StatusOK, s.policyReadToAPI(ctx.Request().Context(), policy))
}

// onChainCleanupAPI maps the engine cleanup payload to the OpenAPI type.
func onChainCleanupAPI(c *taskengine.OnChainRevokeCleanup) *generated.OnChainRevokeCleanup {
	if c == nil {
		return nil
	}
	return &generated.OnChainRevokeCleanup{
		EntityId: int64(c.EntityID),
		Target:   generated.EthereumAddress(c.Target.Hex()),
		CallData: generated.Hex("0x" + common.Bytes2Hex(c.CallData)),
		ChainId:  c.ChainID,
	}
}

// RevokeWalletPolicy revokes one grant.
func (s *Server) RevokeWalletPolicy(ctx echo.Context, address generated.EthereumAddress, policyID generated.Ulid, params generated.RevokeWalletPolicyParams) error {
	user, wallet, err := s.policyAuth(ctx, OpRevokeWalletPolicy, address)
	if err != nil {
		return err
	}
	chainID := policyChainID(ctx, (*int64)(params.ChainId))
	if chainID <= 0 {
		return badRequest("POLICIES_BAD_CHAIN_ID", "Chain unresolvable",
			"Provide ?chainId= or authenticate with a chain-scoped token.")
	}
	deleted, cleanupRequired, cleanup, err := s.engine.RevokeSessionPolicyByID(user, chainID, wallet, string(policyID))
	if err != nil {
		return mapPolicyError(err)
	}
	status := generated.RevokePolicyResponseStatus("revoked")
	if deleted {
		status = generated.RevokePolicyResponseStatus("deleted")
	}
	resp := generated.RevokePolicyResponse{
		Status:                 status,
		OnChainCleanupRequired: cleanupRequired,
	}
	if cleanup != nil {
		// Owner-executable uninstallValidation. Studio (or any wallet client)
		// sends this as a plain call to the runner — the controller cannot
		// self-uninstall a policied grant (spike R4 / #717).
		resp.OnChainCleanup = onChainCleanupAPI(cleanup)
	}
	return ctx.JSON(http.StatusOK, resp)
}

// ── mapping ───────────────────────────────────────────────────────────────

// permissionsFromAPI translates wire permissions into the engine's set.
func permissionsFromAPI(
	actions *[]generated.AllowedAction,
	spendCap *generated.Erc20SpendCap,
	spendCaps *[]generated.Erc20SpendCap,
	nativeRecipients *[]generated.EthereumAddress,
	nativeSpendCap *generated.NativeSpendCap,
	allowContractRecipient *bool,
	delegatedNativeRecipients *[]generated.DelegatedNativeRecipient,
	validUntilMs int64,
) (taskengine.SessionPermissions, error) {
	perms := taskengine.SessionPermissions{ValidUntilMs: validUntilMs}
	if actions != nil && len(*actions) == 0 {
		return perms, errors.New("allowedActions must contain at least one action when present")
	}
	if actions != nil {
		for _, a := range *actions {
			if !common.IsHexAddress(string(a.Target)) {
				return perms, errors.New("allowed action target is not a valid address")
			}
			target := common.HexToAddress(string(a.Target))
			perms.AllowedActions = append(perms.AllowedActions, model.AllowedAction{
				Target:    &target,
				Selectors: a.Selectors,
			})
		}
	}
	if spendCap != nil {
		cap, err := erc20SpendCapFromAPI(*spendCap)
		if err != nil {
			return perms, err
		}
		perms.SpendCap = cap
	}
	if spendCaps != nil && len(*spendCaps) == 0 {
		return perms, errors.New("erc20SpendCaps must contain at least one cap when present")
	}
	if spendCaps != nil && len(*spendCaps) > 0 {
		perms.SpendCaps = make([]model.ERC20SpendCap, 0, len(*spendCaps))
		for i, raw := range *spendCaps {
			cap, err := erc20SpendCapFromAPI(raw)
			if err != nil {
				return perms, fmt.Errorf("erc20SpendCaps[%d]: %w", i, err)
			}
			perms.SpendCaps = append(perms.SpendCaps, *cap)
		}
	}
	if nativeRecipients != nil && len(*nativeRecipients) == 0 {
		return perms, errors.New("nativeRecipients must contain at least one address when present")
	}
	if nativeRecipients != nil {
		for i, raw := range *nativeRecipients {
			if !common.IsHexAddress(string(raw)) {
				return perms, fmt.Errorf("native recipient %d is not a valid address", i)
			}
			addr := common.HexToAddress(string(raw))
			perms.NativeRecipients = append(perms.NativeRecipients, &addr)
		}
	}
	if nativeSpendCap != nil {
		perms.NativeSpendCap = &model.NativeSpendCap{Amount: nativeSpendCap.Amount}
	}
	if allowContractRecipient != nil {
		perms.AllowContractRecipient = *allowContractRecipient
	}
	if delegatedNativeRecipients != nil && len(*delegatedNativeRecipients) == 0 {
		return perms, errors.New("delegatedNativeRecipients must contain at least one acknowledgement when present")
	}
	if delegatedNativeRecipients != nil {
		for i, raw := range *delegatedNativeRecipients {
			if !common.IsHexAddress(string(raw.Recipient)) {
				return perms, fmt.Errorf("delegated native recipient %d is not a valid address", i)
			}
			if !common.IsHexAddress(string(raw.Delegate)) {
				return perms, fmt.Errorf("delegated native recipient %d delegate is not a valid address", i)
			}
			recipient := common.HexToAddress(string(raw.Recipient))
			delegate := common.HexToAddress(string(raw.Delegate))
			perms.DelegatedNativeRecipients = append(perms.DelegatedNativeRecipients, model.DelegatedNativeRecipient{
				Recipient: &recipient,
				Delegate:  &delegate,
			})
		}
	}
	return perms, nil
}

func erc20SpendCapFromAPI(spendCap generated.Erc20SpendCap) (*model.ERC20SpendCap, error) {
	if !common.IsHexAddress(string(spendCap.Token)) {
		return nil, errors.New("spend cap token is not a valid address")
	}
	token := common.HexToAddress(string(spendCap.Token))
	return &model.ERC20SpendCap{Token: &token, Amount: spendCap.Amount}, nil
}

// policyReadToAPI reconciles owner cleanup on list/detail requests only. Grant
// writes and internal engine lookups keep their existing locking and reads.
func (s *Server) policyReadToAPI(ctx context.Context, p *model.SessionPolicy) generated.SessionPolicy {
	err := s.engine.RefreshSessionPolicyCleanup(ctx, p, s.policyCleanupRPC(p.ChainID))
	out := s.policyToAPI(p)
	if err != nil && !errors.Is(err, context.Canceled) {
		s.logPolicyCleanupUnavailable(out, "verification", err)
	}
	return out
}

func (s *Server) policyCleanupRPC(chainID int64) *ethclient.Client {
	if s.smartWalletRpcByChain != nil {
		return s.smartWalletRpcByChain[chainID]
	}
	// Only a matching primary chain may use the single-chain client. A
	// missing gateway client must never fall back to another chain.
	if s.config != nil && s.config.SmartWallet != nil && s.config.SmartWallet.ChainID == chainID {
		return s.smartWalletRpc
	}
	return nil
}

// policyToAPI renders a policy for responses. Grant material — install
// calldata, carrier nonce, owner signature — is secret-grade and never leaves
// storage. Revoked+applied policies may include onChainCleanup (derived
// uninstall only) so clients can finish teardown without re-revoking. The
// cleanup requirement survives even when that payload cannot be built.
func (s *Server) policyToAPI(p *model.SessionPolicy) generated.SessionPolicy {
	out := generated.SessionPolicy{
		Id:                     p.ID,
		ChainId:                p.ChainID,
		Status:                 generated.SessionPolicyStatus(p.Status),
		EntityId:               int64(p.EntityID),
		AgentLabel:             p.AgentLabel,
		ValidUntil:             p.ValidUntil,
		CreatedAt:              p.CreatedAt,
		OnChainCleanupRequired: p.Status == model.SessionPolicyRevoked && p.Grant.NeedsOnChainCleanup(),
	}
	if p.Runner != nil {
		out.Runner = p.Runner.Hex()
	}
	s.applyPolicyCleanup(&out, p)
	if p.SessionSigner != nil {
		out.SessionSigner = p.SessionSigner.Hex()
	}
	if p.Justification != "" {
		out.Justification = &p.Justification
	}
	if p.Sizing != "" {
		sizing := generated.BudgetSizing(p.Sizing)
		out.Sizing = &sizing
	}
	if p.BudgetStartedAt != 0 {
		out.BudgetStartedAt = &p.BudgetStartedAt
	}
	if len(p.BudgetStartAmounts) != 0 {
		caps := []generated.Erc20SpendCap{}
		for _, cap := range p.BudgetStartAmounts {
			if cap.Token != nil {
				caps = append(caps, generated.Erc20SpendCap{Token: generated.EthereumAddress(cap.Token.Hex()), Amount: cap.Amount})
			}
		}
		out.BudgetStartAmounts = &caps
	}
	if p.BudgetStartNative != nil {
		out.BudgetStartNative = &generated.NativeSpendCap{Amount: p.BudgetStartNative.Amount}
	}
	out.AllowedActions, out.Erc20SpendCap, out.Erc20SpendCaps, out.NativeRecipients,
		out.NativeSpendCap, out.AllowContractRecipient, out.DelegatedNativeRecipients = permissionsFieldsToAPI(taskengine.SessionPermissions{
		AllowedActions: p.AllowedActions, SpendCap: p.ERC20SpendCap, SpendCaps: p.ERC20SpendCaps,
		NativeRecipients: p.NativeRecipients, NativeSpendCap: p.NativeSpendCap,
		AllowContractRecipient: p.AllowContractRecipient, DelegatedNativeRecipients: p.DelegatedNativeRecipients,
	})
	// Retain the existing empty-array response for stored action rows whose
	// targets are all missing; the shared converter normally omits that case.
	if len(p.AllowedActions) > 0 && out.AllowedActions == nil {
		empty := []generated.AllowedAction{}
		out.AllowedActions = &empty
	}
	return out
}

func (s *Server) applyPolicyCleanup(out *generated.SessionPolicy, p *model.SessionPolicy) {
	// TornDownAt records a verified teardown: never rebuild or advertise it.
	if !out.OnChainCleanupRequired {
		return
	}
	cleanup, err := taskengine.BuildOnChainRevokeCleanup(p)
	if err != nil {
		s.logPolicyCleanupUnavailable(*out, "payload", err)
		return
	}
	out.OnChainCleanup = onChainCleanupAPI(cleanup)
}

type policyCleanupWarningKey struct {
	chainID  generated.ChainId
	wallet   generated.EthereumAddress
	policyID generated.Ulid
	stage    string
	cause    string
}

type policyCleanupWarningState struct {
	mu   sync.Mutex
	last time.Time
}

func policyCleanupFailureClass(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	var failure *taskengine.PolicyCleanupReadError
	if errors.As(err, &failure) {
		return failure.Kind
	}
	return "other"
}

func (s *Server) allowPolicyCleanupWarning(key policyCleanupWarningKey, now time.Time) bool {
	value, _ := s.policyCleanupWarnings.LoadOrStore(key, &policyCleanupWarningState{})
	state, ok := value.(*policyCleanupWarningState)
	if !ok {
		return true // A limiter fault must not silence the diagnostic.
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if !state.last.IsZero() && now.Sub(state.last) < time.Minute {
		return false
	}
	state.last = now
	return true
}

func (s *Server) logPolicyCleanupUnavailable(policy generated.SessionPolicy, stage string, err error) {
	if s.logger == nil {
		return
	}
	cause := policyCleanupFailureClass(err)
	key := policyCleanupWarningKey{chainID: policy.ChainId, wallet: policy.Runner, policyID: policy.Id, stage: stage, cause: cause}
	if !s.allowPolicyCleanupWarning(key, time.Now()) {
		return
	}
	s.logger.Warn("Policy on-chain cleanup unavailable", "policy_id", policy.Id,
		"chain_id", policy.ChainId, "wallet", policy.Runner, "stage", stage, "cause_class", cause, "error", err)
}

// submitPolicyToAPI renders the submit response: the stored policy plus the
// grants this submit replaced.
//
// SubmitPolicyResponse is `allOf: [SessionPolicy, {supersededPolicyIds}]`,
// which oapi-codegen flattens into a separate struct rather than an embedded
// one — hence the field-by-field copy. TestSubmitPolicyResponseCarriesEverySessionPolicyField
// fails if the two schemas ever drift apart.
func (s *Server) submitPolicyToAPI(p *model.SessionPolicy, superseded []string) generated.SubmitPolicyResponse {
	base := s.policyToAPI(p)
	out := generated.SubmitPolicyResponse{
		Id:                        base.Id,
		Runner:                    base.Runner,
		ChainId:                   base.ChainId,
		Status:                    generated.SubmitPolicyResponseStatus(base.Status),
		EntityId:                  base.EntityId,
		SessionSigner:             base.SessionSigner,
		AgentLabel:                base.AgentLabel,
		Justification:             base.Justification,
		AllowedActions:            base.AllowedActions,
		Erc20SpendCap:             base.Erc20SpendCap,
		Erc20SpendCaps:            base.Erc20SpendCaps,
		NativeRecipients:          base.NativeRecipients,
		DelegatedNativeRecipients: base.DelegatedNativeRecipients,
		NativeSpendCap:            base.NativeSpendCap,
		AllowContractRecipient:    base.AllowContractRecipient,
		ValidUntil:                base.ValidUntil,
		CreatedAt:                 base.CreatedAt,
		OnChainCleanupRequired:    base.OnChainCleanupRequired,
		OnChainCleanup:            base.OnChainCleanup,
	}
	// Required in the schema and always emitted, empty on a first grant: a
	// client asking "did this replace anything" reads an empty array rather
	// than having to treat a missing key as the same thing.
	ids := make([]generated.Ulid, 0, len(superseded))
	for _, id := range superseded {
		ids = append(ids, generated.Ulid(id))
	}
	out.SupersededPolicyIds = ids
	return out
}

// typedDataJSON renders the eth_signTypedData_v4 payload for the prepare
// response — built from the SAME fields the digest was computed over, so the
// wallet signs exactly what submit will verify.
func typedDataJSON(policy *model.SessionPolicy) (map[string]interface{}, error) {
	typed := userop.DeferredActionTypedData(
		bigChainID(policy.ChainID), *policy.Runner,
		policy.Grant.CarrierNonce, policy.Grant.Deadline, policy.Grant.InstallCall)
	raw, err := json.Marshal(typed)
	if err != nil {
		return nil, err
	}
	var out map[string]interface{}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}

	// go-ethereum's TypedDataDomain has no `omitempty`, so marshalling it
	// emits name, version and salt as empty strings even though this domain
	// declares neither. EIP-712 says a verifier reads the domain through its
	// TYPE, so the digest is unaffected — but strict clients validate the
	// object, and ethers v6 rejects the payload outright ("invalid BytesLike
	// value" for salt: ""). Emit only what EIP712Domain declares.
	out["domain"] = filterToDeclaredFields(out["domain"], typed.Types["EIP712Domain"])
	return out, nil
}

// filterToDeclaredFields drops domain keys the EIP712Domain type does not
// declare. Keyed off the type rather than a hardcoded list so a future domain
// that does carry a name or version keeps it without another fix here.
func filterToDeclaredFields(domain interface{}, declared []apitypes.Type) interface{} {
	fields, ok := domain.(map[string]interface{})
	if !ok {
		return domain
	}
	kept := make(map[string]interface{}, len(declared))
	for _, f := range declared {
		if v, present := fields[f.Name]; present {
			kept[f.Name] = v
		}
	}
	return kept
}

// mapPolicyError translates engine sentinels into REST problems.
func mapPolicyError(err error) error {
	if problem := ownerAccountHTTP(err); problem != nil {
		return problem
	}
	var budgetError *taskengine.BudgetPolicyError
	var conflict *taskengine.PolicyConflictError
	var refusal *taskengine.NativeRecipientRefusal
	var validation *taskengine.PolicyValidationError
	switch {
	case errors.As(err, &budgetError):
		status := http.StatusBadRequest
		if budgetError.Code == taskengine.BudgetDiscoveryUnavailableCode {
			status = http.StatusServiceUnavailable
		} else if budgetError.Code == taskengine.BudgetPreparationLimitCode {
			status = http.StatusTooManyRequests
		} else if budgetError.Code == taskengine.BudgetAuthorityUnknownCode || budgetError.Code == taskengine.BudgetChangingCode || budgetError.Code == taskengine.BudgetFeeCeilingCode || budgetError.Code == taskengine.BudgetRouteUnsupportedCode || budgetError.Code == taskengine.BudgetHandoffRequiredCode || budgetError.Code == taskengine.BudgetReplaceRefusedCode || budgetError.Code == taskengine.BudgetDiscoveryRequiredCode || budgetError.Code == taskengine.BudgetResetUnsupportedCode || budgetError.Code == taskengine.BudgetFeeInsufficientCode || budgetError.Code == taskengine.BudgetSponsorshipUnavailableCode || budgetError.Code == taskengine.BudgetLegacyGrantPendingCode {
			status = http.StatusConflict
		}
		problem := &restmw.HTTPError{Status: status, Code: budgetError.Code, Title: "Budget request refused", Detail: budgetError.Detail, Token: budgetError.Details["token"], Spender: budgetError.Details["spender"], NeededWei: budgetError.Details["neededWei"], AvailableWei: budgetError.Details["availableWei"]}
		if budgetError.Code == taskengine.BudgetRetiredGrantInstalledCode {
			problem.Status = http.StatusConflict
			if cleanup := budgetError.OnChainCleanup; cleanup != nil {
				problem.OnChainCleanup = &restmw.ProblemOnChainCleanup{EntityID: int64(cleanup.EntityID), Target: cleanup.Target.Hex(), CallData: hexutil.Encode(cleanup.CallData), ChainID: cleanup.ChainID}
			}
		}
		if budgetError.Code == taskengine.BudgetLegacyGrantPendingCode {
			problem.LegacyGrantDeadline = budgetError.LegacyGrantDeadline
		}
		return problem
	case errors.Is(err, taskengine.ErrBudgetReadUnavailable):
		return &restmw.HTTPError{Status: http.StatusServiceUnavailable, Code: taskengine.BudgetReadUnavailableCode, Title: "Budget couldn't be prepared", Detail: "The gateway could not complete the required checks. Check the service status before preparing a fresh review.", Cause: err}
	case errors.As(err, &conflict):
		return policyConflictHTTP(conflict)
	case errors.As(err, &refusal):
		return nativeRecipientRefusalHTTP(refusal)
	case errors.Is(err, taskengine.ErrSessionPolicyUnsized):
		return badRequest("POLICIES_BAD_PERMISSIONS", "Invalid permissions", err.Error())
	case errors.Is(err, taskengine.ErrSessionNativeCapUnsized):
		// The engine returns this as a PolicyConflictError, which the case
		// above already copies onto a 409. This branch is the same code for
		// a bare sentinel, so it cannot fall through to POLICIES_REJECTED.
		return &restmw.HTTPError{
			Status: http.StatusConflict,
			Code:   taskengine.SessionPolicyNativeUnsizedCode,
			Title:  "A running automation has an ETH amount that cannot be sized",
			Detail: err.Error(),
		}
	case errors.Is(err, taskengine.ErrSessionWalletNotMAv2):
		return badRequest("SESSION_WALLET_NOT_MA_V2", err.Error(), "")
	case errors.Is(err, taskengine.ErrSessionChainNotServed):
		// Distinct from POLICIES_REJECTED so a client can tell "wrong chain"
		// from "bad grant" and re-prepare against a chain we serve.
		return badRequest("POLICIES_CHAIN_NOT_SERVED", "Chain not served", err.Error())
	case errors.Is(err, taskengine.ErrWalletNotOwned), errors.Is(err, taskengine.ErrSessionPolicyNotFound):
		// Existence is not confirmed to non-owners: both cases read as 404.
		return &restmw.HTTPError{Status: http.StatusNotFound, Code: "POLICIES_NOT_FOUND",
			Title: "Not found", Detail: "No such wallet or policy for this account."}
	case errors.Is(err, taskengine.ErrSessionEntityTaken):
		return &restmw.HTTPError{Status: http.StatusConflict, Code: "POLICIES_ENTITY_TAKEN",
			Title: "Grant allocation superseded", Detail: err.Error() + " Prepare the grant again."}
	case errors.Is(err, taskengine.ErrSessionEntityUnverified):
		return &restmw.HTTPError{Status: http.StatusServiceUnavailable, Code: taskengine.SessionPolicyEntityUnverifiedCode,
			Title: "Grant allocation could not be verified", Detail: err.Error() + " Retry submit with the same signature before its signing window expires."}
	case errors.Is(err, taskengine.ErrSessionPolicySupersedeFailed):
		// The grant IS stored. Do not tell the client to retry the submit —
		// the entity is spent, so a retry only fails. The wallet now holds
		// more than one usable grant and will refuse to execute until the
		// leftovers are revoked (or another grant replaces them all).
		return &restmw.HTTPError{Status: http.StatusInternalServerError, Code: "POLICIES_SUPERSEDE_FAILED",
			Title: "Grant stored, previous grant not replaced", Detail: err.Error() +
				" List this wallet's policies and revoke the older usable ones, or grant again to replace them."}
	case errors.Is(err, taskengine.ErrGrantSignerMismatch):
		return badRequest("POLICIES_BAD_SIGNATURE", "Signature does not match", err.Error())
	case strings.Contains(err.Error(), taskengine.SessionPolicyEntityOccupiedCode):
		// Bounded occupancy probe exhausted (#763 A). The account still has
		// leftover entities; granting cannot allocate a free one. 400 so
		// the owner is not asked to sign a doomed payload.
		return badRequest(taskengine.SessionPolicyEntityOccupiedCode, "Validation entity occupied", err.Error())
	case strings.Contains(err.Error(), taskengine.SessionPolicyTooManyNativeRecipientsCode):
		return badRequest(taskengine.SessionPolicyTooManyNativeRecipientsCode, "Too many native recipients", err.Error())
	case strings.Contains(err.Error(), taskengine.SessionPolicyRecipientDelegateChangedCode):
		// Before NOT_EOA. A changed delegate is a different refusal Studio
		// can parse, and its text must not be swallowed by the broader code.
		return badRequest(taskengine.SessionPolicyRecipientDelegateChangedCode, "Acknowledged delegate changed", err.Error())
	case strings.Contains(err.Error(), taskengine.SessionPolicyRecipientNotAcknowledgedCode):
		return badRequest(taskengine.SessionPolicyRecipientNotAcknowledgedCode, nativeRecipientNotAcknowledgedTitle, err.Error())
	case strings.Contains(err.Error(), taskengine.SessionPolicyRecipientNotEOACode):
		return badRequest(taskengine.SessionPolicyRecipientNotEOACode, "Native recipient is not an EOA", err.Error())
	case errors.Is(err, taskengine.ErrPolicyRevokeCleanupUnavailable):
		return &restmw.HTTPError{Status: http.StatusInternalServerError, Code: "POLICIES_REVOKED_CLEANUP_UNAVAILABLE",
			Title:  "Permission revoked; on-chain cleanup unavailable",
			Detail: "The revoke was applied in Ava. The on-chain permission may still be active, and the gateway could not prepare its cleanup transaction. Check this policy's status or contact support.", Cause: err}
	case errors.As(err, &validation):
		return badRequest("POLICIES_REJECTED", "Policy request rejected", validation.Error())
	default:
		return &restmw.HTTPError{Status: http.StatusServiceUnavailable, Code: "POLICIES_UNAVAILABLE",
			Title: "Policy service is unavailable", Detail: "The gateway could not complete this request. Check the service status or contact support.", Cause: err}
	}
}

func budgetInputFromAPI(raw *generated.WalletBudgetInput) (*taskengine.WalletBudgetInput, error) {
	if raw == nil {
		return nil, nil
	}
	out := &taskengine.WalletBudgetInput{ValidUntil: raw.ValidUntil}
	if raw.StartNewTotals != nil {
		out.StartNewTotals = *raw.StartNewTotals
	}
	if raw.Native != nil {
		out.Native = &model.NativeSpendCap{Amount: raw.Native.Amount}
	}
	if raw.Erc20 != nil {
		for _, cap := range *raw.Erc20 {
			if !common.IsHexAddress(string(cap.Token)) {
				return nil, &taskengine.BudgetPolicyError{Code: taskengine.BudgetInvalidInputCode, Detail: "invalid budget token address"}
			}
			token := common.HexToAddress(string(cap.Token))
			out.ERC20 = append(out.ERC20, model.ERC20SpendCap{Token: &token, Amount: cap.Amount})
		}
	}
	if raw.RemoveActions != nil {
		for _, action := range *raw.RemoveActions {
			if !common.IsHexAddress(string(action.Target)) {
				return nil, &taskengine.BudgetPolicyError{Code: taskengine.BudgetInvalidInputCode, Detail: "invalid removal target address"}
			}
			target := common.HexToAddress(string(action.Target))
			selectors := make([]string, len(action.Selectors))
			for i, selector := range action.Selectors {
				selectors[i] = string(selector)
			}
			out.RemoveActions = append(out.RemoveActions, model.AllowedAction{Target: &target, Selectors: selectors})
		}
	}
	return out, nil
}

const nativeRecipientNotAcknowledgedTitle = "Delegated native recipient not acknowledged"

// nativeRecipientRefusalHTTP is a 400 that names the refused recipient, so a
// client can tell this Skill's recipient from another enabled task's without
// reading the detail. Delegate is what the designation names now;
// AcknowledgedDelegate is set only when that changed.
func nativeRecipientRefusalHTTP(e *taskengine.NativeRecipientRefusal) *restmw.HTTPError {
	title := "Native recipient is not an EOA"
	switch e.Code {
	case taskengine.SessionPolicyRecipientNotAcknowledgedCode:
		title = nativeRecipientNotAcknowledgedTitle
	case taskengine.SessionPolicyRecipientDelegateChangedCode:
		title = "Acknowledged delegate changed"
	}
	out := &restmw.HTTPError{
		Status:    http.StatusBadRequest,
		Code:      e.Code,
		Title:     title,
		Detail:    e.Error(),
		Recipient: e.Recipient.Hex(),
	}
	if e.Delegate != nil {
		out.Delegate = e.Delegate.Hex()
	}
	if e.AcknowledgedDelegate != nil {
		out.AcknowledgedDelegate = e.AcknowledgedDelegate.Hex()
	}
	return out
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func derefStrings(s *[]string) []string {
	if s == nil {
		return nil
	}
	return *s
}

func additionFromAPI(add generated.SessionPolicyAddition) (taskengine.PolicyAddition, error) {
	validUntil := int64(0)
	if add.ValidUntil != nil {
		validUntil = *add.ValidUntil
	}
	perms, err := permissionsFromAPI(add.AllowedActions, nil, add.Erc20SpendCaps, add.NativeRecipients, add.NativeSpendCap, add.AllowContractRecipient, add.DelegatedNativeRecipients, validUntil)
	if err != nil {
		return taskengine.PolicyAddition{}, err
	}
	gasWei := ""
	if add.NativeGasWei != nil {
		gasWei = *add.NativeGasWei
	}
	return taskengine.PolicyAddition{
		AllowedActions:            perms.AllowedActions,
		SpendCaps:                 perms.SpendCaps,
		NativeRecipients:          perms.NativeRecipients,
		DelegatedNativeRecipients: perms.DelegatedNativeRecipients,
		NativeSpendCap:            perms.NativeSpendCap,
		AllowContractRecipient:    perms.AllowContractRecipient,
		NativeGasWei:              gasWei,
		ValidUntilMs:              perms.ValidUntilMs,
	}, nil
}

func applySkillPrepare(out *generated.PreparedPolicy, prepared *taskengine.PreparedSessionGrant) {
	if out == nil || prepared == nil || prepared.SkillChanges == nil {
		return
	}
	if echo := prepared.EchoPermissions; echo != nil {
		actions, cap, caps, recs, native, allow, delegated := permissionsFieldsToAPI(*echo)
		out.AllowedActions = actions
		out.Erc20SpendCap = cap
		out.Erc20SpendCaps = caps
		out.NativeRecipients = recs
		out.NativeSpendCap = native
		out.AllowContractRecipient = allow
		out.DelegatedNativeRecipients = delegated
	}
	base := prepared.SkillChanges.BasePolicyID
	out.BasePolicyId = &base
	out.Changes = policyChangesToAPI(prepared.SkillChanges)
}

func permissionsFieldsToAPI(perms taskengine.SessionPermissions) (
	*[]generated.AllowedAction,
	*generated.Erc20SpendCap,
	*[]generated.Erc20SpendCap,
	*[]generated.EthereumAddress,
	*generated.NativeSpendCap,
	*bool,
	*[]generated.DelegatedNativeRecipient,
) {
	var actions *[]generated.AllowedAction
	if converted := allowedActionsToAPI(perms.AllowedActions); len(converted) > 0 {
		actions = &converted
	}
	var cap *generated.Erc20SpendCap
	if perms.SpendCap != nil && perms.SpendCap.Token != nil {
		cap = &generated.Erc20SpendCap{
			Token:  generated.EthereumAddress(perms.SpendCap.Token.Hex()),
			Amount: perms.SpendCap.Amount,
		}
	}
	var caps *[]generated.Erc20SpendCap
	if len(perms.SpendCaps) > 0 {
		list := make([]generated.Erc20SpendCap, 0, len(perms.SpendCaps))
		for _, item := range perms.SpendCaps {
			if item.Token == nil {
				continue
			}
			list = append(list, generated.Erc20SpendCap{
				Token:  generated.EthereumAddress(item.Token.Hex()),
				Amount: item.Amount,
			})
		}
		if len(list) > 0 {
			caps = &list
		}
	}
	var recs *[]generated.EthereumAddress
	if len(perms.NativeRecipients) > 0 {
		list := make([]generated.EthereumAddress, 0, len(perms.NativeRecipients))
		for _, rec := range perms.NativeRecipients {
			if rec == nil {
				continue
			}
			list = append(list, generated.EthereumAddress(rec.Hex()))
		}
		if len(list) > 0 {
			recs = &list
		}
	}
	var native *generated.NativeSpendCap
	if perms.NativeSpendCap != nil {
		native = &generated.NativeSpendCap{Amount: perms.NativeSpendCap.Amount}
	}
	var allow *bool
	if perms.AllowContractRecipient {
		v := true
		allow = &v
	}
	var delegated *[]generated.DelegatedNativeRecipient
	if acks := delegatedNativeRecipientsToAPI(perms.DelegatedNativeRecipients); len(acks) > 0 {
		delegated = &acks
	}
	return actions, cap, caps, recs, native, allow, delegated
}

func delegatedNativeRecipientsToAPI(acks []model.DelegatedNativeRecipient) []generated.DelegatedNativeRecipient {
	out := make([]generated.DelegatedNativeRecipient, 0, len(acks))
	for _, ack := range acks {
		if ack.Recipient == nil || ack.Delegate == nil {
			continue
		}
		out = append(out, generated.DelegatedNativeRecipient{
			Recipient: generated.EthereumAddress(ack.Recipient.Hex()),
			Delegate:  generated.EthereumAddress(ack.Delegate.Hex()),
		})
	}
	return out
}

func allowedActionsToAPI(actions []model.AllowedAction) []generated.AllowedAction {
	out := make([]generated.AllowedAction, 0, len(actions))
	for _, action := range actions {
		if action.Target == nil {
			continue
		}
		out = append(out, generated.AllowedAction{
			Target:    generated.EthereumAddress(action.Target.Hex()),
			Selectors: action.Selectors,
		})
	}
	return out
}

func policyChangesToAPI(ch *taskengine.PolicyChanges) *generated.SessionPolicyChanges {
	if ch == nil {
		return nil
	}
	base := ch.BasePolicyID
	summary := ch.Summary
	if summary == nil {
		summary = []string{}
	}
	out := &generated.SessionPolicyChanges{
		Summary:      summary,
		BasePolicyId: &base,
	}
	if ch.NativeGasWei != "" {
		gas := ch.NativeGasWei
		out.NativeGasWei = &gas
	}
	if actions := allowedActionsToAPI(ch.KeptActions); len(actions) > 0 {
		out.KeptActions = &actions
	}
	if actions := allowedActionsToAPI(ch.AddedActions); len(actions) > 0 {
		out.AddedActions = &actions
	}
	if actions := allowedActionsToAPI(ch.RemovedActions); len(actions) > 0 {
		out.RemovedActions = &actions
	}
	if len(ch.CapChanges) > 0 {
		caps := make([]generated.SessionPolicyCapChange, 0, len(ch.CapChanges))
		for _, cap := range ch.CapChanges {
			item := generated.SessionPolicyCapChange{
				Token:  generated.EthereumAddress(cap.Token.Hex()),
				Amount: cap.Amount,
			}
			if cap.PreviousAmount != "" {
				prev := cap.PreviousAmount
				item.PreviousAmount = &prev
			}
			if cap.Removed {
				removed := true
				item.Removed = &removed
			}
			caps = append(caps, item)
		}
		out.CapChanges = &caps
	}
	if len(ch.ExpiryChanges) > 0 {
		expiries := make([]generated.SessionPolicyExpiryChange, 0, len(ch.ExpiryChanges))
		for _, expiry := range ch.ExpiryChanges {
			item := generated.SessionPolicyExpiryChange{
				Name:       expiry.Name,
				ValidUntil: expiry.ValidUntilMs,
			}
			if expiry.TaskID != "" {
				id := expiry.TaskID
				item.TaskId = &id
			}
			if expiry.PreviousValidUntil > 0 {
				prev := expiry.PreviousValidUntil
				item.PreviousValidUntil = &prev
			}
			expiries = append(expiries, item)
		}
		out.ExpiryChanges = &expiries
	}
	return out
}

func policyConflictHTTP(e *taskengine.PolicyConflictError) *restmw.HTTPError {
	if e == nil {
		return nil
	}
	title := "Grant does not cover this workflow"
	switch e.Code {
	case taskengine.SessionPolicyBaseChangedCode:
		title = "Grant changed since prepare"
	case taskengine.SessionPolicyTargetUnresolvedCode:
		title = "A running automation has a target the grant cannot read"
	case taskengine.SessionPolicyNativeUnsizedCode:
		title = "A running automation has an ETH amount that cannot be sized"
	case taskengine.SessionPolicyExpiredCode:
		title = "Grant has expired"
	case taskengine.SessionPolicySignerRetiredCode:
		title = "Grant was made for a retired session signer"
	}
	return &restmw.HTTPError{
		Status:          http.StatusConflict,
		Code:            e.Code,
		Title:           title,
		Detail:          e.Detail,
		PolicyID:        e.PolicyID,
		AffectedTaskIDs: append([]string(nil), e.AffectedTaskIDs...),
		MissingActions:  problemActions(e.Missing),
		Required:        problemNeed(e.Required),
	}
}

// policyConflictFrom maps a coverage or base-changed failure. A missing
// runner is a wrapped sentinel rather than a PolicyConflictError, and still
// has to be a 409 — notFoundOrError would otherwise turn it into a 404.
func policyConflictFrom(err error) error {
	if err == nil {
		return nil
	}
	var conflict *taskengine.PolicyConflictError
	if errors.As(err, &conflict) {
		return policyConflictHTTP(conflict)
	}
	if errors.Is(err, taskengine.ErrSessionPolicyNotCovering) || errors.Is(err, taskengine.ErrSessionPolicyBaseChanged) {
		code := taskengine.SessionPolicyNotCoveringCode
		title := "Grant does not cover this workflow"
		if errors.Is(err, taskengine.ErrSessionPolicyBaseChanged) {
			code = taskengine.SessionPolicyBaseChangedCode
			title = "Grant changed since prepare"
		}
		return &restmw.HTTPError{
			Status: http.StatusConflict,
			Code:   code,
			Title:  title,
			Detail: err.Error(),
		}
	}
	return nil
}

func problemActions(actions []model.AllowedAction) []restmw.ProblemAction {
	if len(actions) == 0 {
		return nil
	}
	out := make([]restmw.ProblemAction, 0, len(actions))
	for _, action := range actions {
		if action.Target == nil {
			continue
		}
		out = append(out, restmw.ProblemAction{
			Target:    action.Target.Hex(),
			Selectors: action.Selectors,
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func problemNeed(need *taskengine.WorkflowNeed) *restmw.ProblemNeed {
	if need == nil {
		return nil
	}
	out := &restmw.ProblemNeed{AllowedActions: problemActions(need.Actions)}
	if len(need.Caps) > 0 {
		caps := make([]restmw.ProblemCap, 0, len(need.Caps))
		for _, cap := range need.Caps {
			if cap.Token == nil {
				continue
			}
			caps = append(caps, restmw.ProblemCap{Token: cap.Token.Hex(), Amount: cap.Amount})
		}
		out.Erc20SpendCaps = caps
	}
	if len(need.NativeRecipients) > 0 {
		recs := make([]string, 0, len(need.NativeRecipients))
		for _, rec := range need.NativeRecipients {
			if rec == nil {
				continue
			}
			recs = append(recs, rec.Hex())
		}
		out.NativeRecipients = recs
	}
	if need.NativeSpendCap != nil {
		out.NativeSpendCap = &restmw.ProblemNativeCap{Amount: need.NativeSpendCap.Amount}
	}
	if need.NativeGasWei != nil && need.NativeGasWei.Sign() > 0 {
		out.NativeGasWei = need.NativeGasWei.String()
	}
	until := need.ValidUntilMs
	out.ValidUntil = &until
	return out
}

func sessionAuthorizationToAPI(auth *taskengine.SessionAuthorization) generated.SessionAuthorization {
	out := generated.SessionAuthorization{Status: generated.SessionAuthorizationStatus(auth.Status)}
	if auth.Detail != "" {
		detail := auth.Detail
		out.Detail = &detail
	}
	if auth.PolicyID != "" {
		id := auth.PolicyID
		out.PolicyId = &id
	}
	if actions := allowedActionsToAPI(auth.Missing); len(actions) > 0 {
		out.MissingActions = &actions
	}
	if len(auth.MissingTokens) > 0 {
		tokens := make([]generated.EthereumAddress, 0, len(auth.MissingTokens))
		for _, token := range auth.MissingTokens {
			tokens = append(tokens, generated.EthereumAddress(token.Hex()))
		}
		out.MissingTokens = &tokens
	}
	if auth.NeedsUntil > 0 {
		out.NeedsUntil = &auth.NeedsUntil
	}
	if need := sessionNeedToAPI(auth.Required); need != nil {
		out.Required = need
	}
	if perRun := sessionNeedToAPI(auth.PerRun); perRun != nil {
		// Like required, nativeGasWei is the part of nativeSpendCap that is
		// one run's self-funded gas.
		out.PerRun = perRun
	}
	if len(auth.PerRunUnsizedTokens) > 0 {
		tokens := make([]generated.EthereumAddress, 0, len(auth.PerRunUnsizedTokens))
		for _, token := range auth.PerRunUnsizedTokens {
			tokens = append(tokens, generated.EthereumAddress(token.Hex()))
		}
		out.PerRunUnsizedTokens = &tokens
	}
	if auth.PerRunNativeUnsized {
		unsized := true
		out.PerRunNativeUnsized = &unsized
	}
	return out
}

func sessionNeedToAPI(need *taskengine.WorkflowNeed) *generated.SessionPolicyNeed {
	if need == nil {
		return nil
	}
	out := &generated.SessionPolicyNeed{}
	if actions := allowedActionsToAPI(need.Actions); len(actions) > 0 {
		out.AllowedActions = &actions
	}
	if len(need.Caps) > 0 {
		caps := make([]generated.Erc20SpendCap, 0, len(need.Caps))
		for _, cap := range need.Caps {
			if cap.Token == nil {
				continue
			}
			caps = append(caps, generated.Erc20SpendCap{
				Token:  generated.EthereumAddress(cap.Token.Hex()),
				Amount: cap.Amount,
			})
		}
		if len(caps) > 0 {
			out.Erc20SpendCaps = &caps
		}
	}
	if len(need.NativeRecipients) > 0 {
		recs := make([]generated.EthereumAddress, 0, len(need.NativeRecipients))
		for _, rec := range need.NativeRecipients {
			if rec == nil {
				continue
			}
			recs = append(recs, generated.EthereumAddress(rec.Hex()))
		}
		if len(recs) > 0 {
			out.NativeRecipients = &recs
		}
	}
	if need.NativeSpendCap != nil {
		out.NativeSpendCap = &generated.NativeSpendCap{Amount: need.NativeSpendCap.Amount}
	}
	if need.NativeGasWei != nil && need.NativeGasWei.Sign() > 0 {
		gas := need.NativeGasWei.String()
		out.NativeGasWei = &gas
	}
	until := need.ValidUntilMs
	out.ValidUntil = &until
	return out
}

func nowMs() int64 { return time.Now().UnixMilli() }

func bigChainID(chainID int64) *big.Int { return big.NewInt(chainID) }
