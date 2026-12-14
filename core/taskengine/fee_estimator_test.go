package taskengine

import (
	"context"
	"fmt"
	"math/big"
	"testing"

	"github.com/AvaProtocol/EigenLayer-AVS/core/config"
	"github.com/AvaProtocol/EigenLayer-AVS/core/services"
	"github.com/AvaProtocol/EigenLayer-AVS/core/testutil"
	avsproto "github.com/AvaProtocol/EigenLayer-AVS/protobuf"
	sdklogging "github.com/Layr-Labs/eigensdk-go/logging"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type mockPriceService struct{}

func (mock *mockPriceService) GetNativeTokenPriceUSD(chainID int64) (*big.Float, error) {
	switch chainID {
	case 11155111:
		return big.NewFloat(2500.0), nil
	default:
		return big.NewFloat(2000.0), nil
	}
}

func (mock *mockPriceService) GetNativeTokenSymbol(chainID int64) string {
	return "ETH"
}

func (mock *mockPriceService) GetERC20PriceUSD(chainID int64, contractAddress string) (*big.Float, error) {
	// Test mock — no ERC20 price lookups needed for fee-estimator tests.
	return nil, fmt.Errorf("ERC20 price lookup not supported in tests")
}

func (mock *mockPriceService) HasLiveNativeUsdPrice(chainID int64) bool {
	return services.NativeUsdPriceIsLive(chainID)
}

func TestNativeUsdPriceIsGuaranteedMissing(t *testing.T) {
	ps := &mockPriceService{}
	if nativeUsdPriceIsGuaranteedMissing(ps, 1) {
		t.Error("ETH must not fail closed")
	}
	if nativeUsdPriceIsGuaranteedMissing(ps, 56) {
		t.Error("BNB has Moralis; outage stay fail-open")
	}
	if nativeUsdPriceIsGuaranteedMissing(ps, 137) {
		t.Error("Polygon has Moralis; outage stay fail-open")
	}
	if !nativeUsdPriceIsGuaranteedMissing(ps, 999) {
		t.Error("Hyperliquid HYPE has no price source; must fail closed")
	}
	if nativeUsdPriceIsGuaranteedMissing(nil, 1) {
		t.Error("nil price service must still treat ETH as priceable")
	}
	if !nativeUsdPriceIsGuaranteedMissing(nil, 999) {
		t.Error("nil price service must still fail closed for HYPE")
	}
}

func TestFeeEstimator_ChainIDDetection(t *testing.T) {
	logger, err := sdklogging.NewZapLogger(sdklogging.Development)
	require.NoError(t, err)

	smartWalletConfig := testutil.GetTestSmartWalletConfig()
	ethClient := testutil.GetRpcClient()
	defer ethClient.Close()

	feeEstimator := NewFeeEstimator(logger, ethClient, nil, smartWalletConfig, &mockPriceService{})

	assert.Equal(t, int64(0), feeEstimator.chainID)

	ctx := context.Background()
	detectedChainID, err := feeEstimator.getChainID(ctx)
	require.NoError(t, err)
	assert.True(t, detectedChainID > 0)
	assert.Equal(t, detectedChainID, feeEstimator.chainID)
}

func TestClassifyWorkflowValue_OnChainDetection(t *testing.T) {
	logger, _ := sdklogging.NewZapLogger(sdklogging.Development)
	fe := &FeeEstimator{logger: logger, feeRates: getDefaultFeeRates()}

	// Direct on-chain nodes → Tier 1
	resp := fe.classifyWorkflowValue(&avsproto.EstimateFeesReq{
		Nodes: []*avsproto.TaskNode{
			{TaskType: &avsproto.TaskNode_EthTransfer{EthTransfer: &avsproto.ETHTransferNode{}}},
		},
	})
	assert.Equal(t, avsproto.ExecutionTier_EXECUTION_TIER_1, resp.Tier, "ETHTransfer should be on-chain")

	resp = fe.classifyWorkflowValue(&avsproto.EstimateFeesReq{
		Nodes: []*avsproto.TaskNode{
			{TaskType: &avsproto.TaskNode_ContractWrite{ContractWrite: &avsproto.ContractWriteNode{}}},
		},
	})
	assert.Equal(t, avsproto.ExecutionTier_EXECUTION_TIER_1, resp.Tier, "ContractWrite should be on-chain")

	// Loop with on-chain inner runner → Tier 1
	resp = fe.classifyWorkflowValue(&avsproto.EstimateFeesReq{
		Nodes: []*avsproto.TaskNode{
			{TaskType: &avsproto.TaskNode_Loop{Loop: &avsproto.LoopNode{
				Runner: &avsproto.LoopNode_ContractWrite{ContractWrite: &avsproto.ContractWriteNode{}},
			}}},
		},
	})
	assert.Equal(t, avsproto.ExecutionTier_EXECUTION_TIER_1, resp.Tier, "Loop with ContractWrite runner should be on-chain")

	// Loop with off-chain inner runner → UNSPECIFIED
	resp = fe.classifyWorkflowValue(&avsproto.EstimateFeesReq{
		Nodes: []*avsproto.TaskNode{
			{TaskType: &avsproto.TaskNode_Loop{Loop: &avsproto.LoopNode{
				Runner: &avsproto.LoopNode_CustomCode{CustomCode: &avsproto.CustomCodeNode{}},
			}}},
		},
	})
	assert.Equal(t, avsproto.ExecutionTier_EXECUTION_TIER_UNSPECIFIED, resp.Tier, "Loop with CustomCode runner should not be on-chain")

	// Loop with no runner set → UNSPECIFIED
	resp = fe.classifyWorkflowValue(&avsproto.EstimateFeesReq{
		Nodes: []*avsproto.TaskNode{
			{TaskType: &avsproto.TaskNode_Loop{Loop: &avsproto.LoopNode{}}},
		},
	})
	assert.Equal(t, avsproto.ExecutionTier_EXECUTION_TIER_UNSPECIFIED, resp.Tier, "Loop with no runner should not be on-chain")

	// Pure off-chain nodes → UNSPECIFIED
	resp = fe.classifyWorkflowValue(&avsproto.EstimateFeesReq{
		Nodes: []*avsproto.TaskNode{
			{TaskType: &avsproto.TaskNode_ContractRead{ContractRead: &avsproto.ContractReadNode{}}},
			{TaskType: &avsproto.TaskNode_RestApi{RestApi: &avsproto.RestAPINode{}}},
		},
	})
	assert.Equal(t, avsproto.ExecutionTier_EXECUTION_TIER_UNSPECIFIED, resp.Tier, "Off-chain only workflow should be UNSPECIFIED")

	// Empty node → UNSPECIFIED
	resp = fe.classifyWorkflowValue(&avsproto.EstimateFeesReq{
		Nodes: []*avsproto.TaskNode{{}},
	})
	assert.Equal(t, avsproto.ExecutionTier_EXECUTION_TIER_UNSPECIFIED, resp.Tier, "Empty node should be UNSPECIFIED")
}

// TestBuildValueFee_ClassifiesByDefinitionNotGas asserts that the post-execution
// value-fee classifier looks at the workflow definition (task.Nodes), not at
// runtime gas presence in the execution logs. Without this, simulation runs
// (Tenderly, no real gas) get classified as "no on-chain execution nodes" while
// production runs of the same workflow get Tier 1, causing fee divergence.
func TestBuildValueFee_ClassifiesByDefinitionNotGas(t *testing.T) {
	// Revenue-splitter shape: customCode (split) -> loop(contractWrite).
	// In simulation the loop step has no TotalGasCost, but it must still be
	// classified as on-chain because the workflow definition says so.
	splitterNodes := []*avsproto.TaskNode{
		{TaskType: &avsproto.TaskNode_CustomCode{CustomCode: &avsproto.CustomCodeNode{}}},
		{TaskType: &avsproto.TaskNode_Loop{Loop: &avsproto.LoopNode{
			Runner: &avsproto.LoopNode_ContractWrite{ContractWrite: &avsproto.ContractWriteNode{}},
		}}},
	}

	vf := buildValueFee(splitterNodes)
	require.NotNil(t, vf)
	assert.Equal(t, avsproto.ExecutionTier_EXECUTION_TIER_1, vf.Tier,
		"loop(contractWrite) workflow must be Tier 1 even when simulation reports zero gas")
	require.NotNil(t, vf.Enabled)
	assert.False(t, vf.GetEnabled())
	assert.Equal(t, "default_on_chain_execution", vf.MatchedRule)
	require.NotNil(t, vf.ChargeAmount)
	assert.Equal(t, "0", vf.ChargeAmount.Amount)
	assert.Equal(t, "WEI", vf.ChargeAmount.Unit)
	assert.Equal(t, "0", vf.Fee.Amount)
	assert.Equal(t, "PERCENTAGE", vf.Fee.Unit)

	// Pure off-chain workflow stays UNSPECIFIED / 0%.
	offChainNodes := []*avsproto.TaskNode{
		{TaskType: &avsproto.TaskNode_CustomCode{CustomCode: &avsproto.CustomCodeNode{}}},
		{TaskType: &avsproto.TaskNode_RestApi{RestApi: &avsproto.RestAPINode{}}},
	}
	vfOff := buildValueFee(offChainNodes)
	assert.Equal(t, avsproto.ExecutionTier_EXECUTION_TIER_UNSPECIFIED, vfOff.Tier)
	assert.Equal(t, "0", vfOff.Fee.Amount)
	assert.Equal(t, "no_on_chain_execution", vfOff.MatchedRule)

	// Direct contractWrite (no loop) classifies as on-chain.
	directNodes := []*avsproto.TaskNode{
		{TaskType: &avsproto.TaskNode_ContractWrite{ContractWrite: &avsproto.ContractWriteNode{}}},
	}
	vfDirect := buildValueFee(directNodes)
	assert.Equal(t, avsproto.ExecutionTier_EXECUTION_TIER_1, vfDirect.Tier)
}

func TestDefaultFeeRates(t *testing.T) {
	rates := getDefaultFeeRates()

	assert.Equal(t, 0.02, rates.ExecutionFeeUSD)
	assert.Equal(t, 0.03, rates.Tier1FeePercentage)
	assert.Equal(t, 0.09, rates.Tier2FeePercentage)
	assert.Equal(t, 0.18, rates.Tier3FeePercentage)
}

func TestConvertFeeRatesConfig(t *testing.T) {
	t.Run("nil config returns defaults", func(t *testing.T) {
		rates := convertFeeRatesConfig(nil)
		defaults := getDefaultFeeRates()
		assert.Equal(t, defaults, rates)
	})

	t.Run("custom config is applied", func(t *testing.T) {
		customConfig := &config.FeeRatesConfig{
			ExecutionFeeUSD:    0.05,
			Tier1FeePercentage: 0.10,
			Tier2FeePercentage: 0.20,
			Tier3FeePercentage: 0.50,
		}
		rates := convertFeeRatesConfig(customConfig)
		assert.Equal(t, 0.05, rates.ExecutionFeeUSD)
		assert.Equal(t, 0.10, rates.Tier1FeePercentage)
	})
}

func TestClassifyWorkflowValue_WithOnChainNodes(t *testing.T) {
	feeEstimator := &FeeEstimator{}

	req := &avsproto.EstimateFeesReq{
		Nodes: []*avsproto.TaskNode{
			{Id: "read1", TaskType: &avsproto.TaskNode_ContractRead{ContractRead: &avsproto.ContractReadNode{}}},
			{Id: "write1", TaskType: &avsproto.TaskNode_ContractWrite{ContractWrite: &avsproto.ContractWriteNode{}}},
		},
	}

	valueFee := feeEstimator.classifyWorkflowValue(req)

	assert.Equal(t, avsproto.ExecutionTier_EXECUTION_TIER_1, valueFee.Tier)
	require.NotNil(t, valueFee.Fee)
	assert.Equal(t, "0", valueFee.Fee.Amount)
	assert.Equal(t, "PERCENTAGE", valueFee.Fee.Unit)
	assert.Equal(t, "input_token_value", valueFee.ValueBase)
	assert.Equal(t, ClassificationMethodRuleBased, valueFee.ClassificationMethod)
	assert.Equal(t, float32(1.0), valueFee.Confidence)
}

func TestClassifyWorkflowValue_NoOnChainNodes(t *testing.T) {
	feeEstimator := &FeeEstimator{}

	req := &avsproto.EstimateFeesReq{
		Nodes: []*avsproto.TaskNode{
			{Id: "read1", TaskType: &avsproto.TaskNode_ContractRead{ContractRead: &avsproto.ContractReadNode{}}},
			{Id: "branch1", TaskType: &avsproto.TaskNode_Branch{Branch: &avsproto.BranchNode{}}},
		},
	}

	valueFee := feeEstimator.classifyWorkflowValue(req)

	assert.Equal(t, avsproto.ExecutionTier_EXECUTION_TIER_UNSPECIFIED, valueFee.Tier)
	assert.Equal(t, "0", valueFee.Fee.Amount)
	assert.Equal(t, "", valueFee.ValueBase)
}

func TestEstimateCOGS_MixedNodes(t *testing.T) {
	logger, err := sdklogging.NewZapLogger(sdklogging.Development)
	require.NoError(t, err)

	smartWalletConfig := testutil.GetTestSmartWalletConfig()
	ethClient := testutil.GetRpcClient()
	defer ethClient.Close()

	feeEstimator := NewFeeEstimator(logger, ethClient, nil, smartWalletConfig, &mockPriceService{})

	req := &avsproto.EstimateFeesReq{
		Nodes: []*avsproto.TaskNode{
			{Id: "read1", TaskType: &avsproto.TaskNode_ContractRead{ContractRead: &avsproto.ContractReadNode{}}},
			{Id: "branch1", TaskType: &avsproto.TaskNode_Branch{Branch: &avsproto.BranchNode{}}},
			{Id: "write1", TaskType: &avsproto.TaskNode_ContractWrite{ContractWrite: &avsproto.ContractWriteNode{}}},
			{Id: "transfer1", TaskType: &avsproto.TaskNode_EthTransfer{EthTransfer: &avsproto.ETHTransferNode{}}},
		},
	}

	_, err = feeEstimator.getChainID(context.Background())
	require.NoError(t, err)

	runnerAddr := testutil.GetTestSmartWalletConfig().ControllerAddress
	cogs, err := feeEstimator.estimateCOGS(context.Background(), req, runnerAddr)
	require.NoError(t, err)

	// Only on-chain nodes should have COGS entries
	assert.Len(t, cogs, 2)
	assert.Equal(t, "write1", cogs[0].NodeId)
	assert.Equal(t, "gas", cogs[0].CostType)
	assert.Equal(t, "WEI", cogs[0].Fee.Unit)
	assert.Equal(t, "transfer1", cogs[1].NodeId)

	// Fee amount should be a non-zero WEI string
	weiAmount, ok := new(big.Int).SetString(cogs[0].Fee.Amount, 10)
	assert.True(t, ok)
	assert.True(t, weiAmount.Cmp(big.NewInt(0)) > 0)
}

func TestEstimateCOGS_NoOnChainNodes(t *testing.T) {
	logger, err := sdklogging.NewZapLogger(sdklogging.Development)
	require.NoError(t, err)

	smartWalletConfig := testutil.GetTestSmartWalletConfig()
	ethClient := testutil.GetRpcClient()
	defer ethClient.Close()

	feeEstimator := NewFeeEstimator(logger, ethClient, nil, smartWalletConfig, &mockPriceService{})

	req := &avsproto.EstimateFeesReq{
		Nodes: []*avsproto.TaskNode{
			{Id: "read1", TaskType: &avsproto.TaskNode_ContractRead{ContractRead: &avsproto.ContractReadNode{}}},
			{Id: "api1", TaskType: &avsproto.TaskNode_RestApi{RestApi: &avsproto.RestAPINode{}}},
		},
	}

	_, err = feeEstimator.getChainID(context.Background())
	require.NoError(t, err)

	runnerAddr := testutil.GetTestSmartWalletConfig().ControllerAddress
	cogs, err := feeEstimator.estimateCOGS(context.Background(), req, runnerAddr)
	require.NoError(t, err)

	assert.Len(t, cogs, 0, "Non on-chain nodes should produce no COGS")
}

func TestCustomConfig_AffectsAllFees(t *testing.T) {
	logger, err := sdklogging.NewZapLogger(sdklogging.Development)
	require.NoError(t, err)

	customConfig := &config.FeeRatesConfig{
		ExecutionFeeUSD:    0.05,
		Tier1FeePercentage: 0.10,
		Tier2FeePercentage: 0.20,
		Tier3FeePercentage: 0.50,
	}

	feeEstimator := NewFeeEstimatorWithConfig(logger, nil, nil, nil, &mockPriceService{}, customConfig)

	// Verify execution fee uses custom rate
	assert.Equal(t, 0.05, feeEstimator.feeRates.ExecutionFeeUSD)

	// A configured tier rate alone does not enable collection.
	req := &avsproto.EstimateFeesReq{
		Nodes: []*avsproto.TaskNode{
			{Id: "w1", TaskType: &avsproto.TaskNode_ContractWrite{ContractWrite: &avsproto.ContractWriteNode{}}},
		},
	}
	valueFee := feeEstimator.classifyWorkflowValue(req)
	assert.Equal(t, "0", valueFee.Fee.Amount, "a configured tier rate cannot enable billing")
}

type estimateFeeTestChain struct{ stubCreationChainReader }

func (estimateFeeTestChain) ChainID(context.Context) (int64, error) { return skillSepolia, nil }
func (estimateFeeTestChain) CodeAt(context.Context, common.Address) ([]byte, error) {
	return []byte{1}, nil
}

func TestEstimateFees_ExplicitZeroExecutionFee(t *testing.T) {
	log, err := sdklogging.NewZapLogger(sdklogging.Development)
	require.NoError(t, err)
	chain := &estimateFeeTestChain{stubCreationChainReader{gasPrice: big.NewInt(1)}}
	rates := config.GetDefaultFeeRatesConfig()
	rates.ExecutionFeeUSD = 0
	estimator := NewFeeEstimatorWithChainReader(log, chain, nil, nil, nil, rates)

	quote, err := estimator.EstimateFees(context.Background(), &avsproto.EstimateFeesReq{
		Runner:  common.HexToAddress("0x01").Hex(),
		Trigger: &avsproto.TaskTrigger{Type: avsproto.TriggerType_TRIGGER_TYPE_MANUAL},
		Nodes: []*avsproto.TaskNode{
			{Id: "write", TaskType: &avsproto.TaskNode_ContractWrite{ContractWrite: &avsproto.ContractWriteNode{}}},
		},
	})
	require.NoError(t, err)
	require.True(t, quote.Success, quote.Error)
	require.Equal(t, "0.000000", quote.GetExecutionFee().GetAmount())
	require.Equal(t, "USD", quote.GetExecutionFee().GetUnit())
}

func TestEstimateFeesResp_Format(t *testing.T) {
	logger, err := sdklogging.NewZapLogger(sdklogging.Development)
	require.NoError(t, err)

	chain := &estimateFeeTestChain{stubCreationChainReader{gasPrice: big.NewInt(1000000000)}}
	feeEstimator := NewFeeEstimatorWithChainReader(logger, chain, nil, nil, &mockPriceService{}, nil)

	req := &avsproto.EstimateFeesReq{
		Trigger: &avsproto.TaskTrigger{Type: avsproto.TriggerType_TRIGGER_TYPE_MANUAL},
		Nodes: []*avsproto.TaskNode{
			{Id: "read1", TaskType: &avsproto.TaskNode_ContractRead{ContractRead: &avsproto.ContractReadNode{}}},
			{Id: "write1", TaskType: &avsproto.TaskNode_ContractWrite{ContractWrite: &avsproto.ContractWriteNode{}}},
		},
		Runner:       "0x0000000000000000000000000000000000000001",
		CreatedAt:    1000000,
		ExpireAt:     2000000,
		MaxExecution: 1,
	}

	resp, err := feeEstimator.EstimateFees(context.Background(), req)
	require.NoError(t, err)
	assert.True(t, resp.Success)

	// execution_fee is Fee{amount, unit}
	require.NotNil(t, resp.ExecutionFee)
	assert.Equal(t, "USD", resp.ExecutionFee.Unit)
	assert.Equal(t, "0.020000", resp.ExecutionFee.Amount)

	// native_token is set
	require.NotNil(t, resp.NativeToken)
	assert.Equal(t, "ETH", resp.NativeToken.Symbol)
	assert.Equal(t, int32(18), resp.NativeToken.Decimals)

	// cogs entries use Fee{amount: WEI}
	// May include wallet_creation COGS if runner address doesn't exist on-chain
	assert.GreaterOrEqual(t, len(resp.Cogs), 1, "Should have at least contract_write COGS")

	// Find the contract_write COGS entry
	var writeCogs *avsproto.NodeCOGS
	for _, cogsEntry := range resp.Cogs {
		if cogsEntry.NodeId == "write1" {
			writeCogs = cogsEntry
			break
		}
	}
	require.NotNil(t, writeCogs, "Should have COGS for write1")
	assert.Equal(t, "gas", writeCogs.CostType)
	assert.Equal(t, "WEI", writeCogs.Fee.Unit)

	// value_fee uses Fee{amount: PERCENTAGE}
	require.NotNil(t, resp.ValueFee)
	assert.Equal(t, "PERCENTAGE", resp.ValueFee.Fee.Unit)
	assert.Equal(t, "0", resp.ValueFee.Fee.Amount)
	assert.Equal(t, "input_token_value", resp.ValueFee.ValueBase)
	require.NotNil(t, resp.ValueFee.Enabled)
	assert.False(t, resp.ValueFee.GetEnabled())
	assert.Equal(t, "0", resp.ValueFee.GetChargeAmount().GetAmount())
	assert.Equal(t, "default_on_chain_execution", resp.ValueFee.GetMatchedRule())

	// discounts is empty array (not nil)
	assert.NotNil(t, resp.Discounts)
	assert.Len(t, resp.Discounts, 0)

	// pricing_model set
	assert.Equal(t, "v1", resp.PricingModel)

	// chain_id set
	assert.NotEmpty(t, resp.ChainId)
}
