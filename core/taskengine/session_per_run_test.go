package taskengine

import (
	"context"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/AvaProtocol/EigenLayer-AVS/core/config"
	"github.com/AvaProtocol/EigenLayer-AVS/core/testutil"
	"github.com/AvaProtocol/EigenLayer-AVS/model"
	avsproto "github.com/AvaProtocol/EigenLayer-AVS/protobuf"
	"github.com/AvaProtocol/EigenLayer-AVS/storage"
)

// perRunCapOf is the cap a need holds for token, or "" when it has none.
func perRunCapOf(need *WorkflowNeed, token string) string {
	if need == nil {
		return ""
	}
	want := common.HexToAddress(token)
	for _, cap := range need.Caps {
		if cap.Token != nil && *cap.Token == want {
			return cap.Amount
		}
	}
	return ""
}

// perRunEthSent is the ETH one run sends: its native cap less the gas in it.
func perRunEthSent(t *testing.T, need *WorkflowNeed) string {
	t.Helper()
	require.NotNil(t, need)
	require.NotNil(t, need.NativeSpendCap)
	sent, ok := new(big.Int).SetString(need.NativeSpendCap.Amount, 10)
	require.True(t, ok, "native cap %q", need.NativeSpendCap.Amount)
	if need.NativeGasWei != nil {
		sent.Sub(sent, need.NativeGasWei)
	}
	return sent.String()
}

// sepoliaSteadyGas is what the create check charges for these UserOps on
// Sepolia, which the test engine leaves self-funded.
func sepoliaSteadyGas(sendOps, valueOps int64) string {
	total, _ := selfFundedGasWei(sendOps, valueOps, NativeGrantMaxFee(skillSepolia), nil)
	return total.String()
}

// perRunVerdict runs the reported simulate verdict the way the simulate
// handler does, with an optional grant report from the simulated run.
func perRunVerdict(t *testing.T, workflow *model.Workflow, runner common.Address, maxExecution int64, report *simulationGrantReports, chainID int64) *SessionAuthorization {
	t.Helper()
	return perRunVerdictOn(t, nil, workflow, runner, maxExecution, report, chainID)
}

// perRunVerdictOn is perRunVerdict on an engine configure adjusts.
func perRunVerdictOn(t *testing.T, configure func(*Engine), workflow *model.Workflow, runner common.Address, maxExecution int64, report *simulationGrantReports, chainID int64) *SessionAuthorization {
	t.Helper()
	db := testutil.TestMustDB()
	t.Cleanup(func() { storage.Destroy(db.(*storage.BadgerStorage)) })
	engine := deployCheckEngine(db)
	if configure != nil {
		configure(engine)
	}
	auth := &SimulateAuth{Report: true, MaxExecution: maxExecution}
	vm := &VM{db: db, mu: &sync.Mutex{}, vars: map[string]any{"aa_sender": runner.Hex()}, sessionGrantReport: report}
	owner := common.HexToAddress("0x0000000000000000000000000000000000000051")
	engine.fillSimulateAuthorization(WithSimulateAuth(context.Background(), auth), &model.User{Address: owner}, workflow, vm, chainID)
	require.NotNil(t, auth.Result, "no authorization verdict")
	return auth.Result
}

// Workflow mode sizes Required for every run left. perRun is one run, so a
// budget proposal never starts from the run-count total.
func TestSimulatePerRunIsOneRunInWorkflowMode(t *testing.T) {
	runner := common.HexToAddress("0x0000000000000000000000000000000000000052")
	payee := common.HexToAddress("0x0000000000000000000000000000000000000001")
	task := skillWriteTask("pay", "Pay", skillUSDC, transferCalldata(payee, big.NewInt(7)), skillSepolia, 12, 0, 0)

	got := perRunVerdict(t, skillWorkflow(task, runner), runner, 12, nil, skillSepolia)
	require.Equal(t, AuthNoGrant, got.Status)
	require.Equal(t, "84", perRunCapOf(got.Required, skillUSDC), "Required keeps the 12-run total")
	require.NotNil(t, got.PerRun)
	require.NotSame(t, got.Required, got.PerRun)
	require.Equal(t, "7", perRunCapOf(got.PerRun, skillUSDC))
	require.Empty(t, got.PerRunUnsizedTokens)
	require.False(t, got.PerRunNativeUnsized)
	require.Nil(t, got.PerRun.NativeGasWei, "a token run on a wallet with no ETH cap is charged no gas")
}

// A budget verdict carries perRun too, from the same one-run sizing.
func TestSimulatePerRunInBudgetMode(t *testing.T) {
	p, _ := semanticsBudget()
	// No runner keeps the verdict off the on-chain remainder read; it is
	// still the budget branch.
	p.Runner = nil
	runner := common.HexToAddress("0x0000000000000000000000000000000000000053")
	task := skillWriteTask("pay", "Pay", testTokenAddr.Hex(), transferCalldata(testRouterAddr, big.NewInt(100)), p.ChainID, 12, 0, 0)
	report := &simulationGrantReports{}
	report.on(p.ChainID).notePolicy(p)

	got := perRunVerdict(t, skillWorkflow(task, runner), runner, 12, report, p.ChainID)
	require.Equal(t, AuthNotCovered, got.Status)
	require.True(t, strings.Contains(got.Detail, BudgetReadUnavailableCode), "detail = %q", got.Detail)
	require.Equal(t, "100", perRunCapOf(got.Required, testTokenAddr.Hex()), "budget mode already sizes one run")
	require.NotNil(t, got.PerRun)
	require.Equal(t, "100", perRunCapOf(got.PerRun, testTokenAddr.Hex()))
	require.Empty(t, got.PerRunUnsizedTokens)
}

