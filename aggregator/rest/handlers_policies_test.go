package rest

import (
	"bytes"
	"crypto/ecdsa"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	sdklogging "github.com/Layr-Labs/eigensdk-go/logging"
	"github.com/ethereum/go-ethereum/common"
	ethmath "github.com/ethereum/go-ethereum/common/math"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/signer/core/apitypes"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"github.com/AvaProtocol/EigenLayer-AVS/aggregator/rest/generated"
	restmw "github.com/AvaProtocol/EigenLayer-AVS/aggregator/rest/middleware"
	"github.com/AvaProtocol/EigenLayer-AVS/core/config"
	"github.com/AvaProtocol/EigenLayer-AVS/core/taskengine"
	"github.com/AvaProtocol/EigenLayer-AVS/core/testutil"
	"github.com/AvaProtocol/EigenLayer-AVS/model"
	"github.com/AvaProtocol/EigenLayer-AVS/storage"
)

// The /policies surface end to end at the HTTP layer: the guard, the
// prepare → sign → submit round trip (including proof that the returned
// typed data hashes to the returned digest — what the wallet signs is what
// submit verifies), and the secret-grade handling of grant material.

const (
	// The gateway's own chain: the JWT audience these tests authenticate with.
	policyTestChain = int64(11155111)
	// A second served chain, so "the body's chainId decides" is a property
	// with somewhere to point. A grant on a chain the gateway does not serve
	// is refused outright (ErrSessionChainNotServed), so the cross-chain case
	// only exists on a rig that serves more than one.
	policyGrantChain = int64(84532)
)

type policyTestRig struct {
	db       storage.Storage
	server   *Server
	ownerKey *ecdsa.PrivateKey
	owner    common.Address
	wallet   common.Address
}

func newPolicyRig(t *testing.T) *policyTestRig {
	t.Helper()
	db := testutil.TestMustDB()
	t.Cleanup(func() { storage.Destroy(db.(*storage.BadgerStorage)) })

	cfg := testutil.GetAggregatorConfig()
	sessionSignerKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	cfg.SessionSignerPrivateKey = sessionSignerKey
	cfg.SmartWallet.ChainID = policyTestChain
	// Gateway mode with two chains: policyTestChain is the default, and
	// policyGrantChain is reachable only by naming it in a request body.
	grantChainWallet := *cfg.SmartWallet
	grantChainWallet.ChainID = policyGrantChain
	cfg.IsGateway = true
	cfg.Chains = []*config.ChainConfig{
		{ChainID: policyTestChain, Name: "sepolia", SmartWallet: cfg.SmartWallet},
		{ChainID: policyGrantChain, Name: "base-sepolia", SmartWallet: &grantChainWallet},
	}
	engine := taskengine.New(db, cfg, nil, testutil.GetLogger())

	logger, err := sdklogging.NewZapLogger(sdklogging.Development)
	require.NoError(t, err)

	ownerKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	owner := crypto.PubkeyToAddress(ownerKey.PublicKey)
	wallet := common.HexToAddress("0x00000000000000000000000000000000000000b2")
	factory := common.HexToAddress("0x00000000000017c61b5bEe81050EC8eFc9c6fecd")
	require.NoError(t, storeWalletFixture(db, policyTestChain, owner, &model.SmartWallet{
		Owner: &owner, Address: &wallet, Factory: &factory, Salt: big.NewInt(0),
	}))

	return &policyTestRig{
		db:       db,
		server:   &Server{engine: engine, logger: logger, config: cfg},
		ownerKey: ownerKey,
		owner:    owner,
		wallet:   wallet,
	}
}

// call builds an authed request whose JWT audience is the gateway's own
// chain, runs the handler, and returns the recorder.
func (r *policyTestRig) call(t *testing.T, body any, handler func(echo.Context) error, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	return r.callAs(t, policyTestChain, body, handler, headers)
}

// callAs is call with an explicit JWT audience, for the cross-chain cases
// where the token's aud and the chain the request names are not the same.
func (r *policyTestRig) callAs(t *testing.T, audChainID int64, body any, handler func(echo.Context) error, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		require.NoError(t, json.NewEncoder(&buf).Encode(body))
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/wallets/x/policies", &buf)
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	ctx := echo.New().NewContext(req, rec)
	ctx.Set("auth.user", &restmw.AuthenticatedUser{Subject: r.owner.Hex(), ChainID: audChainID})

	if err := handler(ctx); err != nil {
		// Match production behavior enough to assert on: structured errors
		// carry their own status.
		var httpErr *restmw.HTTPError
		if ok := asHTTPError(err, &httpErr); ok {
			rec.Code = httpErr.Status
			rec.Body.Reset()
			raw, _ := json.Marshal(httpErr)
			rec.Body.Write(raw)
		} else {
			t.Fatalf("handler returned an unstructured error: %v", err)
		}
	}
	return rec
}

