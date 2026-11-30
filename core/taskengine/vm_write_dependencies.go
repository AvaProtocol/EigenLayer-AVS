package taskengine

import (
	"fmt"
	"strings"
	"time"

	avsproto "github.com/AvaProtocol/EigenLayer-AVS/protobuf"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

// isWorkflowWrite includes loop runners: a failed transfer in a loop is also
// a failed prerequisite of writes downstream of that loop. Loop iterations
// themselves keep their existing sequencing; graph edges define dependencies.
func isWorkflowWrite(node *avsproto.TaskNode) bool {
	if node == nil {
		return false
	}
	if node.GetContractWrite() != nil || node.GetEthTransfer() != nil {
		return true
	}
	loop := node.GetLoop()
	return loop != nil && (loop.GetContractWrite() != nil || loop.GetEthTransfer() != nil)
}

// failedWritePrerequisite walks graph ancestry, rather than just the immediate
// parent: a read or code node between approve and supply cannot erase a failed
// approval. Only completed writes with a failed/unresolved outcome block a
// write. Unselected branch paths and independent siblings have no effect.
// Return a copy because confirmation metadata can be updated under the VM lock.
func (v *VM) failedWritePrerequisite(nodeID string) *avsproto.Execution_Step {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.task == nil || v.task.Task == nil {
		return nil
	}
	parents := make(map[string][]string)
	for _, edge := range v.task.Edges {
		// A branch condition is a conceptual output of its real branch node.
		source := strings.SplitN(edge.Source, ".", 2)[0]
		parents[edge.Target] = append(parents[edge.Target], source)
	}
	ancestors := make(map[string]bool)
	queue := append([]string(nil), parents[nodeID]...)
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if id == nodeID || ancestors[id] {
			continue
		}
		ancestors[id] = true
		queue = append(queue, parents[id]...)
	}
	// Execution order keeps the original failed prerequisite as the reason,
	// rather than a later write skipped because of that same failure.
	for _, step := range v.ExecutionLogs {
		if step == nil || !ancestors[step.Id] || !isWorkflowWrite(v.TaskNodes[step.Id]) {
			continue
		}
		if !step.Success || step.Error != "" || shouldWaitForContractWriteConfirmation(step, false) || pendingETHTransfer(step) {
			return proto.Clone(step).(*avsproto.Execution_Step)
		}
	}
	return nil
}

// loopHasNothingToSubmit reports a write loop whose list resolves to no items.
// It submits nothing, so a failed earlier write has nothing to block: the loop
// runs with no iterations and succeeds, as it does after a successful write.
// Recorded as a skipped write, a token-only Sweep's ETH loop (an empty
// `ethSends`) told the report a send wasn't tried after the token loop failed
// (found live on Sepolia, 2026-11-25). A list that doesn't resolve to an array
// keeps the skip: what it would have sent is unknown.
func (v *VM) loopHasNothingToSubmit(node *avsproto.TaskNode) bool {
	loop := node.GetLoop()
	if loop == nil || loop.GetConfig() == nil {
		return false
	}
	items, _, err := resolveLoopInputVariable(v, loop.GetConfig().GetInputVariable())
	return err == nil && len(items) == 0
}

// unresolvedEarlierWrite returns a logged write on chain whose operation may
// still be pending, after reconciling each such write once. A MAX transfer
// reads the wallet's balance, and a pending operation has not paid its
// prefund or moved its value yet, so a balance read before it is included
// would overstate what the wallet can send. reconciledWritePrerequisite
// already holds a write behind its graph ancestors; this also covers earlier
// writes on other paths. A chain of 0 on either side matches every chain.
func (v *VM) unresolvedEarlierWrite(chain int64) *avsproto.Execution_Step {
	checked := map[string]bool{}
	for {
		pending := v.firstUnresolvedWrite(chain)
		if pending == nil || checked[pending.Id] || v.IsSimulation {
			return pending
		}
		checked[pending.Id] = true
		v.reconcileLoggedWriteOnce(pending.Id)
		// Scan the canonical logs again: the lookup may have resolved it.
	}
}

func (v *VM) firstUnresolvedWrite(chain int64) *avsproto.Execution_Step {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, step := range v.ExecutionLogs {
		if step == nil {
			continue
		}
		node := v.TaskNodes[step.Id]
		if !isWorkflowWrite(node) {
			continue
		}
		if stepChain := workflowWriteChainID(node); chain > 0 && stepChain > 0 && stepChain != chain {
			continue
		}
		if shouldWaitForContractWriteConfirmation(step, false) || pendingETHTransfer(step) ||
			step.ErrorCode == avsproto.ErrorCode_USER_OP_CONFIRMATION_UNRESOLVED {
			return proto.Clone(step).(*avsproto.Execution_Step)
		}
	}
	return nil
}

func pendingETHTransfer(step *avsproto.Execution_Step) bool {
	if step.GetEthTransfer() == nil || step.Metadata == nil {
		return false
	}
	metadata, ok := step.Metadata.AsInterface().(map[string]interface{})
	return ok && metadata["receiptStatus"] == "pending"
}

// recordSkippedWrite records that no submission was attempted. Success stays
// false, so a successful terminal report cannot turn the workflow green.
// The original step (including receipt/hash and actual effects) stays intact.
func (v *VM) recordSkippedWrite(node *avsproto.TaskNode, prerequisite *avsproto.Execution_Step) {
	reason := prerequisite.Error
	if reason == "" {
		reason = "the prerequisite write did not confirm successfully"
	}
	message := fmt.Sprintf("Skipped: prerequisite write %q (%s) failed: %s", prerequisite.Name, prerequisite.Id, reason)
	step := v.createExecutionStep(node.Id, false, message, "No transaction submitted.", time.Now().UnixMilli())
	v.mu.Lock()
	step.Inputs = v.collectInputKeysForLog(node.Id)
	v.mu.Unlock()
	step.ErrorCode = avsproto.ErrorCode_WRITE_PREREQUISITE_FAILED
	step.Metadata, _ = structpb.NewValue(map[string]interface{}{
		"skipped":            true,
		"prerequisiteNodeId": prerequisite.Id,
		"prerequisiteError":  reason,
	})
	empty := map[string]interface{}{}
	data, _ := structpb.NewValue(empty)
	processor := &CommonProcessor{vm: v}
	processor.SetOutputVarForStep(node.Id, empty)
	switch {
	case node.GetContractWrite() != nil:
		step.OutputData = &avsproto.Execution_Step_ContractWrite{ContractWrite: &avsproto.ContractWriteNode_Output{Data: data}}
	case node.GetEthTransfer() != nil:
		step.OutputData = &avsproto.Execution_Step_EthTransfer{EthTransfer: &avsproto.ETHTransferNode_Output{Data: data}}
	case node.GetLoop() != nil:
		step.OutputData = &avsproto.Execution_Step_Loop{Loop: &avsproto.LoopNode_Output{Data: data}}
	}
	v.addExecutionLog(step)
}