// A re-runnable Sweep has no run count, so Required can't size it. perRun
// sizes each token from what the simulated run sent through the loop over
// sweepPlan's output; a selected token the run didn't send stays unsized.
func TestSimulatePerRunSizesSweepLoopFromTheSimulation(t *testing.T) {
	runner := common.HexToAddress("0x0000000000000000000000000000000000000054")
	destination := common.HexToAddress(sweepDestination)
	task := sweepTask(t, sweepPlanSource, sweepSettings(skillUSDC, skillUSDT, skillETH))
	task.MaxExecution = 0
	task.Nodes[1].Id, task.Nodes[2].Id = "sendTokens", "sendEth"
	report := &simulationGrantReports{}
	report.on(skillSepolia).noteNoGrant()
	usdc := []PlannedCall{{
		Target:   common.HexToAddress(skillUSDC),
		Selector: selectorTransfer,
		Calldata: common.FromHex(transferCalldata(destination, big.NewInt(640_000_000))),
	}}
	report.on(skillSepolia).observeCalls("sendTokens", usdc)
	report.on(skillSepolia).observeNative(destination, big.NewInt(50_000_000_000_000_000))
	report.on(skillSepolia).observeRunNative("sendEth", big.NewInt(50_000_000_000_000_000))

	got := perRunVerdict(t, skillWorkflow(task, runner), runner, 0, report, skillSepolia)
	require.Equal(t, AuthNoGrant, got.Status)
	require.True(t, got.Required.CapNeedsInput, "Required can't size runs it can't count")
	require.Equal(t, "", perRunCapOf(got.Required, skillUSDC))

	require.NotNil(t, got.PerRun)
	require.Equal(t, "640000000", perRunCapOf(got.PerRun, skillUSDC))
	require.Equal(t, "50000000000000000", perRunEthSent(t, got.PerRun))
	require.NotNil(t, got.PerRun.NativeGasWei, "a run that sends ETH on a self-funded network includes its gas")
	require.Equal(t, []common.Address{common.HexToAddress(skillUSDT)}, got.PerRunUnsizedTokens)
	require.False(t, got.PerRunNativeUnsized)
	require.Contains(t, nativeRecipientSet(got.PerRun), sweepDestination)
}

// A run that sent nothing names every amount it couldn't size, ETH included.
func TestSimulatePerRunMarksUnsizedAmounts(t *testing.T) {
	runner := common.HexToAddress("0x0000000000000000000000000000000000000055")
	task := sweepTask(t, sweepPlanSource, sweepSettings(skillUSDC, skillETH))
	report := &simulationGrantReports{}
	report.on(skillSepolia).noteNoGrant()

	got := perRunVerdict(t, skillWorkflow(task, runner), runner, 1, report, skillSepolia)
	require.NotNil(t, got.PerRun)
	require.Equal(t, []common.Address{common.HexToAddress(skillUSDC)}, got.PerRunUnsizedTokens)
	require.True(t, got.PerRunNativeUnsized)
	require.Nil(t, got.PerRun.NativeSpendCap)

	// The markers are the need's own, in address order.
	tokens, native := perRunUnsized(&WorkflowNeed{
		UnsizedTokens: []common.Address{common.HexToAddress(skillUSDT), common.HexToAddress(skillUSDC)},
		NativeUnsized: true,
	})
	require.Equal(t, []common.Address{common.HexToAddress(skillUSDC), common.HexToAddress(skillUSDT)}, tokens)
	require.True(t, native)
	require.Nil(t, withPerRun(nil, &WorkflowNeed{}, nil))
}

// perRunCallNode is node id calling contract with calldata on chain.
func perRunCallNode(id, contract, calldata string, chain int64) *avsproto.TaskNode {
	node := skillWriteTask("pay", "Pay", contract, calldata, chain, 1, 0, 0).Nodes[0]
	node.Id = id
	return node
}

// perRunUnknownTransferNode is node id transferring token on chain with an
// amount the static walk can't read: it comes from an earlier step's output.
func perRunUnknownTransferNode(id, token string, payee common.Address, chain int64) *avsproto.TaskNode {
	return &avsproto.TaskNode{
		Id: id,
		TaskType: &avsproto.TaskNode_ContractWrite{
			ContractWrite: &avsproto.ContractWriteNode{
				Config: &avsproto.ContractWriteNode_Config{
					ChainId:         chain,
					ContractAddress: token,
					MethodCalls: []*avsproto.ContractWriteNode_MethodCall{{
						MethodName:   "transfer",
						MethodParams: []string{payee.Hex(), "{{custom_code1.data}}"},
					}},
				},
			},
		},
	}
}

// perRunEthNode is node id sending amount wei of ETH to payee on Sepolia.
func perRunEthNode(id string, payee common.Address, amount string) *avsproto.TaskNode {
	return &avsproto.TaskNode{
		Id: id,
		TaskType: &avsproto.TaskNode_EthTransfer{
			EthTransfer: &avsproto.ETHTransferNode{
				Config: &avsproto.ETHTransferNode_Config{
					Destination: payee.Hex(),
					Amount:      amount,
					ChainId:     skillSepolia,
				},
			},
		},
	}
}

// perRunTask is a one-run workflow of nodes.
func perRunTask(nodes ...*avsproto.TaskNode) *avsproto.Task {
	return &avsproto.Task{Id: "pay", Name: "Pay", MaxExecution: 1, Nodes: nodes}
}

// perRunObserve records the token transfers node sent on Sepolia in the
// simulated run.
func perRunObserve(report *simulationGrantReports, node, token string, payee common.Address, amounts ...int64) {
	calls := make([]PlannedCall, 0, len(amounts))
	for _, amount := range amounts {
		calls = append(calls, PlannedCall{
			Target:   common.HexToAddress(token),
			Selector: selectorTransfer,
			Calldata: common.FromHex(transferCalldata(payee, big.NewInt(amount))),
		})
	}
	report.on(skillSepolia).observeCalls(node, calls)
}

// perRunFixedAndUnknown is a fixed transfer of 7 beside a transfer whose
// amount the walk can't read.
func perRunFixedAndUnknown(payee common.Address) *avsproto.Task {
	return perRunTask(
		perRunCallNode("fixed", skillUSDC, transferCalldata(payee, big.NewInt(7)), skillSepolia),
		perRunUnknownTransferNode("dynamic", skillUSDC, payee, skillSepolia),
	)
}

// A fixed send of 7 beside a send the simulation sized at 13 is a run of
// 20. The fixed cap alone would propose 7 for it.
func TestSimulatePerRunAddsTheSimulatedSendToAFixedOne(t *testing.T) {
	runner := common.HexToAddress("0x0000000000000000000000000000000000000056")
	payee := common.HexToAddress("0x0000000000000000000000000000000000000002")
	report := &simulationGrantReports{}
	report.on(skillSepolia).noteNoGrant()
	perRunObserve(report, "fixed", skillUSDC, payee, 7)
	perRunObserve(report, "dynamic", skillUSDC, payee, 13)

	got := perRunVerdict(t, skillWorkflow(perRunFixedAndUnknown(payee), runner), runner, 1, report, skillSepolia)
	require.NotNil(t, got.PerRun)
	require.Equal(t, "20", perRunCapOf(got.PerRun, skillUSDC))
	require.Empty(t, got.PerRunUnsizedTokens)
}

