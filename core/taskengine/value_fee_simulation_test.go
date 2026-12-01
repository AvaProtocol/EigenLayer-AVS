package taskengine

import (
	"testing"

	"github.com/AvaProtocol/EigenLayer-AVS/core/config"
	"github.com/AvaProtocol/EigenLayer-AVS/core/testutil"
	"github.com/AvaProtocol/EigenLayer-AVS/model"
	avsproto "github.com/AvaProtocol/EigenLayer-AVS/protobuf"
	"github.com/AvaProtocol/EigenLayer-AVS/storage"
	"github.com/ethereum/go-ethereum/common"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

// TestSimulateTask_ValueFeeMatchesWorkflowDefinition is a regression test for
// the simulation/production fee divergence: a workflow whose loop runs a
// contractWrite was being classified as "no on-chain execution nodes" during
// SimulateTask (because Tenderly-backed loop steps record no real gas), while
// the same workflow in production reported Tier 1 / 0.03%. The classifier now
// reads from the workflow definition (task.Nodes), so simulation and production
// must agree.
//
// This test asserts the engine-level path: SimulateTask -> buildValueFee.
func TestSimulateTask_ValueFeeMatchesWorkflowDefinition(t *testing.T) {
	trigger := &avsproto.TaskTrigger{
		Id:   "trigger1",
		Name: "manualTrigger",
		Type: avsproto.TriggerType_TRIGGER_TYPE_MANUAL,
		TriggerType: &avsproto.TaskTrigger_Manual{
			Manual: &avsproto.ManualTrigger{
				Config: &avsproto.ManualTrigger_Config{
					Lang: avsproto.Lang_LANG_JSON,
					Data: func() *structpb.Value {
						data, _ := structpb.NewValue(map[string]interface{}{"value": "1500000"})
						return data
					}(),
				},
			},
		},
	}

	// Revenue-splitter shape: customCode produces an array of recipients,
	// loop iterates and contractWrite-transfers to each.
	splitNode := &avsproto.TaskNode{
		Id:   "split1",
		Name: "split1",
		Type: avsproto.NodeType_NODE_TYPE_CUSTOM_CODE,
		TaskType: &avsproto.TaskNode_CustomCode{
			CustomCode: &avsproto.CustomCodeNode{
				Config: &avsproto.CustomCodeNode_Config{
					Source: `return [
						{ recipient: "0x804e49e8C4eDb560AE7c48B554f6d2e27Bb81557", amount: "200000" },
						{ recipient: "0xfE66125343Aabda4A330DA667431eC1Acb7BbDA9", amount: "450000" }
					];`,
				},
			},
		},
	}

	loopNode := &avsproto.TaskNode{
		Id:   "loop1",
		Name: "loop1",
		Type: avsproto.NodeType_NODE_TYPE_LOOP,
		TaskType: &avsproto.TaskNode_Loop{
			Loop: &avsproto.LoopNode{
				Config: &avsproto.LoopNode_Config{
					InputVariable: "{{split1.data}}",
					IterVal:       "value",
					IterKey:       "index",
				},
				Runner: &avsproto.LoopNode_ContractWrite{
					ContractWrite: &avsproto.ContractWriteNode{
						Config: &avsproto.ContractWriteNode_Config{
							ContractAddress: "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238",
							ContractAbi: func() []*structpb.Value {
								v, _ := structpb.NewValue(map[string]interface{}{
									"name": "transfer", "type": "function", "stateMutability": "nonpayable",
									"inputs": []interface{}{
										map[string]interface{}{"name": "to", "type": "address"},
										map[string]interface{}{"name": "amount", "type": "uint256"},
									},
									"outputs": []interface{}{map[string]interface{}{"name": "", "type": "bool"}},
								})
								return []*structpb.Value{v}
							}(),
							MethodCalls: []*avsproto.ContractWriteNode_MethodCall{
								{
									MethodName:   "transfer",
									MethodParams: []string{"{{value.recipient}}", "{{value.amount}}"},
								},
							},
						},
					},
				},
			},
		},
	}

	nodes := []*avsproto.TaskNode{splitNode, loopNode}
	edges := []*avsproto.TaskEdge{
		{Id: "e1", Source: "trigger1", Target: "split1"},
		{Id: "e2", Source: "split1", Target: "loop1"},
	}

	db := testutil.TestMustDB()
	defer storage.Destroy(db.(*storage.BadgerStorage))

	engine := deployCheckEngine(db)
	engine.config.FeeRates = &config.FeeRatesConfig{Tier1FeePercentage: 0.10}
	engine.logger = testutil.GetLogger()
	user := testutil.TestUser1()

	execution, err := engine.SimulateWorkflow(user, trigger, nodes, edges, map[string]interface{}{
		"settings": map[string]interface{}{
			"name":   "Revenue Splitter Fee Test",
			"runner": "0x6cF121b8783Ae78A30A46DD4Ae1609E436422C26",
		},
	})
	require.NoError(t, err)
	require.NotNil(t, execution)
	require.NotNil(t, execution.ValueFee, "ValueFee must be populated by SimulateTask")

	// The classifier must look at the workflow definition, not at runtime gas.
	// Even though the loop runs under simulation (no real gas metered), the
	// presence of a contractWrite runner means this workflow IS on-chain in
	// production and matches the default on-chain rule.
	assert.Equal(t, avsproto.ExecutionTier_EXECUTION_TIER_1, execution.ValueFee.Tier,
		"loop(contractWrite) workflow must be Tier 1 in simulation, matching production")
	assert.Equal(t, "0", execution.ValueFee.Fee.Amount)
	require.NotNil(t, execution.ValueFee.Enabled)
	assert.False(t, execution.ValueFee.GetEnabled())
	assert.Equal(t, "0", execution.ValueFee.GetChargeAmount().GetAmount())
	assert.Equal(t, "default_on_chain_execution", execution.ValueFee.GetMatchedRule())
	assert.Equal(t, "PERCENTAGE", execution.ValueFee.Fee.Unit)
	assert.NotEqual(t, "Workflow has no on-chain execution nodes", execution.ValueFee.Reason,
		"must not report off-chain reason for a workflow whose loop runs contractWrite")
}

// TestSimulateTask_ValueFeeOffChainOnly is the negative case: a workflow with
// no on-chain nodes must classify as UNSPECIFIED / 0% in simulation.
func TestSimulateTask_ValueFeeOffChainOnly(t *testing.T) {
	trigger := &avsproto.TaskTrigger{
		Id:   "trigger1",
		Name: "manualTrigger",
		Type: avsproto.TriggerType_TRIGGER_TYPE_MANUAL,
		TriggerType: &avsproto.TaskTrigger_Manual{
			Manual: &avsproto.ManualTrigger{
				Config: &avsproto.ManualTrigger_Config{
					Lang: avsproto.Lang_LANG_JSON,
					Data: func() *structpb.Value {
						data, _ := structpb.NewValue(map[string]interface{}{"x": 1})
						return data
					}(),
				},
			},
		},
	}

	nodes := []*avsproto.TaskNode{
		{
			Id:   "code1",
			Name: "code1",
			Type: avsproto.NodeType_NODE_TYPE_CUSTOM_CODE,
			TaskType: &avsproto.TaskNode_CustomCode{
				CustomCode: &avsproto.CustomCodeNode{
					Config: &avsproto.CustomCodeNode_Config{Source: "return { ok: true };"},
				},
			},
		},
	}
	edges := []*avsproto.TaskEdge{{Id: "e1", Source: "trigger1", Target: "code1"}}

	db := testutil.TestMustDB()
	defer storage.Destroy(db.(*storage.BadgerStorage))

	engine := deployCheckEngine(db)
	engine.logger = testutil.GetLogger()
	user := testutil.TestUser1()

	execution, err := engine.SimulateWorkflow(user, trigger, nodes, edges, map[string]interface{}{
		"settings": map[string]interface{}{"name": "Off-chain only", "runner": user.SmartAccountAddress.Hex()},
	})
	require.NoError(t, err)
	require.NotNil(t, execution.ValueFee)
	assert.Equal(t, avsproto.ExecutionTier_EXECUTION_TIER_UNSPECIFIED, execution.ValueFee.Tier)
	assert.Equal(t, "0", execution.ValueFee.Fee.Amount)
}

func TestValueFeeExecutorWithConfiguredTierRate(t *testing.T) {
	db := testutil.TestMustDB()
	t.Cleanup(func() { storage.Destroy(db.(*storage.BadgerStorage)) })
	engine := deployCheckEngine(db)
	engine.logger = testutil.GetLogger()
	engine.config.FeeRates = config.GetDefaultFeeRatesConfig()
	engine.config.FeeRates.Tier1FeePercentage = 0.10
	executor := NewExecutor(engine.smartWalletConfig, db, engine.logger, engine, &mockPriceService{})
	owner, wallet := common.HexToAddress("0x51"), common.HexToAddress("0x52")
	storeWalletFixture(db, skillSepolia, owner, &model.SmartWallet{Address: &wallet})

	// The definition qualifies for Tier 1. The empty loop submits zero transactions.
	task := manualCustomCodeTask(owner.Hex(), wallet.Hex(), "fee-test")
	task.Nodes[0].GetCustomCode().Config.Source = "return []"
	loop := loopTransferNode("transfers", "{{testNode.data}}", "row", skillUSDC, wallet.Hex(), "7")
	loop.Id, loop.Type = "transfers", avsproto.NodeType_NODE_TYPE_LOOP
	task.Nodes = append(task.Nodes, loop)
	task.Edges = append(task.Edges, &avsproto.TaskEdge{Id: "edge2", Source: "node1", Target: loop.Id})
	run, err := executor.RunTask(task, &QueueExecutionData{
		TriggerType: avsproto.TriggerType_TRIGGER_TYPE_MANUAL, ExecutionID: ulid.Make().String(),
	})
	require.NoError(t, err)
	require.Equal(t, avsproto.ExecutionStatus_EXECUTION_STATUS_SUCCESS, run.GetStatus(), run.GetError())
	fee := run.GetValueFee()
	require.NotNil(t, fee)
	require.NotNil(t, fee.Enabled)
	assert.False(t, fee.GetEnabled())
	assert.Equal(t, avsproto.ExecutionTier_EXECUTION_TIER_1, fee.GetTier())
	assert.Equal(t, "0", fee.GetFee().GetAmount())
	assert.Equal(t, "0", fee.GetChargeAmount().GetAmount())
	balance, err := executor.feeLedger.GetOutstandingBalance(skillSepolia, owner)
	require.NoError(t, err)
	assert.Zero(t, balance.Sign())
}
