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
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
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
	var workers errgroup.Group
	workers.SetLimit(4)
	for executionID, wake := range wakes {
		if ctx.Err() != nil {
			break
		}
		if wake.MatchedEvent == nil && wake.TimeoutAt > now {
			continue
		}
		workers.Go(func() error {
			if err := n.sweepWake(ctx, executionID, now); err != nil && ctx.Err() == nil {
				n.logger.Error("sweep wait", "execution_id", executionID, "error", err)
			}
			return nil
		})
	}
	_ = workers.Wait()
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

// Caller owns the execution lock. Matched events have a separate admission deadline.
func (n *Engine) settleWakeLocked(ctx context.Context, executionID string, wake *WakeSubscription) (*ExecutionState, error) {
	executor := NewExecutor(n.ResolveSmartWalletConfig(n.defaultChainID()), n.db, n.logger, n, n.priceService)
	if wake.MatchedEvent != nil {
		return executor.resumeMatchedEvent(ctx, executionID, wake)
	}
	task, err := n.workflowForWake(wake.TaskID)
	if status.Code(err) == codes.NotFound {
		_ = deleteCheckpoint(n.db, executionID)
		_ = deleteWakeSubscription(n.db, executionID)
		return &ExecutionState{Status: "not_found", Message: "workflow no longer exists"}, nil
	}
	if err != nil {
		return nil, err
	}
	if _, err := executor.ExpireWait(task, executionID); err != nil {
		return nil, err
	}
	if wake.Kind == WakeChainEvent {
		n.deregisterInternalTrigger(executionID)
	}
	return &ExecutionState{Status: "wake_expired"}, nil
}

// The retry window starts when the gateway receives the first matching log.
const matchedEventRetryWindow = 6 * time.Hour

var errMatchedEventExpired = errors.New("The chain event arrived, but this run could not resume within six hours. The remaining steps did not start.")

// Caller holds the execution lock. Reading history by ID lets the gateway record
// a deferral or expiry even when the workflow itself is temporarily unreadable.
func (x *WorkflowExecutor) resumeMatchedEvent(ctx context.Context, id string, wake *WakeSubscription) (*ExecutionState, error) {
	execution, err := x.loadExecutionForResume(wake.TaskID, id)
	if errors.Is(err, badger.ErrKeyNotFound) {
		_ = deleteCheckpoint(x.db, id)
		_ = deleteWakeSubscription(x.db, id)
		return &ExecutionState{Status: "not_found", Message: "execution no longer exists"}, nil
	}
	if err != nil {
		return nil, err
	}
	finish := func(outcome avsproto.ExecutionStatus, reason, state string) (*ExecutionState, error) {
		if _, err := x.finishWait(wake.TaskID, id, execution, outcome, reason); err != nil {
			return nil, err
		}
		return &ExecutionState{Status: state, Message: reason}, nil
	}
	if execution.Status == avsproto.ExecutionStatus_EXECUTION_STATUS_PENDING && execution.WaitReason == resumingMatchedEvent {
		return finish(avsproto.ExecutionStatus_EXECUTION_STATUS_ERROR,
			"Gateway interrupted while resuming the matched event. Check transaction history before running again.", "wake_interrupted")
	}
	if execution.Status != avsproto.ExecutionStatus_EXECUTION_STATUS_WAITING {
		_ = deleteCheckpoint(x.db, id)
		_ = deleteWakeSubscription(x.db, id)
		return &ExecutionState{Status: "wake_delivered"}, nil
	}
	if wake.MatchedAt == 0 {
		// The first version of this record stored the log without a timestamp.
		// Its original deadline and the first recovery scan are both upper bounds.
		wake.MatchedAt = min(wake.TimeoutAt, time.Now().UnixMilli())
		if err := persistWakeSubscription(x.db, id, wake); err != nil {
			return nil, err
		}
	}
	resumeBy := time.UnixMilli(wake.MatchedAt).Add(matchedEventRetryWindow)
	if !time.Now().Before(resumeBy) {
		return finish(avsproto.ExecutionStatus_EXECUTION_STATUS_FAILED, errMatchedEventExpired.Error(), "wake_expired")
	}
	ctx, cancel := context.WithDeadline(ctx, resumeBy)
	defer cancel()
	task, err := x.engine.workflowForWake(wake.TaskID)
	switch status.Code(err) {
	case codes.Unavailable:
		return x.deferMatchedEvent(wake.TaskID, id, execution, "Chain event received. Waiting for the gateway to read the workflow.")
	case codes.NotFound:
		_ = deleteCheckpoint(x.db, id)
		_ = deleteWakeSubscription(x.db, id)
		return &ExecutionState{Status: "not_found", Message: "workflow no longer exists"}, nil
	case codes.OK:
	default:
		return nil, err
	}

	signal := &Signal{ExecutionID: id, Kind: WakeChainEvent, Payload: wake.MatchedEvent.GetData()}
	_, err = x.advance(ctx, task, id, signal, execution, resumeBy)
	var hold *BudgetPolicyError
	switch {
	case err == nil:
		return &ExecutionState{Status: "wake_delivered", TaskStillEnabled: true, Message: "resumed execution " + id}, nil
	case errors.Is(err, errWorkflowDisabled):
		if _, saveErr := x.finishWait(wake.TaskID, id, execution, avsproto.ExecutionStatus_EXECUTION_STATUS_FAILED,
			"Workflow was paused before the matched event could resume this run."); saveErr != nil {
			return nil, saveErr
		}
		return nil, err
	case errors.Is(err, errMatchedEventExpired):
		return finish(avsproto.ExecutionStatus_EXECUTION_STATUS_FAILED, err.Error(), "wake_expired")
	case errors.Is(err, ErrBudgetReadUnavailable), errors.As(err, &hold) && hold.Code == BudgetChangingCode:
		return x.deferMatchedEvent(wake.TaskID, id, execution, "Chain event received. Waiting for the wallet budget to allow this run to resume.")
	default:
		return nil, err
	}
}

func (x *WorkflowExecutor) deferMatchedEvent(taskID, id string, execution *avsproto.Execution, reason string) (*ExecutionState, error) {
	if execution.WaitReason != reason {
		execution.WaitReason = reason
		raw, err := protojson.Marshal(execution)
		if err != nil {
			return nil, err
		}
		if err := x.db.Set(taskExecutionKeyByID(taskID, id), raw); err != nil {
			return nil, err
		}
	}
	return &ExecutionState{Status: "wake_deferred", Message: reason}, nil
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
	wake.MatchedAt = receivedAt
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