// When the simulation sent only the fixed part, the other send is still
// unknown: the token has no amount rather than the fixed part's 7.
func TestSimulatePerRunLeavesAPartlyUnknownTokenUnsized(t *testing.T) {
	runner := common.HexToAddress("0x0000000000000000000000000000000000000057")
	payee := common.HexToAddress("0x0000000000000000000000000000000000000003")
	report := &simulationGrantReports{}
	report.on(skillSepolia).noteNoGrant()
	perRunObserve(report, "fixed", skillUSDC, payee, 7)

	got := perRunVerdict(t, skillWorkflow(perRunFixedAndUnknown(payee), runner), runner, 1, report, skillSepolia)
	require.NotNil(t, got.PerRun)
	require.Equal(t, "", perRunCapOf(got.PerRun, skillUSDC))
	require.Equal(t, []common.Address{common.HexToAddress(skillUSDC)}, got.PerRunUnsizedTokens)
	require.True(t, got.PerRun.CapNeedsInput)
}

// One unknown send the run sized does not size another the run never
// reached. The token waits for every send whose amount the walk couldn't
// read.
func TestSimulatePerRunNeedsEveryUnknownSendToRun(t *testing.T) {
	runner := common.HexToAddress("0x000000000000000000000000000000000000005b")
	first := common.HexToAddress("0x0000000000000000000000000000000000000007")
	second := common.HexToAddress("0x0000000000000000000000000000000000000008")
	task := perRunTask(
		perRunCallNode("fixed", skillUSDC, transferCalldata(first, big.NewInt(7)), skillSepolia),
		perRunUnknownTransferNode("first", skillUSDC, first, skillSepolia),
		perRunUnknownTransferNode("second", skillUSDC, second, skillSepolia),
	)

	partial := &simulationGrantReports{}
	partial.on(skillSepolia).noteNoGrant()
	perRunObserve(partial, "fixed", skillUSDC, first, 7)
	perRunObserve(partial, "first", skillUSDC, first, 13)
	got := perRunVerdict(t, skillWorkflow(task, runner), runner, 1, partial, skillSepolia)
	require.Equal(t, "", perRunCapOf(got.PerRun, skillUSDC), "13 over the fixed 7 does not account for the second send")
	require.Equal(t, []common.Address{common.HexToAddress(skillUSDC)}, got.PerRunUnsizedTokens)

	whole := &simulationGrantReports{}
	whole.on(skillSepolia).noteNoGrant()
	perRunObserve(whole, "fixed", skillUSDC, first, 7)
	perRunObserve(whole, "first", skillUSDC, first, 13)
	perRunObserve(whole, "second", skillUSDC, second, 4)
	got = perRunVerdict(t, skillWorkflow(task, runner), runner, 1, whole, skillSepolia)
	require.Equal(t, "24", perRunCapOf(got.PerRun, skillUSDC))
	require.Empty(t, got.PerRunUnsizedTokens)
}

// Fixed sends keep their whole total when the simulation ran fewer of
// them, for example on a branch it didn't take.
func TestSimulatePerRunKeepsFixedSendsTheRunSkipped(t *testing.T) {
	runner := common.HexToAddress("0x0000000000000000000000000000000000000058")
	payee := common.HexToAddress("0x0000000000000000000000000000000000000004")
	task := perRunTask(
		perRunCallNode("first", skillUSDC, transferCalldata(payee, big.NewInt(7)), skillSepolia),
		perRunCallNode("second", skillUSDC, transferCalldata(payee, big.NewInt(5)), skillSepolia),
	)
	report := &simulationGrantReports{}
	report.on(skillSepolia).noteNoGrant()
	perRunObserve(report, "first", skillUSDC, payee, 7)

	got := perRunVerdict(t, skillWorkflow(task, runner), runner, 1, report, skillSepolia)
	require.Equal(t, "12", perRunCapOf(got.PerRun, skillUSDC))
	require.Empty(t, got.PerRunUnsizedTokens)
}

// ETH sent follows the same rule as a token.
func TestSimulatePerRunCompletesEthSent(t *testing.T) {
	runner := common.HexToAddress("0x0000000000000000000000000000000000000059")
	payee := common.HexToAddress("0x0000000000000000000000000000000000000005")
	task := perRunTask(perRunEthNode("fixed", payee, "7"), perRunEthNode("dynamic", payee, "{{custom_code1.data}}"))

	sentMore := &simulationGrantReports{}
	sentMore.on(skillSepolia).noteNoGrant()
	sentMore.on(skillSepolia).observeRunNative("fixed", big.NewInt(7))
	sentMore.on(skillSepolia).observeRunNative("dynamic", big.NewInt(13))
	got := perRunVerdict(t, skillWorkflow(task, runner), runner, 1, sentMore, skillSepolia)
	require.Equal(t, "20", perRunEthSent(t, got.PerRun))
	require.NotNil(t, got.PerRun.NativeGasWei)
	require.Equal(t, sepoliaSteadyGas(2, 0), got.PerRun.NativeGasWei.String(), "two ETH sends are two steady UserOps")
	require.False(t, got.PerRunNativeUnsized)

	fixedOnly := &simulationGrantReports{}
	fixedOnly.on(skillSepolia).noteNoGrant()
	fixedOnly.on(skillSepolia).observeRunNative("fixed", big.NewInt(7))
	got = perRunVerdict(t, skillWorkflow(task, runner), runner, 1, fixedOnly, skillSepolia)
	require.Nil(t, got.PerRun.NativeSpendCap)
	require.True(t, got.PerRunNativeUnsized)
}

// A self-funded MAX sends its balance less the network fee it reserves.
// One run's ETH is the transfer; the grant report keeps the whole balance
// for sizing the grant.
func TestSimulatePerRunCountsWhatASelfFundedMaxSends(t *testing.T) {
	// Do not use t.Parallel: the MAX fixtures share package-global state.
	db := testutil.TestMustDB()
	defer storage.Destroy(db.(*storage.BadgerStorage))
	storeMaxTestGrant(t, db, "100000000000000000")
	chain, client, url := newMaxTestChain(t, big.NewInt(10_000_000_000_000_000))
	chain.deposit, chain.remaining = big.NewInt(0), big.NewInt(100_000_000_000_000_000)
	processor, node := newMaxTestProcessor(t, client, selfFundedMaxConfig(url))
	processor.vm.WithDb(db).SetSimulation(true)
	report := &simulationGrantReports{}
	processor.vm.sessionGrantReport = report

	step, err := processor.Execute("send-eth", node)
	require.NoError(t, err)
	transfer, metadata := stepMaps(t, step)
	require.NotEmpty(t, metadata["gasReserve"])

	perRun := simulatePerRun(perRunTask(processor.GetTaskNode()), nil, maxTestChain, report, skillNow())
	require.NotNil(t, perRun)
	require.NotNil(t, perRun.NativeSpendCap)
	require.Equal(t, transfer["value"], perRun.NativeSpendCap.Amount)
	require.False(t, perRun.NativeUnsized)
	require.Equal(t, "10000000000000000", report.on(maxTestChain).NativeSpend.String(), "the grant still sizes from the whole balance")
}