func asHTTPError(err error, target **restmw.HTTPError) bool {
	for e := err; e != nil; {
		if he, ok := e.(*restmw.HTTPError); ok {
			*target = he
			return true
		}
		u, ok := e.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		e = u.Unwrap()
	}
	return false
}

func prepareBody(chainID int64) generated.PreparePolicyRequest {
	token := "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238"
	router := "0x3bFA4769FB09eefC5a80d6E87c3B9C650f7Ae48E"
	actions := []generated.AllowedAction{
		{Target: generated.EthereumAddress(router), Selectors: []string{"0x04e45aaf"}},
		{Target: generated.EthereumAddress(token), Selectors: []string{"0x095ea7b3"}},
	}
	cap := generated.Erc20SpendCap{Token: generated.EthereumAddress(token), Amount: "500000000"}
	return generated.PreparePolicyRequest{
		ChainId:          generated.ChainId(chainID),
		AgentLabel:       "TradingBot",
		AllowedActions:   &actions,
		Erc20SpendCap:    &cap,
		ExpiresInSeconds: int64((30 * 24 * time.Hour).Seconds()),
	}
}

func TestPoliciesRefusePartnerAssertionsEverywhere(t *testing.T) {
	rig := newPolicyRig(t)
	address := generated.EthereumAddress(rig.wallet.Hex())
	assertion := map[string]string{partnerAssertionHeader: "any-value"}

	handlers := map[string]func(echo.Context) error{
		"prepare": func(c echo.Context) error { return rig.server.PrepareWalletPolicy(c, address) },
		"submit":  func(c echo.Context) error { return rig.server.SubmitWalletPolicy(c, address) },
		"list": func(c echo.Context) error {
			return rig.server.ListWalletPolicies(c, address, generated.ListWalletPoliciesParams{})
		},
		"get": func(c echo.Context) error {
			return rig.server.GetWalletPolicy(c, address, "01JG2FE5MDVKBPHEG0PEYSDKAC", generated.GetWalletPolicyParams{})
		},
		"revoke": func(c echo.Context) error {
			return rig.server.RevokeWalletPolicy(c, address, "01JG2FE5MDVKBPHEG0PEYSDKAC", generated.RevokeWalletPolicyParams{})
		},
	}
	for name, h := range handlers {
		rec := rig.call(t, nil, h, assertion)
		require.Equal(t, http.StatusForbidden, rec.Code, "%s must refuse partner assertions", name)
		require.Contains(t, rec.Body.String(), "PARTNER_DELEGATION_UNSUPPORTED", "%s refusal must be explicit", name)
	}
}

// R4b: prepare routes on the request body's chainId, not the JWT's audience.
// This is the Studio exit case — a grant on one chain held by a token minted
// for another — so the body names a chain that is neither the token's aud nor
// the gateway's own chain. Pinning it to either source fails the assertion.
func TestPoliciesPrepareUsesBodyChainIdNotJwtAud(t *testing.T) {
	rig := newPolicyRig(t)
	address := generated.EthereumAddress(rig.wallet.Hex())
	// Served by the rig, and deliberately not policyTestChain — which is both
	// the aud below and the gateway default.
	const grantChain = policyGrantChain
	require.NotEqual(t, int64(policyTestChain), int64(grantChain), "the grant chain must differ from the default")

	rec := rig.callAs(t, policyTestChain, prepareBody(grantChain), func(c echo.Context) error {
		return rig.server.PrepareWalletPolicy(c, address)
	}, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var prepared generated.PreparedPolicy
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &prepared))
	require.EqualValues(t, grantChain, prepared.ChainId,
		"grant must install on the body's chainId, not the JWT aud and not the gateway default (both %d)", policyTestChain)
}

// The unserved chain surfaces at the HTTP layer under its own code, so a
// client can tell "re-prepare on a chain we serve" from a malformed grant.
func TestPoliciesPrepareRefusesUnservedChain(t *testing.T) {
	rig := newPolicyRig(t)
	address := generated.EthereumAddress(rig.wallet.Hex())
	const unservedChain = int64(8453)

	rec := rig.call(t, prepareBody(unservedChain), func(c echo.Context) error {
		return rig.server.PrepareWalletPolicy(c, address)
	}, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), "POLICIES_CHAIN_NOT_SERVED")
}

