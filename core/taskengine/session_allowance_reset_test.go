package taskengine

import (
	"math/big"
	"strings"
	"testing"
	"time"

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
				data := selectorApprove + strings.TrimPrefix(transferCalldata(payee, big.NewInt(0)), selectorTransfer)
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
			existing := usableGrant("legacy", now.Add(time.Hour).UnixMilli(), perms.AllowedActions, perms.SpendCaps)
			need := budgetNeedForTask(task, nil, chain, now)
			require.Equal(t, AuthCovered, BuildAuthorization(existing, need, nil, SkillSchedule{Now: now, MaxExecution: 1}).Status)

			policy.NativeSpendCap, policy.BudgetStartNative, rem.Native = nil, nil, nil
			input := BudgetAuthorizationInput{Policy: policy, Remainder: rem, Need: need, Schedule: SkillSchedule{Now: now}}
			budget := BuildBudgetAuthorization(input)
			require.Equal(t, AuthNotCovered, budget.Status)
			require.True(t, budget.Required.CapNeedsInput)
			require.Equal(t, []common.Address{weth}, budget.MissingTokens)
			add := PolicyAddition{AllowedActions: budget.Required.Actions, SpendCaps: budget.Required.Caps}
			merge := BudgetMergeInput{Current: policy, Remainder: rem, ChainID: chain, Now: now, Addition: &add}
			_, err = MergeBudgetPolicy(merge)
			require.ErrorContains(t, err, "needs a budget total")
			add.SpendCaps = append(add.SpendCaps, model.ERC20SpendCap{Token: &weth, Amount: "1"})
			draft, err := MergeBudgetPolicy(merge)
			require.NoError(t, err)
			_, err = draft.Permissions.HooksFor(7)
			require.NoError(t, err)
		})
	}
}