// A token sent on another network is not part of this network's run, in a
// verdict for either network.
func TestSimulatePerRunReadsOnlyTheSimulatedNetworksSends(t *testing.T) {
	const base = int64(8453)
	const baseUSDC = "0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913"
	runner := common.HexToAddress("0x000000000000000000000000000000000000005c")
	payee := common.HexToAddress("0x0000000000000000000000000000000000000009")
	task := perRunTask(
		perRunUnknownTransferNode("sepolia", skillUSDC, payee, skillSepolia),
		perRunUnknownTransferNode("base", baseUSDC, payee, base),
	)

	db := testutil.TestMustDB()
	defer storage.Destroy(db.(*storage.BadgerStorage))
	vm := NewVM()
	vm.WithLogger(testutil.GetLogger()).WithDb(db)
	vm.AddVar("aa_sender", runner.Hex())
	report := &simulationGrantReports{}
	vm.sessionGrantReport = report
	owner := common.HexToAddress("0x0000000000000000000000000000000000000051")
	for _, sent := range []struct {
		node   *avsproto.TaskNode
		chain  int64
		token  string
		amount int64
	}{{task.Nodes[0], skillSepolia, skillUSDC, 7}, {task.Nodes[1], base, baseUSDC, 9}} {
		processor := NewContractWriteProcessor(vm, nil, &config.SmartWalletConfig{ChainID: sent.chain}, owner)
		processor.CommonProcessor.SetTaskNode(sent.node)
		require.NoError(t, processor.preflightSessionGrantError([]PlannedCall{{
			Target:   common.HexToAddress(sent.token),
			Selector: selectorTransfer,
			Calldata: common.FromHex(transferCalldata(payee, big.NewInt(sent.amount))),
		}}))
	}

	got := perRunVerdict(t, skillWorkflow(task, runner), runner, 1, report, skillSepolia)
	require.Equal(t, "7", perRunCapOf(got.PerRun, skillUSDC))
	require.Equal(t, "", perRunCapOf(got.PerRun, baseUSDC))
	require.Equal(t, int64(skillSepolia), got.Required.ChainID)
	require.Len(t, got.Required.Caps, 1)
	require.Equal(t, "7", perRunCapOf(got.Required, skillUSDC))
	require.Len(t, got.Required.Actions, 1)
	require.True(t, actionHasSelector(got.Required.Actions, skillUSDC, selectorTransfer))
	require.Empty(t, got.PerRunUnsizedTokens)

	got = perRunVerdict(t, skillWorkflow(task, runner), runner, 1, report, base)
	require.Equal(t, "9", perRunCapOf(got.PerRun, baseUSDC))
	require.Equal(t, "", perRunCapOf(got.PerRun, skillUSDC))
	require.Equal(t, int64(base), got.Required.ChainID)
	require.Len(t, got.Required.Caps, 1)
	require.Equal(t, "9", perRunCapOf(got.Required, baseUSDC))
	require.Len(t, got.Required.Actions, 1)
	require.True(t, actionHasSelector(got.Required.Actions, baseUSDC, selectorTransfer))
	require.Empty(t, got.PerRunUnsizedTokens)
}

// The worst verdict can belong to a different network than the request. Its
// native miss, policy and observed balance all belong to that same network.
func TestSimulateVerdictKeepsNativeMissOnItsNetwork(t *testing.T) {
	const base = int64(8453)
	owner, runner, payee := common.HexToAddress("0x51"), common.HexToAddress("0x52"), common.HexToAddress("0x53")
	db := testutil.TestMustDB()
	defer storage.Destroy(db.(*storage.BadgerStorage))
	policy := spPolicy("sepolia", runner, 1, model.SessionPolicyActive)
	policy.Owner = &owner
	policy.AllowedActions = []model.AllowedAction{skillAction(skillUSDC, selectorTransfer)}
	policy.Grant.AppliedAt = 1
	require.NoError(t, StoreSessionPolicy(db, policy))
	reports := &simulationGrantReports{}
	vm := &VM{db: db, mu: &sync.Mutex{}, vars: map[string]any{"aa_sender": runner.Hex()}, sessionGrantReport: reports}
	sepoliaSend := perRunEthNode("sepolia", payee, "{{payment.data}}")
	baseSend := perRunEthNode("base", payee, "{{payment.data}}")
	baseSend.GetEthTransfer().Config.ChainId = base
	for _, node := range []*avsproto.TaskNode{sepoliaSend, baseSend} {
		chain := node.GetEthTransfer().Config.ChainId
		processor := NewETHTransferProcessor(vm, nil, &config.SmartWalletConfig{ChainID: chain}, &owner)
		amount := big.NewInt(7)
		if chain == base {
			amount = big.NewInt(91)
		}
		require.NoError(t, processor.preflightSessionGrantError(payee, amount))
	}
	got := perRunVerdict(t, skillWorkflow(perRunTask(sepoliaSend, baseSend), runner), runner, 1, reports, base)
	require.Equal(t, AuthNotCovered, got.Status)
	require.Equal(t, policy.ID, got.PolicyID)
	require.Contains(t, got.Detail, SessionPolicyNativeNotAllowedCode)
	require.Equal(t, skillSepolia, got.Required.ChainID)
	require.Equal(t, "7", perRunEthSent(t, got.Required))
	require.False(t, reports.on(base).NativeMiss)
}