func TestPoliciesPrepareSignSubmitOverHTTP(t *testing.T) {
	rig := newPolicyRig(t)
	address := generated.EthereumAddress(rig.wallet.Hex())

	// Prepare.
	rec := rig.call(t, prepareBody(policyTestChain), func(c echo.Context) error {
		return rig.server.PrepareWalletPolicy(c, address)
	}, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var prepared generated.PreparedPolicy
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &prepared))
	require.NotEmpty(t, prepared.PolicyId)
	require.EqualValues(t, 1, prepared.EntityId)

	// The returned typed data must hash to the returned digest — what the
	// owner's wallet displays and signs is exactly what submit verifies.
	rawTyped, err := json.Marshal(prepared.TypedData)
	require.NoError(t, err)
	var typed apitypes.TypedData
	require.NoError(t, json.Unmarshal(rawTyped, &typed))
	walletDigest, _, err := apitypes.TypedDataAndHash(typed)
	require.NoError(t, err)
	require.Equal(t, prepared.Digest, fmt.Sprintf("0x%x", walletDigest),
		"typed data and digest disagree; the wallet would sign something submit rejects")

	// Sign as the owner's wallet would.
	sig, err := crypto.Sign(walletDigest, rig.ownerKey)
	require.NoError(t, err)
	sig[64] += 27

	// Submit the echo.
	body := prepareBody(policyTestChain)
	submit := generated.SubmitPolicyRequest{
		ChainId:        body.ChainId,
		PolicyId:       prepared.PolicyId,
		EntityId:       prepared.EntityId,
		Deadline:       prepared.Deadline,
		ValidUntil:     prepared.ValidUntil,
		AgentLabel:     body.AgentLabel,
		AllowedActions: body.AllowedActions,
		Erc20SpendCap:  body.Erc20SpendCap,
		Signature:      fmt.Sprintf("0x%x", sig),
	}
	t.Run("the owner must sign for the policy chain", func(t *testing.T) {
		otherChain := typed
		otherChain.Domain.ChainId = ethmath.NewHexOrDecimal256(8453)
		digest, _, err := apitypes.TypedDataAndHash(otherChain)
		require.NoError(t, err)
		signature, err := crypto.Sign(digest, rig.ownerKey)
		require.NoError(t, err)
		signature[64] += 27
		wrongDomain := submit
		wrongDomain.Signature = fmt.Sprintf("0x%x", signature)
		refused := rig.call(t, wrongDomain, func(c echo.Context) error {
			return rig.server.SubmitWalletPolicy(c, address)
		}, nil)
		require.Equal(t, http.StatusBadRequest, refused.Code)
		require.Contains(t, refused.Body.String(), "POLICIES_BAD_SIGNATURE")
	})
	rec = rig.call(t, submit, func(c echo.Context) error {
		return rig.server.SubmitWalletPolicy(c, address)
	}, nil)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	var policy generated.SessionPolicy
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &policy))
	require.Equal(t, "pending", string(policy.Status))
	require.Equal(t, "500000000", policy.Erc20SpendCap.Amount)

	// Grant material is secret-grade: neither the submit response nor the
	// list may carry calldata, the carrier nonce, or the owner's signature.
	for _, marker := range []string{"install_call", "owner_signature", "carrier_nonce", "installCall", "ownerSignature"} {
		require.NotContains(t, rec.Body.String(), marker, "grant material leaked")
	}

	rec = rig.call(t, nil, func(c echo.Context) error {
		return rig.server.ListWalletPolicies(c, address, generated.ListWalletPoliciesParams{})
	}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), string(prepared.PolicyId))
	require.NotContains(t, rec.Body.String(), "ownerSignature")

	// Revoke: pending is retained as revoked (InstallCall survives for a late
	// install mark / cleanup); no on-chain entity is known yet.
	rec = rig.call(t, nil, func(c echo.Context) error {
		return rig.server.RevokeWalletPolicy(c, address, prepared.PolicyId, generated.RevokeWalletPolicyParams{})
	}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var revoked generated.RevokePolicyResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &revoked))
	require.Equal(t, "revoked", string(revoked.Status))
	require.False(t, revoked.OnChainCleanupRequired)
	require.Nil(t, revoked.OnChainCleanup)
}

func TestPoliciesSubmitRejectsTamperedCapOverHTTP(t *testing.T) {
	rig := newPolicyRig(t)
	address := generated.EthereumAddress(rig.wallet.Hex())

	rec := rig.call(t, prepareBody(policyTestChain), func(c echo.Context) error {
		return rig.server.PrepareWalletPolicy(c, address)
	}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var prepared generated.PreparedPolicy
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &prepared))

	sig, err := crypto.Sign(common.HexToHash(prepared.Digest).Bytes(), rig.ownerKey)
	require.NoError(t, err)
	sig[64] += 27

	body := prepareBody(policyTestChain)
	body.Erc20SpendCap.Amount = "999999999999" // not what the owner signed
	submit := generated.SubmitPolicyRequest{
		ChainId: body.ChainId, PolicyId: prepared.PolicyId, EntityId: prepared.EntityId,
		Deadline: prepared.Deadline, ValidUntil: prepared.ValidUntil,
		AgentLabel: body.AgentLabel, AllowedActions: body.AllowedActions,
		Erc20SpendCap: body.Erc20SpendCap, Signature: fmt.Sprintf("0x%x", sig),
	}
	rec = rig.call(t, submit, func(c echo.Context) error {
		return rig.server.SubmitWalletPolicy(c, address)
	}, nil)
	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.True(t, strings.Contains(rec.Body.String(), "POLICIES_BAD_SIGNATURE"),
		"a tampered echo must surface as a signature mismatch, got: %s", rec.Body.String())
}

