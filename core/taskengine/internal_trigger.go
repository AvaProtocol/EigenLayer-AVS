package taskengine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/AvaProtocol/EigenLayer-AVS/model"
	avsproto "github.com/AvaProtocol/EigenLayer-AVS/protobuf"
	"github.com/dgraph-io/badger/v4"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// validateAwaitOperatorCoverage rejects, at create time, a chain-event Await whose
// chain no operator currently covers — the wait could never be observed, so it would
// never resume. Gateway-only (where operators advertise chain coverage); a transient
// FailedPrecondition, not a malformed request, since coverage is connection state.
func (n *Engine) validateAwaitOperatorCoverage(task *model.Workflow) error {
	if n.config == nil || !n.config.IsGateway || task == nil {
		return nil
	}
	for _, node := range task.Nodes {
		await := node.GetAwait()
		if await == nil || await.Config == nil {
			continue
		}
		ce := await.Config.GetChainEvent()
		if ce == nil {
			continue // external-signal flavor needs no operator
		}
		// operatorsCoveringChain reads trackSyncedTasks and requires n.lock.
		n.lock.Lock()
		covered := len(n.operatorsCoveringChain(ce.GetChainId()))
		n.lock.Unlock()
		if covered == 0 {
			return status.Errorf(codes.FailedPrecondition,
				"await node waits on chain_id=%d but no operator currently covers it; the wait could never fire", ce.GetChainId())
		}
	}
	return nil
}

// validateAwaitConfigs rejects, at create time, an Await node with an invalid config:
// the external-signal flavor (a channel) and the chain-event flavor are mutually
// exclusive, and exactly one must be set (an external-signal Await requires a channel).
// Without this an invalid Await would persist and only fail later at execution in
// runAwait / WakeSubscription.Validate. Runs in every mode (it's a config error, not a
// coverage condition).
func (n *Engine) validateAwaitConfigs(task *model.Workflow) error {
	if task == nil {
		return nil
	}
	for _, node := range task.Nodes {
		await := node.GetAwait()
		if await == nil {
			continue
		}
		// An Await whose name is a reserved system var would, on resume, overwrite that
		// var (the delivered signal is set under the node's name) — reject it at create.
		if reservedSystemVarNames[node.GetName()] {
			return status.Errorf(codes.InvalidArgument,
				"await node name %q collides with a reserved system variable; rename it", node.GetName())
		}
		cfg := await.GetConfig()
		if cfg == nil {
			return status.Errorf(codes.InvalidArgument, "await node %s has no config", node.GetId())
		}
		hasChainEvent := cfg.GetChainEvent() != nil
		hasExternalFields := cfg.GetChannel() != "" || len(cfg.GetApprovers()) > 0 || cfg.GetPrompt() != ""
		if hasChainEvent && hasExternalFields {
			return status.Errorf(codes.InvalidArgument,
				"await node %s sets both an external-signal field and chain_event; they are mutually exclusive", node.GetId())
		}
		if hasChainEvent {
			continue // chain-event flavor is valid
		}
		// External-signal flavor — channel is required (approvers/prompt alone is invalid).
		if cfg.GetChannel() == "" {
			return status.Errorf(codes.InvalidArgument,
				"await node %s requires either an external-signal 'channel' or 'chain_event'", node.GetId())
		}
	}
	return nil
}

// deregisterInternalTrigger tells operators to stop watching a consumed internal
// trigger (the wake it stood for is gone). If the execution re-suspended on a new
// chain-event wake, the next sync re-registers it (DeleteTask also untracks it).
func (n *Engine) deregisterInternalTrigger(executionID string) {
	n.notifyOperatorsTaskOperation(internalTriggerTaskID(executionID), avsproto.MessageOp_DeleteTask)
}

// gcDurableStateForTask removes the durable state (checkpoint + wake, plus the operator
// internal trigger for chain-event waits) of every suspended execution belonging to
// taskID. Called when a workflow is deleted so a WAITING execution's wake doesn't
// linger until the timeout sweep — and so external-signal waits (which the sync-time GC
// never sees) are cleaned up promptly too.
func (n *Engine) gcDurableStateForTask(taskID string) {
	wakes, err := loadAllWakeSubscriptions(n.db, n.logger)
	if err != nil {
		n.logger.Error("gc durable state for deleted task: load wakes", "task_id", taskID, "error", err)
		return
	}
	for executionID, wake := range wakes {
		if wake.TaskID != taskID {
			continue
		}
		_ = deleteCheckpoint(n.db, executionID)
		_ = deleteWakeSubscription(n.db, executionID)
		if wake.Kind == WakeChainEvent {
			n.deregisterInternalTrigger(executionID)
		}
	}
}