func TestSimulatePerRunUsesTheRequestedNetworksResetCap(t *testing.T) {
	const base = int64(8453)
	runner, payee := common.HexToAddress("0x52"), common.HexToAddress("0x53")
	reset := approveCalldataHex(payee, 0)
	task := perRunTask(
		perRunCallNode("sepolia", skillWETH, reset, skillSepolia),
		perRunCallNode("base", skillWETH, reset, base),
	)

	// The same token address has an approval cap only on Sepolia.
	sepolia := spPolicy("sepolia", runner, 1, model.SessionPolicyActive)
	sepolia.ChainID = skillSepolia
	sepolia.AllowedActions = []model.AllowedAction{skillAction(skillWETH, selectorApprove)}
	sepolia.ERC20SpendCaps = []model.ERC20SpendCap{skillCap(skillWETH, "10")}
	reports := &simulationGrantReports{}
	reports.on(skillSepolia).notePolicy(sepolia)
	for _, chain := range []int64{skillSepolia, base} {
		got := perRunVerdict(t, skillWorkflow(task, runner), runner, 1, reports, chain)
		require.Equal(t, AuthNoGrant, got.Status)
		require.Equal(t, base, got.Required.ChainID)
		require.True(t, got.Required.CapNeedsInput)
		require.Equal(t, chain, got.PerRun.ChainID)
		require.Equal(t, chain == base, got.PerRun.CapNeedsInput)
		if chain == base {
			require.Equal(t, []common.Address{common.HexToAddress(skillWETH)}, got.PerRunUnsizedTokens)
		} else {
			require.Empty(t, got.PerRunUnsizedTokens)
		}
	}
}

// An unknown transfer stays listed when the token's contract has another
// method too, as WETH has deposit.
func TestSimulatePerRunListsAnUnknownTransferBesideAnotherMethod(t *testing.T) {
	runner := common.HexToAddress("0x000000000000000000000000000000000000005d")
	payee := common.HexToAddress("0x000000000000000000000000000000000000000a")
	task := perRunTask(
		perRunCallNode("deposit", skillWETH, "0xd0e30db0", skillSepolia),
		perRunUnknownTransferNode("send", skillWETH, payee, skillSepolia),
	)

	got := perRunVerdict(t, skillWorkflow(task, runner), runner, 1, nil, skillSepolia)
	require.Equal(t, "", perRunCapOf(got.PerRun, skillWETH))
	require.Equal(t, []common.Address{common.HexToAddress(skillWETH)}, got.PerRunUnsizedTokens)

	report := &simulationGrantReports{}
	report.on(skillSepolia).noteNoGrant()
	perRunObserve(report, "send", skillWETH, payee, 5)
	got = perRunVerdict(t, skillWorkflow(task, runner), runner, 1, report, skillSepolia)
	require.Equal(t, "5", perRunCapOf(got.PerRun, skillWETH))
	require.Empty(t, got.PerRunUnsizedTokens)
}

// A two-chain workflow reports one run on the simulated network every
// time, and equally severe chain verdicts are chosen the same way each time.
func TestSimulatePerRunIsForTheSimulatedNetwork(t *testing.T) {
	const base = int64(8453)
	const baseUSDC = "0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913"
	runner := common.HexToAddress("0x000000000000000000000000000000000000005a")
	payee := common.HexToAddress("0x0000000000000000000000000000000000000006")
	task := perRunTask(
		perRunCallNode("sepolia", skillUSDC, transferCalldata(payee, big.NewInt(7)), skillSepolia),
		perRunCallNode("base", baseUSDC, transferCalldata(payee, big.NewInt(9)), base),
	)

	for attempt := 0; attempt < 32; attempt++ {
		got := perRunVerdict(t, skillWorkflow(task, runner), runner, 1, nil, skillSepolia)
		require.Equal(t, AuthNoGrant, got.Status)
		require.Equal(t, skillSepolia, got.Required.ChainID, "attempt %d: the tie goes to the simulated network", attempt)
		require.Equal(t, "7", perRunCapOf(got.PerRun, skillUSDC), "attempt %d", attempt)
		require.Equal(t, "", perRunCapOf(got.PerRun, baseUSDC), "attempt %d", attempt)
	}

	reports := &simulationGrantReports{}
	got := perRunVerdict(t, skillWorkflow(task, runner), runner, 1, reports, base)
	require.Empty(t, reports.chains, "a verdict built from static nodes must not create observations")
	require.Equal(t, base, got.Required.ChainID)
	require.Equal(t, "9", perRunCapOf(got.PerRun, baseUSDC))
	require.Equal(t, "", perRunCapOf(got.PerRun, skillUSDC))
}

// A loop's iteration runs as "<loop>_iter_<n>", which can also be a
// workflow node's own ID. The VM records each iteration's loop, so a loop
// "pay" sending 7 and a node "pay_iter_0" sending 13 make 20, not 27.
func TestSimulatePerRunTellsALoopIterationFromANodeWithItsID(t *testing.T) {
	db := testutil.TestMustDB()
	defer storage.Destroy(db.(*storage.BadgerStorage))
	vm := NewVM().WithLogger(testutil.GetLogger()).SetSimulation(true)
	vm.WithDb(db)
	vm.TaskOwner = testutil.TestUser1().Address
	vm.AddVar("aa_sender", maxTestWallet)
	settings := map[string]any{"items": []any{"first"}}
	vm.AddVar("settings", settings)
	vm.AddVar("quote", map[string]any{"data": "13"})
	vm.smartWalletConfig = &config.SmartWalletConfig{ChainID: skillSepolia, EthRpcUrl: "http://127.0.0.1:1"}
	report := &simulationGrantReports{}
	vm.sessionGrantReport = report
	loop := loopEthNode("pay", "{{settings.items}}", "item", maxTestDestination, "7")
	loop.Id = "pay"
	loop.Type = avsproto.NodeType_NODE_TYPE_LOOP
	ordinary := perRunEthNode("pay_iter_0", common.HexToAddress(maxTestDestination), "{{quote.data}}")
	ordinary.Name = "lastPayment"
	ordinary.Type = avsproto.NodeType_NODE_TYPE_ETH_TRANSFER
	task := perRunTask(loop, ordinary)
	require.NoError(t, validateWorkflowGraphReferences(&avsproto.TaskTrigger{Id: "start"}, task.Nodes, []*avsproto.TaskEdge{{Source: "start", Target: loop.Id}, {Source: loop.Id, Target: ordinary.Id}}))
	vm.TaskNodes[loop.Id], vm.TaskNodes[ordinary.Id] = loop, ordinary

	looped, err := vm.runLoop(loop)
	require.NoError(t, err)
	require.True(t, looped.Success, looped.Error)
	sent, err := vm.runEthTransfer(ordinary)
	require.NoError(t, err)
	require.True(t, sent.Success, sent.Error)

	sends := report.on(skillSepolia).runSends()
	require.Len(t, sends, 2)
	require.ElementsMatch(t, []string{"pay", "pay_iter_0"}, []string{sends[0].node, sends[1].node})
	perRun := simulatePerRun(task, settings, skillSepolia, report, skillNow())
	require.NotNil(t, perRun.NativeSpendCap)
	require.Equal(t, "20", perRun.NativeSpendCap.Amount)
}