// go-ethereum's TypedDataDomain has no `omitempty`, so a naive marshal emits
// name, version and salt as empty strings. EIP-712 verifiers read the domain
// through its TYPE, so the digest is unaffected and this looks harmless — but
// ethers v6 validates the object and rejects `salt: ""` outright with
// "invalid BytesLike value", which fails the grant before it is ever signed.
// Found by running the SDK's grant flow against a live gateway.
func TestTypedDataDomainCarriesOnlyDeclaredFields(t *testing.T) {
	rig := newPolicyRig(t)
	rec := rig.call(t, prepareBody(policyTestChain), func(c echo.Context) error {
		return rig.server.PrepareWalletPolicy(c, generated.EthereumAddress(rig.wallet.Hex()))
	}, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	var prepared generated.PreparedPolicy
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &prepared))
	domain, ok := prepared.TypedData["domain"].(map[string]interface{})
	require.True(t, ok, "domain should be an object")

	for _, undeclared := range []string{"name", "version", "salt"} {
		require.NotContains(t, domain, undeclared,
			"domain carries %q, which EIP712Domain does not declare; strict clients reject it", undeclared)
	}
	for _, declared := range []string{"chainId", "verifyingContract"} {
		require.Contains(t, domain, declared)
	}
}

func TestUnverifiedEntityMapsToRetryableServiceUnavailable(t *testing.T) {
	err := mapPolicyError(fmt.Errorf("%w: occupancy read timed out", taskengine.ErrSessionEntityUnverified))
	problem, ok := err.(*restmw.HTTPError)
	require.True(t, ok)
	require.Equal(t, http.StatusServiceUnavailable, problem.Status)
	require.Equal(t, taskengine.SessionPolicyEntityUnverifiedCode, problem.Code)
	require.Contains(t, problem.Detail, "same signature")
}

func TestUnresolvedTargetMapsToConflict(t *testing.T) {
	conflict := mapPolicyError(&taskengine.PolicyConflictError{
		Sentinel:        taskengine.ErrSessionPolicyNotCovering,
		Code:            taskengine.SessionPolicyTargetUnresolvedCode,
		Detail:          "Split Incoming Payments moves funds to a target the grant cannot resolve",
		AffectedTaskIDs: []string{"split", "batch"},
	})
	httpErr, ok := conflict.(*restmw.HTTPError)
	require.True(t, ok)
	require.Equal(t, http.StatusConflict, httpErr.Status)
	require.Equal(t, taskengine.SessionPolicyTargetUnresolvedCode, httpErr.Code)
	require.Equal(t, "A running automation has a target the grant cannot read", httpErr.Title)
	require.Equal(t, []string{"split", "batch"}, httpErr.AffectedTaskIDs)

	unsized := mapPolicyError(fmt.Errorf("%w: task pay", taskengine.ErrSessionPolicyUnsized))
	bad, ok := unsized.(*restmw.HTTPError)
	require.True(t, ok)
	require.Equal(t, http.StatusBadRequest, bad.Status)
	require.Equal(t, "POLICIES_BAD_PERMISSIONS", bad.Code)

	// A native cap that cannot be sized is its own 409, not the catch-all
	// POLICIES_REJECTED and not the "set a spend cap" failure.
	nativeUnsized := mapPolicyError(&taskengine.PolicyConflictError{
		Sentinel:        taskengine.ErrSessionNativeCapUnsized,
		Code:            taskengine.SessionPolicyNativeUnsizedCode,
		Detail:          "task eth (Send ETH): a native cap cannot be added while its payable value cannot be sized",
		PolicyID:        "01ETH",
		AffectedTaskIDs: []string{"eth"},
	})
	nativeBad, ok := nativeUnsized.(*restmw.HTTPError)
	require.True(t, ok)
	require.Equal(t, http.StatusConflict, nativeBad.Status)
	require.Equal(t, taskengine.SessionPolicyNativeUnsizedCode, nativeBad.Code)
	require.Equal(t, "A running automation has an ETH amount that cannot be sized", nativeBad.Title)
	require.Equal(t, []string{"eth"}, nativeBad.AffectedTaskIDs)
	require.Equal(t, "01ETH", nativeBad.PolicyID)
	require.NotContains(t, nativeBad.Detail, "POLICIES_BAD_PERMISSIONS")
	require.NotContains(t, nativeBad.Detail, "POLICIES_REJECTED")

	tooMany := mapPolicyError(fmt.Errorf("%s: at most 5 native recipients", taskengine.SessionPolicyTooManyNativeRecipientsCode))
	tooManyHTTP, ok := tooMany.(*restmw.HTTPError)
	require.True(t, ok)
	require.Equal(t, http.StatusBadRequest, tooManyHTTP.Status)
	require.Equal(t, taskengine.SessionPolicyTooManyNativeRecipientsCode, tooManyHTTP.Code)

	notEOA := mapPolicyError(fmt.Errorf("%s: native recipient is a 7702-delegated EOA; set allowContractRecipient", taskengine.SessionPolicyRecipientNotEOACode))
	notEOAHTTP, ok := notEOA.(*restmw.HTTPError)
	require.True(t, ok)
	require.Equal(t, http.StatusBadRequest, notEOAHTTP.Status)
	require.Equal(t, taskengine.SessionPolicyRecipientNotEOACode, notEOAHTTP.Code)
	require.NotEqual(t, "POLICIES_REJECTED", notEOAHTTP.Code)
}