// Retry matched events and expire waits whose deadline passed without a match.
func (n *Engine) sweepWaits(ctx context.Context) {
	wakes, err := loadAllWakeSubscriptions(n.db, n.logger)
	if err != nil {
		n.logger.Error("sweep waits: load wakes", "error", err)
		return
	}
	now := time.Now().UnixMilli()
	for executionID, wake := range wakes {
		if ctx.Err() != nil {
			return
		}
		if wake.MatchedEvent == nil && wake.TimeoutAt > now {
			continue
		}
		if err := n.sweepWake(ctx, executionID, now); err != nil {
			n.logger.Error("sweep wait", "execution_id", executionID, "error", err)
		}
	}
}

func (n *Engine) sweepWake(ctx context.Context, executionID string, now int64) error {
	mu := n.executionMutex(executionID)
	mu.Lock()
	defer mu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// Delivery may have captured a log, finished, or armed a different wait
	// under the same execution ID since the scan took its snapshot.
	wake, err := loadWakeSubscription(n.db, executionID)
	if errors.Is(err, badger.ErrKeyNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if wake.MatchedEvent == nil && wake.TimeoutAt > now {
		return nil
	}
	_, err = n.settleWakeLocked(ctx, executionID, wake)
	return err
}

// Status changes move the workflow between keys. Confirm an apparent deletion
// under the status lock before either the operator sync or the sweep discards a wake.
func (n *Engine) workflowForWake(taskID string) (*model.Workflow, error) {
	task, err := n.GetWorkflowByID(taskID)
	if status.Code(err) != codes.NotFound {
		return task, err
	}
	n.workflowStatusMu.Lock()
	defer n.workflowStatusMu.Unlock()
	return n.GetWorkflowByID(taskID)
}

// Caller owns the execution mutex. Only an unmatched wait enters the timeout path.
func (n *Engine) settleWakeLocked(ctx context.Context, executionID string, wake *WakeSubscription) (*ExecutionState, error) {
	task, err := n.workflowForWake(wake.TaskID)
	if wake.MatchedEvent != nil && status.Code(err) == codes.Unavailable {
		return &ExecutionState{Status: "wake_deferred", Message: "Matched event stored until the workflow can be read"}, nil
	}
	if status.Code(err) == codes.NotFound {
		_ = deleteCheckpoint(n.db, executionID)
		_ = deleteWakeSubscription(n.db, executionID)
		return &ExecutionState{Status: "not_found", Message: "workflow no longer exists"}, nil
	}
	if err != nil {
		return nil, err
	}
	executor := NewExecutor(n.ResolveSmartWalletConfig(n.defaultChainID()), n.db, n.logger, n, n.priceService)
	if wake.MatchedEvent != nil {
		signal := &Signal{ExecutionID: executionID, Kind: WakeChainEvent, Payload: wake.MatchedEvent.GetData()}
		_, err := executor.advance(ctx, task, executionID, signal, true)
		var hold *BudgetPolicyError
		if errors.Is(err, ErrBudgetReadUnavailable) || (errors.As(err, &hold) && hold.Code == BudgetChangingCode) {
			return &ExecutionState{Status: "wake_deferred", Message: "Matched event stored until the budget permits resumption"}, nil
		}
		if err != nil {
			return nil, err
		}
		return &ExecutionState{Status: "wake_delivered", TaskStillEnabled: true, Message: "resumed execution " + executionID}, nil
	}
	if _, err := executor.ExpireWait(task, executionID); err != nil {
		return nil, err
	}
	if wake.Kind == WakeChainEvent {
		n.deregisterInternalTrigger(executionID)
	}
	return &ExecutionState{Status: "wake_expired"}, nil
}

// internalTriggerPrefix namespaces the synthetic task IDs that stand in for a
// suspended execution's chain-event wake. Real task IDs are ULIDs (base32, no
// underscore), so this prefix can never collide with a user workflow ID — and it
// lets the notify path tell an internal-trigger notification apart from a normal
// task one by the ID alone.
const internalTriggerPrefix = "itrig_"

// internalTriggerTaskID is the synthetic task ID an operator watches for a
// chain-event wake. The execution ID is embedded so the operator's NotifyTriggers
// round-trips straight back to the waiting execution.
func internalTriggerTaskID(executionID string) string {
	return internalTriggerPrefix + executionID
}

// parseInternalTriggerTaskID reports whether taskID is an internal-trigger ID and,
// if so, returns the execution ID it carries.
func parseInternalTriggerTaskID(taskID string) (executionID string, ok bool) {
	if strings.HasPrefix(taskID, internalTriggerPrefix) {
		return strings.TrimPrefix(taskID, internalTriggerPrefix), true
	}
	return "", false
}

// pendingChainEventTriggers builds one synthetic, single-shot EventTrigger "task"
// per WAITING execution that is waiting on a chain event. They are streamed to
// operators through the very same sync path as user tasks, so the operator watches
// them with zero new transport. Re-derived from storage on every sync, so a boot or
// operator reconnect re-arms every live wait for free.
func (n *Engine) pendingChainEventTriggers() []*model.Workflow {
	wakes, err := loadAllWakeSubscriptions(n.db, n.logger)
	if err != nil {
		n.logger.Error("internal-trigger sync: load wake subscriptions", "error", err)
		return nil
	}
	out := make([]*model.Workflow, 0, len(wakes))
	for executionID, wake := range wakes {
		if wake.Kind != WakeChainEvent || wake.ChainEvent == nil || wake.MatchedEvent != nil {
			continue
		}
		// GC a wake whose workflow has been deleted (e.g. DELETE /workflows/{id})
		// instead of streaming an internal trigger that can never resume — otherwise
		// operators keep watching it until the timeout sweep eventually clears it.
		// NotFound only; a transient/corrupt error preserves the state for recovery.
		if _, err := n.workflowForWake(wake.TaskID); err != nil {
			if status.Code(err) == codes.NotFound {
				_ = deleteCheckpoint(n.db, executionID)
				_ = deleteWakeSubscription(n.db, executionID)
				n.logger.Warn("gc orphaned wake: workflow gone", "execution_id", executionID, "task_id", wake.TaskID)
			} else {
				// Transient/corrupt error — preserve the state, but surface it (mirrors sweepWaits).
				n.logger.Error("internal-trigger sync: resolve task for wake", "execution_id", executionID, "task_id", wake.TaskID, "error", err)
			}
			continue
		}
		id := internalTriggerTaskID(executionID)
		out = append(out, &model.Workflow{Task: &avsproto.Task{
			Id:           id,
			Status:       avsproto.TaskStatus_Enabled,
			MaxExecution: 1,
			ExpiredAt:    wake.TimeoutAt, // operator stops watching past the wait's timeout
			Trigger: &avsproto.TaskTrigger{
				Id:   id,
				Name: "await",
				TriggerType: &avsproto.TaskTrigger_Event{
					Event: &avsproto.EventTrigger{Config: wake.ChainEvent},
				},
			},
		}})
	}
	return out
}

// Persist the first on-time match before acknowledging it to the operator.
func (n *Engine) deliverChainEventWake(executionID string, payload *avsproto.NotifyTriggersReq) (*ExecutionState, error) {
	receivedAt := time.Now().UnixMilli()
	mu := n.executionMutex(executionID)
	mu.Lock()
	defer mu.Unlock()

	wake, err := loadWakeSubscription(n.db, executionID)
	if errors.Is(err, badger.ErrKeyNotFound) {
		return &ExecutionState{Status: "not_found", Message: "no pending wait for " + executionID}, nil
	}
	if err != nil {
		return nil, err
	}
	if wake.Kind != WakeChainEvent {
		return nil, fmt.Errorf("execution %s is not waiting for a chain event", executionID)
	}
	if wake.MatchedEvent != nil {
		return &ExecutionState{Status: "wake_deferred", Message: "Matched event already stored"}, nil
	}
	if receivedAt > wake.TimeoutAt {
		return nil, fmt.Errorf("the wait for execution %s has timed out", executionID)
	}
	wake.MatchedEvent = payload.GetEventTrigger()
	if wake.MatchedEvent == nil {
		wake.MatchedEvent = &avsproto.EventTrigger_Output{}
	}
	if err := persistWakeSubscription(n.db, executionID, wake); err != nil {
		return nil, err
	}
	n.deregisterInternalTrigger(executionID)
	return n.settleWakeLocked(context.Background(), executionID, wake)
}