// A call the walk can't read leaves the node's tokens to the run, not its
// ETH: the node's value is read either way. Two 7-wei calls are 14 even
// when the run never reached the node.
func TestSimulatePerRunKeepsAnUnreadNodesValue(t *testing.T) {
	deposit := map[string]any{"methodName": "deposit", "callData": "0xd0e30db0"}
	cfg := map[string]any{
		"chainId": skillSepolia, "contractAddress": skillWETH, "value": "7",
		"contractAbi": []any{map[string]any{"type": "function", "name": "deposit", "stateMutability": "payable", "inputs": []any{}, "outputs": []any{}}},
		"methodCalls": []any{deposit, map[string]any{"contractAddress": "{{tokenLookup.data}}", "methodName": "deposit", "callData": "0xd0e30db0"}},
	}
	node, err := CreateNodeFromType("contractWrite", cfg, "")
	require.NoError(t, err)
	node.Id = "deposits"
	require.NotNil(t, node.GetContractWrite().Config.MethodCalls[1].ContractAddress, "the second call's target is a template")

	perRun := simulatePerRun(perRunTask(node), nil, skillSepolia, &simulationGrantReports{}, skillNow())
	require.True(t, perRun.Unresolved)
	require.NotNil(t, perRun.NativeSpendCap)
	require.Equal(t, "14", perRun.NativeSpendCap.Amount)
	require.False(t, perRun.NativeUnsized)
}

// An explicit approve(0) in calldata is known, as methodParams "0" is: a
// run that skipped it keeps the token's other amount.
func TestSimulatePerRunReadsAnExplicitZeroApprove(t *testing.T) {
	payee := common.HexToAddress("0x000000000000000000000000000000000000000d")
	reset := selectorApprove + strings.TrimPrefix(transferCalldata(payee, big.NewInt(0)), selectorTransfer)
	task := perRunTask(
		perRunCallNode("fixed", skillUSDC, transferCalldata(payee, big.NewInt(7)), skillSepolia),
		perRunCallNode("reset", skillUSDC, reset, skillSepolia),
	)
	report := &simulationGrantReports{}
	perRunObserve(report, "fixed", skillUSDC, payee, 7)

	perRun := simulatePerRun(task, nil, skillSepolia, report, skillNow())
	require.Equal(t, "7", perRunCapOf(perRun, skillUSDC))
	require.Empty(t, perRun.UnsizedTokens)
	require.True(t, actionHasSelector(perRun.Actions, skillUSDC, selectorApprove), "the reset still needs its action")
}

// A percentage split makes its token a ceiling: one simulated iteration is
// not the total. Other assets in the workflow are still sized from the run.
func TestSimulatePerRunCeilingLeavesOtherAssetsSized(t *testing.T) {
	runner := common.HexToAddress("0x000000000000000000000000000000000000005e")
	payee := common.HexToAddress("0x000000000000000000000000000000000000000b")
	task := splitLoopTask(splitTemplateSource, [][]string{{skillUSDC}}, 1)
	task.Nodes[1].Id = "loop1"
	task.Nodes = append(task.Nodes,
		perRunEthNode("eth", payee, "{{custom_code1.data}}"),
		perRunUnknownTransferNode("weth", skillWETH, payee, skillSepolia),
	)
	report := &simulationGrantReports{}
	report.on(skillSepolia).noteNoGrant()
	perRunObserve(report, "loop1", skillUSDC, payee, 30)
	report.on(skillSepolia).observeRunNative("eth", big.NewInt(13))
	perRunObserve(report, "weth", skillWETH, payee, 5)

	got := perRunVerdict(t, skillWorkflow(task, runner), runner, 1, report, skillSepolia)
	require.True(t, got.PerRun.CapCeiling)
	require.Equal(t, "", perRunCapOf(got.PerRun, skillUSDC), "one split iteration is not the total")
	require.Equal(t, []common.Address{common.HexToAddress(skillUSDC)}, got.PerRunUnsizedTokens)
	require.Equal(t, "5", perRunCapOf(got.PerRun, skillWETH))
	require.True(t, actionHasSelector(got.PerRun.Actions, skillWETH, selectorTransfer))
	require.Equal(t, "13", perRunEthSent(t, got.PerRun))
	require.False(t, got.PerRunNativeUnsized)
}

// A send the run reached with an amount of zero was reached: the token
// keeps the amount its other sends make.
func TestSimulatePerRunCountsAZeroSendAsReached(t *testing.T) {
	runner := common.HexToAddress("0x000000000000000000000000000000000000005f")
	payee := common.HexToAddress("0x000000000000000000000000000000000000000c")
	report := &simulationGrantReports{}
	report.on(skillSepolia).noteNoGrant()
	perRunObserve(report, "fixed", skillUSDC, payee, 7)
	perRunObserve(report, "dynamic", skillUSDC, payee, 0)

	got := perRunVerdict(t, skillWorkflow(perRunFixedAndUnknown(payee), runner), runner, 1, report, skillSepolia)
	require.Equal(t, "7", perRunCapOf(got.PerRun, skillUSDC))
	require.Empty(t, got.PerRunUnsizedTokens)
}

// perRunSimulateWrite runs one contract-write node through its processor
// against a stubbed simulation service, then sizes one run from what it
// sent. It returns perRun, the grant report, and how many calls the
// simulation service received.
func perRunSimulateWrite(t *testing.T, id string, cfg map[string]any) (*WorkflowNeed, *simulationGrantReports, int) {
	t.Helper()
	const runner = "0x0000000000000000000000000000000000000052"
	db := testutil.TestMustDB()
	t.Cleanup(func() { storage.Destroy(db.(*storage.BadgerStorage)) })
	vm := NewVM().WithLogger(testutil.GetLogger()).WithDb(db).SetSimulation(true)
	vm.AddVar("aa_sender", runner)
	vm.AddVar("settings", map[string]any{"chain_id": skillSepolia, "runner": runner})
	vm.AddVar("tokenLookup", map[string]any{"data": skillUSDC})
	report := &simulationGrantReports{}
	vm.sessionGrantReport = report
	vm.tenderlyClient = NewTenderlyClient(&config.Config{TenderlyAccount: "fixture", TenderlyProject: "fixture", TenderlyAccessKey: "fixture"}, testutil.GetLogger())
	simulated := 0
	vm.tenderlyClient.httpClient.SetTransport(approvalLayoutTransport(func(request *http.Request) (*http.Response, error) {
		simulated++
		body := `{"simulation":{"status":true},"transaction":{"gas_used":21000,"gas_price":1,"transaction_info":{"call_trace":{"output":"0x0000000000000000000000000000000000000000000000000000000000000001"}}}}`
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
	}))
	node, err := CreateNodeFromType("contractWrite", cfg, "")
	require.NoError(t, err)
	node.Id = id
	task := perRunTask(node)
	processor := NewContractWriteProcessor(vm, nil, &config.SmartWalletConfig{ChainID: skillSepolia}, common.HexToAddress(runner))
	processor.CommonProcessor.SetTaskNode(node)
	step, err := processor.Execute(id, node.GetContractWrite())
	require.NoError(t, err)
	require.True(t, step.Success, step.Error)
	perRun := simulatePerRun(task, nil, skillSepolia, report, skillNow())
	require.NotNil(t, perRun)
	return perRun, report, simulated
}