func TestExpiredGrantDeployCheckMapsToConflict(t *testing.T) {
	mapped := policyConflictFrom(&taskengine.PolicyConflictError{
		Sentinel:        taskengine.ErrSessionPolicyNotCovering,
		Code:            taskengine.SessionPolicyExpiredCode,
		Detail:          "the runner's grant expired at 2026-10-01T12:00:00Z; grant again before this workflow can run",
		PolicyID:        "01EXPIRED",
		AffectedTaskIDs: []string{"pay"},
	})
	httpErr, ok := mapped.(*restmw.HTTPError)
	require.True(t, ok)
	require.Equal(t, http.StatusConflict, httpErr.Status)
	require.Equal(t, taskengine.SessionPolicyExpiredCode, httpErr.Code)
	require.Equal(t, "Grant has expired", httpErr.Title)
	require.Equal(t, "01EXPIRED", httpErr.PolicyID)
	require.Equal(t, []string{"pay"}, httpErr.AffectedTaskIDs)
}

func TestRetiredSignerDeployCheckMapsToConflict(t *testing.T) {
	mapped := policyConflictFrom(&taskengine.PolicyConflictError{
		Sentinel:        taskengine.ErrSessionPolicyNotCovering,
		Code:            taskengine.SessionPolicySignerRetiredCode,
		Detail:          "the runner's grant was made for a session signer this gateway no longer uses; grant again before this workflow can run",
		PolicyID:        "01RETIRED",
		AffectedTaskIDs: []string{"pay"},
	})
	httpErr, ok := mapped.(*restmw.HTTPError)
	require.True(t, ok)
	require.Equal(t, http.StatusConflict, httpErr.Status)
	require.Equal(t, "SESSION_POLICY_SIGNER_RETIRED", httpErr.Code, "the wire code is a stable contract")
	require.Equal(t, "Grant was made for a retired session signer", httpErr.Title)
	require.Equal(t, "01RETIRED", httpErr.PolicyID)
	require.Equal(t, []string{"pay"}, httpErr.AffectedTaskIDs)
}

// grantOverHTTP runs prepare → sign → submit and returns the decoded response.
func (r *policyTestRig) grantOverHTTP(t *testing.T) generated.SubmitPolicyResponse {
	t.Helper()
	address := generated.EthereumAddress(r.wallet.Hex())

	rec := r.call(t, prepareBody(policyTestChain), func(c echo.Context) error {
		return r.server.PrepareWalletPolicy(c, address)
	}, nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var prepared generated.PreparedPolicy
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &prepared))

	digest := common.FromHex(prepared.Digest)
	sig, err := crypto.Sign(digest, r.ownerKey)
	require.NoError(t, err)
	sig[64] += 27

	body := prepareBody(policyTestChain)
	rec = r.call(t, generated.SubmitPolicyRequest{
		ChainId:        body.ChainId,
		PolicyId:       prepared.PolicyId,
		EntityId:       prepared.EntityId,
		Deadline:       prepared.Deadline,
		ValidUntil:     prepared.ValidUntil,
		AgentLabel:     body.AgentLabel,
		AllowedActions: body.AllowedActions,
		Erc20SpendCap:  body.Erc20SpendCap,
		Signature:      fmt.Sprintf("0x%x", sig),
	}, func(c echo.Context) error {
		return r.server.SubmitWalletPolicy(c, address)
	}, nil)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())

	var submitted generated.SubmitPolicyResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &submitted))
	return submitted
}

