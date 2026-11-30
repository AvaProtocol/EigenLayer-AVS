package taskengine

import (
	"math/big"
	"testing"
	"time"

	"github.com/AvaProtocol/EigenLayer-AVS/core/chainio/aa"
	"github.com/AvaProtocol/EigenLayer-AVS/model"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestAllowanceResetAsksForTheCapPreparationRequires(t *testing.T) {
	now := time.Now()
	payee := common.HexToAddress("0x53")
	weth := common.HexToAddress(skillWETH)
	for _, encoding := range []string{"methodParams", "calldata"} {
		t.Run(encoding, func(t *testing.T) {
			policy, rem := semanticsBudget()
			chain := policy.ChainID
			// Use the fixture budget's existing token for the positive USDC transfer.
			usdc := *policy.ERC20SpendCap.Token
			reset := perRunUnknownTransferNode("reset", skillWETH, payee, chain)
			call := reset.GetContractWrite().Config.MethodCalls[0]
			call.MethodName, call.MethodParams = "approve", []string{payee.Hex(), "0"}
			if encoding == "calldata" {
				data := approveCalldataHex(payee, 0)
				call.CallData = &data
				call.MethodName, call.MethodParams = "", nil
			}
			task := perRunTask(perRunCallNode("transfer", usdc.Hex(), transferCalldata(payee, big.NewInt(7)), chain), reset)
			verdict := perRunVerdict(t, skillWorkflow(task, *policy.Runner), *policy.Runner, 1, nil, chain)
			require.Equal(t, AuthNoGrant, verdict.Status)
			require.True(t, verdict.Required.CapNeedsInput)
			require.True(t, actionHasSelector(verdict.Required.Actions, skillWETH, selectorApprove))
			require.Equal(t, "7", perRunCapOf(verdict.PerRun, usdc.Hex()))
			require.Equal(t, []common.Address{weth}, verdict.PerRunUnsizedTokens)
			addition := PolicyAddition{AllowedActions: verdict.Required.Actions, SpendCaps: verdict.Required.Caps}
			_, _, err := MergeSkillGrant(nil, addition, nil, chain, now, time.Hour)
			require.ErrorIs(t, err, ErrSessionPolicyUnsized)
			addition.SpendCaps = append(addition.SpendCaps, skillCap(skillWETH, "1"))
			perms, _, err := MergeSkillGrant(nil, addition, nil, chain, now, time.Hour)
			require.NoError(t, err)
			_, err = perms.HooksFor(7)
			require.NoError(t, err)
			// Exercise the same policy lookup and per-run serialization inputs
			// for both an existing legacy grant and an active wallet budget.
			owner := common.HexToAddress("0x51") // perRunVerdictOn's fixture owner
			runner := *policy.Runner
			withPolicy := func(current *model.SessionPolicy) *SessionAuthorization {
				return perRunVerdictOn(t, func(engine *Engine) {
					require.NoError(t, StoreSessionPolicy(engine.db, current))
					engine.spendLimitCallerOverride = func(int64) (aa.ContractCaller, error) {
						return &limitScript{erc20: rem.ERC20}, nil
					}
				}, skillWorkflow(task, runner), runner, 1, nil, chain)
			}

			existing := spPolicy("legacy", runner, 1, model.SessionPolicyActive)
			existing.Owner = &owner
			existing.AllowedActions, existing.ERC20SpendCaps = perms.AllowedActions, perms.SpendCaps
			existing.ValidUntil = now.Add(time.Hour).UnixMilli()
			covered := withPolicy(existing)
			require.Equal(t, AuthCovered, covered.Status)
			require.False(t, covered.Required.CapNeedsInput)
			require.False(t, covered.PerRun.CapNeedsInput)
			require.Empty(t, covered.PerRunUnsizedTokens)

			policy.Owner, policy.SessionSigner = &owner, &spSigner
			// The budget fixture is already applied. Supply its stored install
			// authorization so it passes the same validation as a real record.
			applied := *existing.Grant
			applied.AppliedAt = policy.Grant.AppliedAt
			policy.Grant = &applied
			policy.NativeSpendCap, policy.BudgetStartNative, rem.Native = nil, nil, nil
			budget := withPolicy(policy)
			require.Equal(t, AuthNotCovered, budget.Status)
			require.True(t, budget.Required.CapNeedsInput)
			require.Equal(t, []common.Address{weth}, budget.MissingTokens)
			require.Equal(t, []common.Address{weth}, budget.PerRunUnsizedTokens)
			add := PolicyAddition{AllowedActions: budget.Required.Actions, SpendCaps: budget.Required.Caps}
			merge := BudgetMergeInput{Current: policy, Remainder: rem, ChainID: chain, Now: now, Addition: &add}
			_, err = MergeBudgetPolicy(merge)
			require.ErrorContains(t, err, "needs a budget total")
			add.SpendCaps = append(add.SpendCaps, model.ERC20SpendCap{Token: &weth, Amount: "1"})
			draft, err := MergeBudgetPolicy(merge)
			require.NoError(t, err)
			_, err = draft.Permissions.HooksFor(7)
			require.NoError(t, err)

			// Keeping a deposit selector on this token gives the merged policy a
			// mixed target. Preparation can add the approve without a token cap.
			mixed := *policy
			mixed.AllowedActions = append([]model.AllowedAction{{Target: &weth, Selectors: []string{"0xd0e30db0"}}}, policy.AllowedActions...)
			mixedVerdict := withPolicy(&mixed)
			require.Equal(t, AuthNotCovered, mixedVerdict.Status) // approve is new
			require.False(t, mixedVerdict.Required.CapNeedsInput)
			require.Empty(t, mixedVerdict.PerRunUnsizedTokens)
			mixedAdd := PolicyAddition{AllowedActions: mixedVerdict.Required.Actions, SpendCaps: mixedVerdict.Required.Caps}
			_, err = MergeBudgetPolicy(BudgetMergeInput{Current: &mixed, Remainder: rem, ChainID: chain, Now: now, Addition: &mixedAdd})
			require.NoError(t, err)

			policy.AllowedActions = draft.Permissions.AllowedActions
			policy.ERC20SpendCaps = draft.Permissions.SpendCaps
			policy.BudgetStartAmounts = draft.StartAmounts
			rem.ERC20[weth] = big.NewInt(1)
			covered = withPolicy(policy)
			require.Equal(t, AuthCovered, covered.Status)
			require.False(t, covered.Required.CapNeedsInput)
			require.False(t, covered.PerRun.CapNeedsInput)
			require.Empty(t, covered.PerRunUnsizedTokens)

			// A known wallet cap does not supply a missing workflow amount.
			call.CallData = nil
			call.MethodName, call.MethodParams = "approve", []string{payee.Hex(), "{{quote.data}}"}
			require.Equal(t, []common.Address{weth}, withPolicy(policy).PerRunUnsizedTokens)
		})
	}
}

func TestZeroTransferRequiresACapForANewToken(t *testing.T) {
	runner := common.HexToAddress("0x52")
	node := perRunCallNode("transfer", skillUSDC, transferCalldata(testRouterAddr, big.NewInt(0)), skillSepolia)
	task := perRunTask(node)
	verdict := perRunVerdict(t, skillWorkflow(task, runner), runner, 1, nil, skillSepolia)
	require.Equal(t, AuthNoGrant, verdict.Status)
	require.True(t, verdict.Required.CapNeedsInput)
	require.Equal(t, []common.Address{common.HexToAddress(skillUSDC)}, verdict.PerRunUnsizedTokens)
	require.Empty(t, verdict.PerRun.Caps)
}

func TestAllowanceResetOnOpenEndedSchedule(t *testing.T) {
	budget, remainder := semanticsBudget()
	token, payee := *budget.ERC20SpendCap.Token, common.HexToAddress("0x53")
	policy := spPolicy("legacy", common.HexToAddress("0x52"), 1, model.SessionPolicyActive)
	policy.AllowedActions = []model.AllowedAction{{Target: &token, Selectors: []string{selectorApprove}}}
	policy.ERC20SpendCaps = []model.ERC20SpendCap{skillCap(token.Hex(), "10")}
	sched := SkillSchedule{Now: time.Now()}
	zero := approveCalldataHex(payee, 0)
	observedZero := &SessionGrantReport{SawWrite: true, Planned: []PlannedCall{{Target: token, Calldata: common.FromHex(zero)}}}
	observedPositive := &SessionGrantReport{
		SawWrite:   true,
		Planned:    []PlannedCall{{Target: token, Calldata: common.FromHex(approveCalldataHex(payee, 1))}},
		TokenSpend: map[common.Address]*big.Int{token: big.NewInt(1)},
	}
	for _, tc := range []struct {
		name, amount string
		status       string
	}{
		{"zero", "0", AuthCovered},
		{"zero calldata", "0", AuthCovered},
		{"positive", "1", AuthCapNeedsInput},
		{"dynamic", "{{quote.data}}", AuthCapNeedsInput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := perRunUnknownTransferNode("reset", token.Hex(), payee, budget.ChainID)
			call := node.GetContractWrite().Config.MethodCalls[0]
			call.MethodName, call.MethodParams = "approve", []string{payee.Hex(), tc.amount}
			if tc.name == "zero calldata" {
				call.CallData, call.MethodName, call.MethodParams = &zero, "", nil
			}
			task := perRunTask(node)
			task.MaxExecution = 0
			need := DeriveWorkflowNeeds(task, nil, sched, budget.ChainID)[budget.ChainID]
			for _, observed := range []*SessionGrantReport{nil, observedZero} {
				auth := BuildAuthorization(policy, need, observed, sched)
				require.Equal(t, tc.status, auth.Status)
				require.Equal(t, tc.status == AuthCapNeedsInput, auth.Required.CapNeedsInput)
				require.True(t, BuildAuthorization(nil, need, observed, sched).Required.CapNeedsInput)
				if tc.status == AuthCovered {
					verdict := BuildBudgetAuthorization(BudgetAuthorizationInput{
						Policy: budget, Remainder: remainder, Schedule: sched, Report: observed,
						Need: budgetNeedForTask(task, nil, budget.ChainID, sched.Now),
					})
					require.Equal(t, AuthCovered, verdict.Status)
					require.False(t, verdict.Required.CapNeedsInput)
				}
			}
			// A positive observed amount must still be sized across all runs.
			require.Equal(t, AuthCapNeedsInput, BuildAuthorization(policy, need, observedPositive, sched).Status)
		})
	}
}