// perRunTransferConfig is a USDC contract-write node making calls.
func perRunTransferConfig(calls []any) map[string]any {
	return map[string]any{
		"chainId":         skillSepolia,
		"contractAddress": skillUSDC,
		"contractAbi": []any{map[string]any{
			"type": "function", "name": "transfer", "stateMutability": "nonpayable",
			"inputs":  []any{map[string]any{"name": "to", "type": "address"}, map[string]any{"name": "amount", "type": "uint256"}},
			"outputs": []any{map[string]any{"name": "", "type": "bool"}},
		}},
		"methodCalls": calls,
	}
}

// A node's value goes with each of its calls: two deposit() calls at 7 wei
// send 14, in one run and in every run Required sizes.
func TestSimulatePerRunCountsTheValueOfEachCall(t *testing.T) {
	cfg := map[string]any{
		"chainId": skillSepolia, "contractAddress": skillWETH, "value": "7",
		"contractAbi": []any{map[string]any{"type": "function", "name": "deposit", "stateMutability": "payable", "inputs": []any{}, "outputs": []any{}}},
		"methodCalls": []any{
			map[string]any{"methodName": "deposit", "methodParams": []any{}},
			map[string]any{"methodName": "deposit", "methodParams": []any{}},
		},
	}
	perRun, report, simulated := perRunSimulateWrite(t, "deposits", cfg)
	require.Equal(t, 2, simulated)
	require.Equal(t, big.NewInt(14), report.on(skillSepolia).NativeSpend)
	require.NotNil(t, perRun.NativeSpendCap)
	require.Equal(t, "14", perRun.NativeSpendCap.Amount)

	node, err := CreateNodeFromType("contractWrite", cfg, "")
	require.NoError(t, err)
	task := perRunTask(node)
	task.MaxExecution = 12
	need := DeriveWorkflowNeeds(task, nil, SkillSchedule{MaxExecution: 12, Now: skillNow()}, skillSepolia)[skillSepolia]
	require.NotNil(t, need.NativeSpendCap)
	require.Equal(t, "168", need.NativeSpendCap.Amount, "12 runs of two 7-wei calls")
}

// A call whose token the walk can't read can send the same token as a
// fixed call beside it. The node's amount is what it sent, and a node the
// run did not reach leaves the token without one.
func TestSimulatePerRunReadsANodeWithAnUnreadCallFromTheRun(t *testing.T) {
	recipient := "0x0000000000000000000000000000000000000053"
	cfg := perRunTransferConfig([]any{
		map[string]any{"methodName": "transfer", "methodParams": []any{recipient, "7"}},
		map[string]any{"contractAddress": "{{tokenLookup.data}}", "methodName": "transfer", "methodParams": []any{recipient, "13"}},
	})
	perRun, report, simulated := perRunSimulateWrite(t, "pay", cfg)
	require.Equal(t, 2, simulated)
	require.Equal(t, big.NewInt(20), report.on(skillSepolia).TokenSpend[common.HexToAddress(skillUSDC)])
	require.Equal(t, "20", perRunCapOf(perRun, skillUSDC))
	require.Empty(t, perRun.UnsizedTokens)

	node, err := CreateNodeFromType("contractWrite", cfg, "")
	require.NoError(t, err)
	node.Id = "pay"
	notReached := simulatePerRun(perRunTask(node), nil, skillSepolia, &simulationGrantReports{}, skillNow())
	require.Equal(t, "", perRunCapOf(notReached, skillUSDC))
	require.Equal(t, []common.Address{common.HexToAddress(skillUSDC)}, notReached.UnsizedTokens)
}

// A node whose own ID ends in "_iter_0" is not a loop iteration: its send
// counts once.
func TestSimulatePerRunCountsANodeNamedLikeAnIterationOnce(t *testing.T) {
	cfg := perRunTransferConfig([]any{
		map[string]any{"methodName": "transfer", "methodParams": []any{"0x0000000000000000000000000000000000000053", "7"}},
	})
	perRun, _, simulated := perRunSimulateWrite(t, "pay_iter_0", cfg)
	require.Equal(t, 1, simulated)
	require.Equal(t, "7", perRunCapOf(perRun, skillUSDC))
}

// One run's native cap is what the create check charges a budget per run,
// so the run count times it passes that check for those runs.
func TestSimulatePerRunGasMatchesTheCreateCheck(t *testing.T) {
	runner := common.HexToAddress("0x0000000000000000000000000000000000000070")
	payee := common.HexToAddress("0x0000000000000000000000000000000000000071")
	task := perRunTask(perRunEthNode("pay", payee, "10000000000000000"))
	task.MaxExecution = 12
	report := &simulationGrantReports{}
	report.on(skillSepolia).noteNoGrant()
	report.on(skillSepolia).observeRunNative("pay", big.NewInt(10_000_000_000_000_000))

	got := perRunVerdict(t, skillWorkflow(task, runner), runner, 12, report, skillSepolia)
	require.Equal(t, "10000000000000000", perRunEthSent(t, got.PerRun))
	require.NotNil(t, got.PerRun.NativeGasWei)
	require.Equal(t, sepoliaSteadyGas(1, 0), got.PerRun.NativeGasWei.String())

	// The create check on a wallet whose grant is applied: steady gas for
	// every run, no install.
	need := DeriveWorkflowNeeds(task, nil, scheduleFromTask(task, time.Now()), skillSepolia)[skillSepolia]
	require.NotNil(t, need)
	_, _, err := priceWalletNativeGas([]*WorkflowNeed{need}, NativeGrantMaxFee(skillSepolia), true, nil)
	require.NoError(t, err)
	perRunCap, ok := new(big.Int).SetString(got.PerRun.NativeSpendCap.Amount, 10)
	require.True(t, ok)
	require.Equal(t, need.NativeSpendCap.Amount, new(big.Int).Mul(perRunCap, big.NewInt(12)).String())
}