// Re-granting over HTTP replaces, and says what it replaced. The client does
// not have to revoke first, and does not have to ask for replacement.
func TestPoliciesSubmitReplacesThePreviousGrantOverHTTP(t *testing.T) {
	rig := newPolicyRig(t)
	address := generated.EthereumAddress(rig.wallet.Hex())

	first := rig.grantOverHTTP(t)
	require.NotNil(t, first.SupersededPolicyIds, "the field is required, so it is present even when empty")
	require.Empty(t, first.SupersededPolicyIds, "a first grant replaces nothing, and says so with an empty array")

	second := rig.grantOverHTTP(t)
	require.Equal(t, []generated.Ulid{first.Id}, second.SupersededPolicyIds)

	// The list shows both records — one usable, one revoked for audit.
	rec := rig.call(t, nil, func(c echo.Context) error {
		return rig.server.ListWalletPolicies(c, address, generated.ListWalletPoliciesParams{})
	}, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	var list generated.SessionPolicyList
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list))
	require.Len(t, list.Items, 2)

	status := map[generated.Ulid]string{}
	for _, item := range list.Items {
		status[item.Id] = string(item.Status)
	}
	require.Equal(t, "revoked", status[first.Id], "the replaced grant is retained, not deleted")
	require.Equal(t, "pending", status[second.Id])

	// Replacement must not leak grant material either.
	for _, marker := range []string{"install_call", "owner_signature", "carrier_nonce", "installCall", "ownerSignature"} {
		require.NotContains(t, rec.Body.String(), marker, "grant material leaked")
	}
}

// SubmitPolicyResponse is `allOf: [SessionPolicy, {supersededPolicyIds}]`, and
// oapi-codegen flattens that into a separate struct that submitPolicyToAPI has
// to fill in by hand. If a field is ever added to SessionPolicy and not copied
// across, the submit response would silently start omitting it.
func TestPermissionsFromAPIRejectsEmptySpendCapsList(t *testing.T) {
	token := generated.EthereumAddress("0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238")
	actions := []generated.AllowedAction{{
		Target: token, Selectors: []string{"0xa9059cbb"},
	}}
	singular := generated.Erc20SpendCap{Token: token, Amount: "1"}
	empty := []generated.Erc20SpendCap{}
	_, err := permissionsFromAPI(&actions, &singular, &empty, nil, nil, nil, nil, time.Now().Add(time.Hour).UnixMilli())
	require.Error(t, err)
	require.Contains(t, err.Error(), "at least one cap")
}

func TestPermissionsFromAPIRejectsEmptyNativeRecipients(t *testing.T) {
	empty := []generated.EthereumAddress{}
	_, err := permissionsFromAPI(nil, nil, nil, &empty, nil, nil, nil, time.Now().Add(time.Hour).UnixMilli())
	require.Error(t, err)
	require.Contains(t, err.Error(), "at least one address")
}

func TestPermissionsFromAPIReadsDelegatedNativeRecipients(t *testing.T) {
	recipient := generated.EthereumAddress("0x804e49e8C4eDb560AE7c48B554f6d2e27Bb81557")
	delegate := generated.EthereumAddress("0x7702cb554e6bfb442cb743a7df23154544a7176c")
	recs := []generated.EthereumAddress{recipient}
	acks := []generated.DelegatedNativeRecipient{{Recipient: recipient, Delegate: delegate}}
	cap := generated.NativeSpendCap{Amount: "1"}
	until := time.Now().Add(time.Hour).UnixMilli()

	perms, err := permissionsFromAPI(nil, nil, nil, &recs, &cap, nil, &acks, until)
	require.NoError(t, err)
	require.Len(t, perms.DelegatedNativeRecipients, 1)
	require.Equal(t, common.HexToAddress(string(delegate)), *perms.DelegatedNativeRecipients[0].Delegate)

	empty := []generated.DelegatedNativeRecipient{}
	_, err = permissionsFromAPI(nil, nil, nil, &recs, &cap, nil, &empty, until)
	require.Error(t, err)
	require.Contains(t, err.Error(), "at least one acknowledgement")
}

func TestMapPolicyErrorSeparatesDelegateChanged(t *testing.T) {
	err := mapPolicyError(fmt.Errorf("%s: native recipient 0xR was acknowledged as delegated to 0xA; it now designates 0xB", taskengine.SessionPolicyRecipientDelegateChangedCode))
	var httpErr *restmw.HTTPError
	require.ErrorAs(t, err, &httpErr)
	require.Equal(t, http.StatusBadRequest, httpErr.Status)
	require.Equal(t, taskengine.SessionPolicyRecipientDelegateChangedCode, httpErr.Code)

	notEOA := mapPolicyError(errors.New(taskengine.SessionPolicyRecipientNotEOACode + ": native recipient is a contract"))
	require.ErrorAs(t, notEOA, &httpErr)
	require.Equal(t, taskengine.SessionPolicyRecipientNotEOACode, httpErr.Code)
}