// A network that sponsors gas charges none, so one run's ETH is what it sends.
func TestSimulatePerRunHasNoGasOnASponsoredNetwork(t *testing.T) {
	runner := common.HexToAddress("0x0000000000000000000000000000000000000072")
	payee := common.HexToAddress("0x0000000000000000000000000000000000000073")
	task := perRunTask(perRunEthNode("pay", payee, "7"))
	report := &simulationGrantReports{}
	report.on(skillSepolia).noteNoGrant()
	report.on(skillSepolia).observeRunNative("pay", big.NewInt(7))
	sponsored := func(engine *Engine) {
		engine.smartWalletConfig = &config.SmartWalletConfig{
			ChainID:                  skillSepolia,
			BundlerProvider:          config.BundlerProviderAlchemy,
			AlchemyAPIKey:            "key",
			AlchemyPaymasterPolicyID: "policy",
		}
	}

	got := perRunVerdictOn(t, sponsored, skillWorkflow(task, runner), runner, 1, report, skillSepolia)
	require.NotNil(t, got.PerRun.NativeSpendCap)
	require.Equal(t, "7", got.PerRun.NativeSpendCap.Amount)
	require.Nil(t, got.PerRun.NativeGasWei)
}

// A token run spends gas from the wallet's ETH cap once the budget has
// one, as the create check charges it. Without an ETH cap it is charged
// none.
func TestSimulatePerRunChargesATokenRunsGasToABudgetThatCapsEth(t *testing.T) {
	runner := common.HexToAddress("0x0000000000000000000000000000000000000074")
	withEth, _ := semanticsBudget()
	withEth.Runner = nil
	task := skillWriteTask("pay", "Pay", testTokenAddr.Hex(), transferCalldata(testRouterAddr, big.NewInt(100)), withEth.ChainID, 12, 0, 0)
	report := &simulationGrantReports{}
	report.on(withEth.ChainID).notePolicy(withEth)

	got := perRunVerdict(t, skillWorkflow(task, runner), runner, 12, report, withEth.ChainID)
	require.Equal(t, "100", perRunCapOf(got.PerRun, testTokenAddr.Hex()))
	require.NotNil(t, got.PerRun.NativeGasWei)
	require.Equal(t, "0", perRunEthSent(t, got.PerRun), "the run sends no ETH; its native cap is gas")

	tokensOnly, _ := semanticsBudget()
	tokensOnly.Runner = nil
	tokensOnly.NativeSpendCap = nil
	report = &simulationGrantReports{}
	report.on(tokensOnly.ChainID).notePolicy(tokensOnly)
	got = perRunVerdict(t, skillWorkflow(task, runner), runner, 12, report, tokensOnly.ChainID)
	require.Nil(t, got.PerRun.NativeSpendCap)
	require.Nil(t, got.PerRun.NativeGasWei)
}

func TestSimulatePerRunPricesGasWhenAnotherChainsPolicyIsUnreadable(t *testing.T) {
	const base = int64(8453)
	runner := common.HexToAddress("0x52")
	owner := common.HexToAddress("0x51")
	task := perRunTask(
		perRunCallNode("sepolia", skillUSDC, transferCalldata(testRouterAddr, big.NewInt(7)), skillSepolia),
		perRunCallNode("base", skillWETH, transferCalldata(testRouterAddr, big.NewInt(9)), base),
	)
	report := &simulationGrantReports{}
	report.on(skillSepolia).notePolicy(&model.SessionPolicy{ChainID: skillSepolia, NativeSpendCap: &model.NativeSpendCap{Amount: "100"}})
	got := perRunVerdictOn(t, func(n *Engine) {
		require.NoError(t, n.db.Set(SessionPolicyKey(base, owner, "unreadable"), []byte("invalid")))
	}, skillWorkflow(task, runner), runner, 1, report, skillSepolia)

	require.Equal(t, AuthNoGrant, got.Status)
	require.Contains(t, got.Detail, "unreadable")
	require.Equal(t, base, got.Required.ChainID)
	require.Equal(t, "7", perRunCapOf(got.PerRun, skillUSDC))
	require.NotNil(t, got.PerRun.NativeGasWei)
	require.Equal(t, sepoliaSteadyGas(0, 1), got.PerRun.NativeGasWei.String())
}

func TestSimulatePerRunFlagsUnknownGasWhenItsOwnPolicyIsUnreadable(t *testing.T) {
	runner := common.HexToAddress("0x52")
	owner := common.HexToAddress("0x51")
	task := perRunTask(perRunCallNode("pay", skillUSDC, transferCalldata(testRouterAddr, big.NewInt(7)), skillSepolia))
	got := perRunVerdictOn(t, func(n *Engine) {
		require.NoError(t, n.db.Set(SessionPolicyKey(skillSepolia, owner, "unreadable"), []byte("invalid")))
	}, skillWorkflow(task, runner), runner, 1, nil, skillSepolia)

	require.Equal(t, AuthNoGrant, got.Status)
	require.Contains(t, got.Detail, "unreadable")
	require.Equal(t, "7", perRunCapOf(got.PerRun, skillUSDC))
	require.True(t, got.PerRunNativeUnsized)
	require.Nil(t, got.PerRun.NativeSpendCap)
}

func TestSimulatePerRunMarksNativeCapIncludingGasOverflowUnsized(t *testing.T) {
	runner := common.HexToAddress("0x52")
	task := perRunTask(perRunEthNode("send", testRouterAddr, maxUint256.String()))
	got := perRunVerdict(t, skillWorkflow(task, runner), runner, 1, nil, skillSepolia)
	require.NotNil(t, got.PerRun)
	require.True(t, got.PerRunNativeUnsized)
	require.Nil(t, got.PerRun.NativeSpendCap)
	require.Nil(t, got.PerRun.NativeGasWei)
}

func TestSimulatePerRunSnapshotsCallDataAndValue(t *testing.T) {
	report := &simulationGrantReports{}
	value := big.NewInt(7)
	data := common.FromHex(transferCalldata(testRouterAddr, big.NewInt(13)))
	report.on(skillSepolia).observeCalls("pay", []PlannedCall{{Target: testTokenAddr, Calldata: data, Value: value}})
	value.SetInt64(0)
	clear(data)
	sends := report.on(skillSepolia).runSends()
	require.Len(t, sends, 1)
	amounts := sendAmounts(sends[0])
	require.Equal(t, big.NewInt(7), amounts[nodeAsset{node: "pay", native: true}])
	require.Equal(t, big.NewInt(13), amounts[nodeAsset{node: "pay", token: testTokenAddr}])
}