func TestOpenAPIDelegatedNativeRecipients(t *testing.T) {
	// Every grant schema that carries allowContractRecipient also carries the
	// acknowledgement. Compile fails if a generated field is dropped.
	var (
		prepare  generated.PreparePolicyRequest
		submit   generated.SubmitPolicyRequest
		prepared generated.PreparedPolicy
		policy   generated.SessionPolicy
		addition generated.SessionPolicyAddition
		response generated.SubmitPolicyResponse
	)
	acks := []generated.DelegatedNativeRecipient{{
		Recipient: "0x804e49e8C4eDb560AE7c48B554f6d2e27Bb81557",
		Delegate:  "0x7702cb554e6bfb442cb743a7df23154544a7176c",
	}}
	prepare.DelegatedNativeRecipients = &acks
	submit.DelegatedNativeRecipients = &acks
	prepared.DelegatedNativeRecipients = &acks
	policy.DelegatedNativeRecipients = &acks
	addition.DelegatedNativeRecipients = &acks
	response.DelegatedNativeRecipients = &acks
	require.NotNil(t, prepare.DelegatedNativeRecipients)
	require.NotNil(t, submit.DelegatedNativeRecipients)
	require.NotNil(t, prepared.DelegatedNativeRecipients)
	require.NotNil(t, policy.DelegatedNativeRecipients)
	require.NotNil(t, addition.DelegatedNativeRecipients)
	require.NotNil(t, response.DelegatedNativeRecipients)

	body, err := os.ReadFile("../../api/openapi.yaml")
	require.NoError(t, err)
	text := string(body)
	require.Equal(t, countYAMLKey(text, "allowContractRecipient"), countYAMLKey(text, "delegatedNativeRecipients"))
	require.Equal(t, 5, countYAMLKey(text, "delegatedNativeRecipients"))
	require.Contains(t, text, "SESSION_POLICY_RECIPIENT_DELEGATE_CHANGED")

	start := strings.Index(text, "\n    SessionPolicyNeed:")
	end := strings.Index(text, "\n    SessionPolicyAddition:")
	require.Greater(t, end, start)
	require.NotContains(t, text[start:end], "delegatedNativeRecipients")
}

func countYAMLKey(body, key string) int {
	n := 0
	for _, line := range strings.Split(body, "\n") {
		if strings.TrimSpace(line) == key+":" {
			n++
		}
	}
	return n
}

func TestSubmitPolicyResponseCarriesEverySessionPolicyField(t *testing.T) {
	token := common.HexToAddress("0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238")
	router := common.HexToAddress("0x3bFA4769FB09eefC5a80d6E87c3B9C650f7Ae48E")
	owner := common.HexToAddress("0x804e49e8C4eDb560AE7c48B554f6d2e27Bb81557")
	wallet := common.HexToAddress("0x209eb31c199bEB4c386eF83CF442DE1a00667a1F")
	signer := common.HexToAddress("0x82F2Dd9a552a69f2ceD7Ff2D05c43aB8430158FB")

	// Every optional field populated, so none can pass by being absent in both.
	policy := &model.SessionPolicy{
		ID: "01legacygrantaaaaaaaaaaaaa", Owner: &owner, Runner: &wallet,
		ChainID: policyTestChain, EntityID: 7, SessionSigner: &signer,
		AgentLabel: "TradingBot", Justification: "because",
		AllowedActions: []model.AllowedAction{
			{Target: &router, Selectors: []string{"0x04e45aaf"}},
			{Target: &token, Selectors: []string{"0x095ea7b3"}},
		},
		ERC20SpendCap: &model.ERC20SpendCap{Token: &token, Amount: "500000000", GrantedCap: "500000000"},
		ERC20SpendCaps: []model.ERC20SpendCap{
			{Token: &token, Amount: "500000000", GrantedCap: "500000000"},
		},
		NativeRecipients: []*common.Address{&owner},
		DelegatedNativeRecipients: []model.DelegatedNativeRecipient{{
			Recipient: &owner,
			Delegate:  &signer,
		}},
		NativeSpendCap:         &model.NativeSpendCap{Amount: "10000000000000000", GrantedCap: "10000000000000000"},
		AllowContractRecipient: true,
		ValidUntil:             1785541743000,
		Status:                 model.SessionPolicyPending,
		CreatedAt:              1785441743000,
	}

	server := &Server{}
	asPolicy, err := json.Marshal(server.policyToAPI(policy))
	require.NoError(t, err)
	asSubmit, err := json.Marshal(server.submitPolicyToAPI(policy, []string{"01replacedgrantaaaaaaaaaa"}))
	require.NoError(t, err)

	var policyFields, submitFields map[string]any
	require.NoError(t, json.Unmarshal(asPolicy, &policyFields))
	require.NoError(t, json.Unmarshal(asSubmit, &submitFields))

	require.NotEmpty(t, policyFields)
	for name, want := range policyFields {
		got, ok := submitFields[name]
		require.True(t, ok, "submit response drops SessionPolicy field %q — copy it in submitPolicyToAPI", name)
		require.Equal(t, want, got, "submit response disagrees with the policy on %q", name)
	}
	require.Equal(t, []any{"01replacedgrantaaaaaaaaaa"}, submitFields["supersededPolicyIds"])
}

func TestPolicyChangesMarkADroppedCapRemoved(t *testing.T) {
	token := common.HexToAddress("0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238")
	out := policyChangesToAPI(&taskengine.PolicyChanges{
		Summary: []string{"Cap 0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238: removed (was 60)"},
		CapChanges: []taskengine.CapChange{{
			Token: token, Amount: "0", PreviousAmount: "60", Removed: true,
		}},
	})
	require.NotNil(t, out.CapChanges)
	require.Len(t, *out.CapChanges, 1)
	change := (*out.CapChanges)[0]
	require.Equal(t, "0", change.Amount)
	require.NotNil(t, change.PreviousAmount)
	require.Equal(t, "60", *change.PreviousAmount)
	require.NotNil(t, change.Removed)
	require.True(t, *change.Removed)

	body, err := json.Marshal(change)
	require.NoError(t, err)
	require.Contains(t, string(body), `"removed":true`)
}

// Prepare and submit return a typed refusal. Its addresses go on the problem,
// so a client can tell its own recipient from an enabled task's without
// reading the detail.
func TestMapPolicyErrorNamesTheRefusedRecipient(t *testing.T) {
	recipient := common.HexToAddress("0x804e49e8C4eDb560AE7c48B554f6d2e27Bb81557")
	coinbase := common.HexToAddress("0x7702cb554e6bfb442cb743a7df23154544a7176c")
	other := common.HexToAddress("0x1111111111111111111111111111111111111111")
	refuse := func(code []byte, acks []model.DelegatedNativeRecipient) *restmw.HTTPError {
		t.Helper()
		err := taskengine.SessionPermissions{
			NativeRecipients:          []*common.Address{&recipient},
			DelegatedNativeRecipients: acks,
			NativeSpendCap:            &model.NativeSpendCap{Amount: "1"},
			ValidUntilMs:              time.Now().Add(time.Hour).UnixMilli(),
			CodeAt:                    func(common.Address) ([]byte, error) { return code, nil },
		}.Validate()
		require.Error(t, err)
		var httpErr *restmw.HTTPError
		require.ErrorAs(t, mapPolicyError(err), &httpErr)
		require.Equal(t, http.StatusBadRequest, httpErr.Status)
		require.Equal(t, recipient.Hex(), httpErr.Recipient)
		require.Equal(t, err.Error(), httpErr.Detail)
		return httpErr
	}
	designation := append([]byte{0xef, 0x01, 0x00}, coinbase.Bytes()...)

	contract := refuse([]byte{0x60, 0x80}, nil)
	require.Equal(t, taskengine.SessionPolicyRecipientNotEOACode, contract.Code)
	require.Empty(t, contract.Delegate)
	require.Empty(t, contract.AcknowledgedDelegate)

	unacked := refuse(designation, nil)
	require.Equal(t, taskengine.SessionPolicyRecipientNotAcknowledgedCode, unacked.Code)
	require.Equal(t, coinbase.Hex(), unacked.Delegate)
	require.Empty(t, unacked.AcknowledgedDelegate)

	ack := model.DelegatedNativeRecipient{Recipient: &recipient, Delegate: &other}
	changed := refuse(designation, []model.DelegatedNativeRecipient{ack})
	require.Equal(t, taskengine.SessionPolicyRecipientDelegateChangedCode, changed.Code)
	require.Equal(t, coinbase.Hex(), changed.Delegate)
	require.Equal(t, other.Hex(), changed.AcknowledgedDelegate)

	// A NOT_ACKNOWLEDGED string from a path with no typed refusal keeps its own code.
	plain := mapPolicyError(fmt.Errorf("%s: native recipient %s is 7702-delegated to %s", taskengine.SessionPolicyRecipientNotAcknowledgedCode, recipient.Hex(), coinbase.Hex()))
	var plainHTTP *restmw.HTTPError
	require.ErrorAs(t, plain, &plainHTTP)
	require.Equal(t, taskengine.SessionPolicyRecipientNotAcknowledgedCode, plainHTTP.Code)
}
