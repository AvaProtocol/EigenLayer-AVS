package taskengine

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/AvaProtocol/EigenLayer-AVS/model"
	avsproto "github.com/AvaProtocol/EigenLayer-AVS/protobuf"
)

// Skill-page session grants (EigenLayer-AVS #812, carry-forward #815).
//
// One usable grant per runner. When that grant exists, a replacement keeps
// its actions and sizes each cap as max(remaining, what enabled automations
// still need) plus the addition. Remaining is the stored cap until the
// grant's first run, and the on-chain limit after that. The wallet expiry
// is the latest of the current grant, the addition, and enabled automations,
// so a known earlier end does not shorten it. With no current grant, caps
// are the addition plus enabled tasks. An unresolved fund move fails the
// merge. An unsized amount fails unless every named transfer or approve
// already has a positive cap. Simulate's permission verdict is opt-in
// (authorizationMode=report); the default still fails the step.

const (
	SessionPolicyBaseChangedCode = "SESSION_POLICY_BASE_CHANGED"
	SessionPolicyNotCoveringCode = "SESSION_POLICY_NOT_COVERING"

	AuthCovered          = "covered"
	AuthNoGrant          = "no_grant"
	AuthNotCovered       = "not_covered"
	AuthCapTooLow        = "cap_too_low"
	AuthExpiresTooSoon   = "expires_too_soon"
	AuthCapNeedsInput    = "cap_needs_input"
	AuthTargetUnresolved = "target_unresolved"

	// ceilingSharedCapDetail is the covered verdict for a ceiling. The cap
	// is wallet-wide, so a positive amount sized for another automation
	// also satisfies this one.
	ceilingSharedCapDetail = "this ceiling shares the token cap with every automation on the wallet"

	// SessionPolicyTargetUnresolvedCode is a 409. The automation moves
	// funds, and the gateway cannot name the target from the stored
	// workflow. It is not an unsized amount: typing a cap does not fix it.
	SessionPolicyTargetUnresolvedCode = "SESSION_POLICY_TARGET_UNRESOLVED"

	// SessionPolicyNativeUnsizedCode is a 409. The addition would install
	// a native cap, and a running automation's payable value cannot be
	// sized. Pausing that automation, or naming it in dropTaskIds, is the
	// way through. It is not POLICIES_REJECTED: that code is also the
	// catch-all for an unclassified rejection.
	SessionPolicyNativeUnsizedCode = "SESSION_POLICY_NATIVE_UNSIZED"

	selectorTransfer = "0xa9059cbb"
	selectorApprove  = "0x095ea7b3"

	// maxCronWalk bounds a schedule count. Hitting it means the run count
	// is unknown; callers must not invent a horizon. The walk stays
	// iterative because a short sample of cron.Next cannot prove a
	// constant step: a weekday schedule looks regular until the weekend.
	// Prepare and submit run it under the runner lock, so the cap is
	// also the latency bound. A hit fails closed (unsized) rather than
	// under-counting the spend.
	maxCronWalk = 100_000
)

var (
	ErrSessionPolicyBaseChanged = errors.New("the runner's usable grant changed since this request was prepared")
	ErrSessionPolicyNotCovering = errors.New("this grant would leave an enabled automation uncovered")
	// ErrSessionPolicyUnsized is a prepare-merge failure on a wallet with no
	// usable grant: an enabled task still moves a token whose remaining
	// total cannot be computed. A carried grant does not use this error for
	// that task; it keeps the token only when the remainder, a sized need,
	// or the addition already gives it a positive cap.
	ErrSessionPolicyUnsized = errors.New("cannot size the remaining spend for an enabled automation")
	// ErrSessionNativeCapUnsized is a 409 when the addition would install
	// NativeTokenLimitModule and a running automation's payable value cannot
	// be sized. It is not ErrSessionPolicyUnsized: that sentinel is the
	// "set a spend cap" failure, and this one must not be shown as that.
	ErrSessionNativeCapUnsized = errors.New("a native cap cannot be added while a running automation has a payable value that cannot be sized")

	// settingRef matches a whole-string settings reference, including a dotted
	// path such as {{settings.token_amount.address}}. A single segment stays
	// {{settings.recipients}}.
	settingRef = regexp.MustCompile(`^(?:\{\{settings\.([A-Za-z0-9_]+(?:\.[A-Za-z0-9_]+)*)\}\}|\$\{settings\.([A-Za-z0-9_]+(?:\.[A-Za-z0-9_]+)*)\})$`)
	// valueRef matches a whole-string loop element, {{value}} or {{value.a.b}}.
	// It binds only while the loop input is a settings list. A loop over a
	// node output stays unresolved, so coverage cannot invent a target.
	// The compiled split and batch templates are the exception: they are
	// recognized from the stored source, not by binding {{value}}.
	valueRef = regexp.MustCompile(`^\{\{value(?:\.([A-Za-z0-9_]+(?:\.[A-Za-z0-9_]+)*))?\}\}$`)
)

// PolicyConflictError is a 409 the REST layer copies onto the problem body.
type PolicyConflictError struct {
	Sentinel        error
	Code            string
	Detail          string
	PolicyID        string
	AffectedTaskIDs []string
	Missing         []model.AllowedAction
	Required        *WorkflowNeed
}

func (e *PolicyConflictError) Error() string {
	if e == nil {
		return ""
	}
	if e.Detail != "" {
		return e.Code + ": " + e.Detail
	}
	return e.Code
}

func (e *PolicyConflictError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Sentinel
}

// SkillSchedule is the run window used to size a workflow. Zero
// MaxExecution with no cron end means the run count is unknown.
type SkillSchedule struct {
	MaxExecution   int64
	StartAt        int64
	ExpiredAt      int64
	ExecutionCount int64
	Now            time.Time
	// Crons sizes observed simulate spend when the request did not pass
	// maxExecution. Derive still reads the trigger itself.
	Crons []string
}

// WorkflowNeed is what one workflow still needs on one chain.
type WorkflowNeed struct {
	ChainID          int64
	TaskID           string
	Name             string
	Actions          []model.AllowedAction
	Caps             []model.ERC20SpendCap
	NativeRecipients []*common.Address
	NativeSpendCap   *model.NativeSpendCap
	ValidUntilMs     int64
	HasFundMove      bool
	CapNeedsInput    bool
	// CapCeiling is a named transfer or approve whose amount is not a fixed
	// number. One observed run must not become the cap. A positive cap on
	// the grant is the ceiling the owner signs: it is not a derived total
	// and it is not multiplied by the runs still left. Unknown runs set
	// CapNeedsInput without CapCeiling.
	CapCeiling bool
	// Unresolved is a fund move whose target or recipient could not be
	// read. A merge must not drop that automation, and a grant must not
	// be treated as covering it.
	Unresolved bool
	// NativeUnsized is set when a native amount could not be computed.
	// An observed simulate total can clear it; a merge cannot.
	NativeUnsized bool
	// NativeSendOps and NativeValueOps are self-funded UserOps still left
	// on this task. GasUnsized means that count is not known, so a native
	// cap must not pretend to hold their gas. InstallPremium is the extra
	// wei of this task's first op, already included in NativeSpendCap.
	// GasPriced stops a second pass from adding it again.
	NativeSendOps  int64
	NativeValueOps int64
	GasUnsized     bool
	InstallPremium *big.Int
	GasPriced      bool
	// AmountImprecise is a JSON number that was not an exact integer.
	// The error tells the caller to send a decimal string.
	AmountImprecise bool
	// NativeGasWei is self-funded gas folded into NativeSpendCap,
	// excluding the ETH this workflow sends.
	NativeGasWei *big.Int
	// UnsizedTokens are tokens with at least one transfer or approve the
	// walk could not size: an unknown amount or loop count, a ceiling, or
	// a total past uint256. A cap on one of them holds only its sized
	// sends, so it is not the token's whole amount.
	UnsizedTokens []common.Address
	// priceFee prices gas after observed spend is copied onto the
	// simulate verdict. Nil leaves the cap as the value sent.
	priceFee *big.Int
	// nodeSends is what the walk read of each node's sends, per token and
	// for ETH. One run's amounts (completePerRun) set it beside what each
	// node sent in the simulation.
	nodeSends map[nodeAsset]*nodeSend
	// unreadNodes have a call whose target or method the walk could not
	// read. Their fixed token sends are not their whole amount: the unread
	// call may send the same token. Their ETH is the node's value, which
	// the walk reads either way.
	unreadNodes map[string]bool
}

// nodeAsset is one workflow node's sends of one token, or its ETH sent
// when native is set.
type nodeAsset struct {
	node   string
	token  common.Address
	native bool
}

// nodeSend is the walk's reading of a nodeAsset: the sum of its sized
// sends for one run, and whether it also has a send with no amount. A
// ceiling is a split or batch row whose one simulated iteration is not
// the total.
type nodeSend struct {
	fixed   *big.Int
	unsized bool
	ceiling bool
}

// noteNodeSend records one fund site on its node. A nil amount is a send
// the walk could not size.
func noteNodeSend(need *WorkflowNeed, key nodeAsset, amount *big.Int) {
	if need.nodeSends == nil {
		need.nodeSends = map[nodeAsset]*nodeSend{}
	}
	send := need.nodeSends[key]
	if send == nil {
		send = &nodeSend{fixed: big.NewInt(0)}
		need.nodeSends[key] = send
	}
	if amount == nil {
		send.unsized = true
		return
	}
	send.fixed.Add(send.fixed, amount)
}

// PolicyAddition is the automation being set up. Cap amounts are totals
// for that automation; the gateway does not multiply them again.
type PolicyAddition struct {
	AllowedActions            []model.AllowedAction
	SpendCaps                 []model.ERC20SpendCap
	NativeRecipients          []*common.Address
	DelegatedNativeRecipients []model.DelegatedNativeRecipient
	NativeSpendCap            *model.NativeSpendCap
	AllowContractRecipient    bool
	// NativeGasWei is the portion of NativeSpendCap that is self-funded
	// gas rather than ETH sent. The cap total already includes it.
	NativeGasWei string
	// ValidUntilMs is this automation's horizon. Zero means the caller
	// supplies expiresIn instead.
	ValidUntilMs int64
}

// CapChange is one token total on the merged grant.
type CapChange struct {
	Token          common.Address
	Amount         string
	PreviousAmount string // empty when the token is new
	Removed        bool
}

// ExpiryChange is one enabled task whose wallet expiry moved.
type ExpiryChange struct {
	TaskID             string
	Name               string
	ValidUntilMs       int64
	PreviousValidUntil int64
}

// PolicyChanges is the approval-screen diff. Summary is the copy.
type PolicyChanges struct {
	Summary        []string
	BasePolicyID   string
	KeptActions    []model.AllowedAction
	AddedActions   []model.AllowedAction
	RemovedActions []model.AllowedAction
	CapChanges     []CapChange
	ExpiryChanges  []ExpiryChange
	// NativeGasWei is self-funded gas inside the signed native cap:
	// enabled tasks' steady gas, one install when the grant is not
	// applied, and the addition's declared gas portion.
	NativeGasWei string
}

// SessionAuthorization is the opt-in simulate verdict.
type SessionAuthorization struct {
	Status        string
	PolicyID      string
	Missing       []model.AllowedAction
	MissingTokens []common.Address
	NeedsUntil    int64
	Required      *WorkflowNeed
	// PerRun is one run's need, sized for a single run and filled from what
	// this simulation ran, in every mode (budget, workflow grant, no grant).
	// It is never a run-count multiple. Its native cap is ETH sent plus one
	// run's steady self-funded gas when the create check would charge it,
	// and NativeGasWei is that gas (pricePerRunGas). Set on a reported
	// simulate verdict for a fund-moving workflow. Required keeps its own
	// meaning.
	PerRun *WorkflowNeed
	// PerRunUnsizedTokens are tokens one run transfers or approves without a
	// one-run amount: a split, a batch ceiling, or an amount the simulation
	// did not send. The caller asks the owner for one.
	PerRunUnsizedTokens []common.Address
	// PerRunNativeUnsized means one run's native budget cannot be sized.
	PerRunNativeUnsized bool
	Detail              string
}

// SimulateAuth travels on the simulate context. Report false leaves the
// step-failure behavior unchanged and leaves Result nil.
type SimulateAuth struct {
	Report       bool
	MaxExecution int64
	StartAt      int64
	ExpiredAt    int64
	Result       *SessionAuthorization
}

type simulateAuthKey struct{}

// WithSimulateAuth attaches an opt-in simulate verdict request.
func WithSimulateAuth(ctx context.Context, auth *SimulateAuth) context.Context {
	if auth == nil {
		return ctx
	}
	return context.WithValue(ctx, simulateAuthKey{}, auth)
}

// SimulateAuthFrom returns the verdict request on ctx, or nil.
func SimulateAuthFrom(ctx context.Context) *SimulateAuth {
	if ctx == nil {
		return nil
	}
	auth, _ := ctx.Value(simulateAuthKey{}).(*SimulateAuth)
	return auth
}

// simulationGrantReports keeps each network's preflight observations and grant
// together, including the difference between a native MAX balance and its send.
type simulationGrantReports struct {
	mu     sync.Mutex
	chains map[int64]*SessionGrantReport
}

func (r *simulationGrantReports) on(chain int64) *SessionGrantReport {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.chains == nil {
		r.chains = make(map[int64]*SessionGrantReport)
	}
	if r.chains[chain] == nil {
		r.chains[chain] = &SessionGrantReport{}
	}
	return r.chains[chain]
}

// lookup returns observations already recorded on chain. Static verdicts
// can include networks that the simulation never reached.
func (r *simulationGrantReports) lookup(chain int64) *SessionGrantReport {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.chains[chain]
}

// SessionGrantReport records one network's grant misses while a simulate VM is in report
// mode. Production sends leave it nil, so they stay fail-closed.
// Token totals decoded from calldata here are the advisory verdict only.
// fillObserved copies an observed transfer or approve onto that verdict
// so a cap is not returned without the call that spent it.
// Studio sends that required object back as the grant addition, so when
// the static walk cannot size a new Skill these observed totals are what
// the owner signs. They have to fit in uint256, the same as a static cap.
// MergeSkillGrant does not read this report; it sizes enabled tasks from
// the stored workflow.
type SessionGrantReport struct {
	mu               sync.Mutex
	Policy           *model.SessionPolicy
	NoGrant          bool
	SawWrite         bool
	Planned          []PlannedCall
	Missing          []PlannedCall
	NativeMiss       bool
	NativeMissDetail string
	TokenSpend       map[common.Address]*big.Int
	NativeSpend      *big.Int
	NativeRecipients []common.Address
	// RunSends records the value actually sent. For a self-funded native
	// MAX, NativeSpend includes the fee reserve as well.
	RunSends []runSend
}

// runSend records one call or ETH transfer on the owning report's network.
// The node is the parent loop for sends made by a loop iteration.
type runSend struct {
	node string
	// call is the contract call; nil for an ETH transfer.
	call *PlannedCall
	// sent is an ETH transfer's value, after any fee reserve.
	sent *big.Int
}

// observeRunNative records the ETH a transfer node sent on chain.
func (r *SessionGrantReport) observeRunNative(node string, sent *big.Int) {
	if r == nil || sent == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.RunSends = append(r.RunSends, runSend{node: node, sent: new(big.Int).Set(sent)})
}

// runSends returns the sends observed on this network.
func (r *SessionGrantReport) runSends() []runSend {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]runSend(nil), r.RunSends...)
}

// noteLoopIteration records that iteration runs one pass of loop. Its ID,
// "<loop>_iter_<n>", can also be a workflow node's own ID, so a simulate
// report reads the loop from here, never from the ID. Recorded only while
// a grant report is open.
func (v *VM) noteLoopIteration(iteration *avsproto.TaskNode, loop string) {
	if v == nil || iteration == nil || v.sessionGrantReport == nil {
		return
	}
	v.loopIterations.Store(iteration, loop)
}

// workflowNodeOf is the workflow node that runs step: its loop for a loop
// iteration, otherwise the node itself.
func (v *VM) workflowNodeOf(step *avsproto.TaskNode) string {
	if v != nil && step != nil {
		if loop, ok := v.loopIterations.Load(step); ok {
			return loop.(string)
		}
	}
	return step.GetId()
}

func (r *SessionGrantReport) observeCalls(node string, planned []PlannedCall) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.SawWrite = true
	for _, c := range planned {
		c.Calldata = bytes.Clone(c.Calldata)
		if c.Value != nil {
			c.Value = new(big.Int).Set(c.Value)
		}
		r.RunSends = append(r.RunSends, runSend{node: node, call: &c})
		r.Planned = append(r.Planned, c)
		if amt, ok := decodeTransferAmount(c.Calldata); ok {
			if r.TokenSpend == nil {
				r.TokenSpend = map[common.Address]*big.Int{}
			}
			if r.TokenSpend[c.Target] == nil {
				r.TokenSpend[c.Target] = big.NewInt(0)
			}
			r.TokenSpend[c.Target].Add(r.TokenSpend[c.Target], amt)
		}
		if c.Value != nil && c.Value.Sign() > 0 {
			if r.NativeSpend == nil {
				r.NativeSpend = big.NewInt(0)
			}
			r.NativeSpend.Add(r.NativeSpend, c.Value)
		}
	}
}

func (r *SessionGrantReport) observeNative(dest common.Address, amount *big.Int) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.SawWrite = true
	if dest != (common.Address{}) {
		r.NativeRecipients = append(r.NativeRecipients, dest)
	}
	if amount != nil && amount.Sign() > 0 {
		if r.NativeSpend == nil {
			r.NativeSpend = big.NewInt(0)
		}
		r.NativeSpend.Add(r.NativeSpend, new(big.Int).Set(amount))
	}
}

func (r *SessionGrantReport) notePolicy(p *model.SessionPolicy) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.Policy = p
	r.mu.Unlock()
}

func (r *SessionGrantReport) noteNoGrant() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.NoGrant = true
	r.mu.Unlock()
}

func (r *SessionGrantReport) noteGrantMiss(msg string, planned []PlannedCall) {
	if r == nil || msg == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if isNativeMessage(msg) {
		r.NativeMiss = true
		r.NativeMissDetail = msg
		return
	}
	if r.Policy != nil && len(r.Policy.AllowedActions) > 0 {
		r.Missing = append(r.Missing, MissingGrantCalls(r.Policy.AllowedActions, planned)...)
		return
	}
	r.Missing = append(r.Missing, planned...)
}

func (r *SessionGrantReport) snapshot() (policy *model.SessionPolicy, noGrant, saw bool, missing []PlannedCall, nativeMiss bool, nativeDetail string, token map[common.Address]*big.Int, nativeSpend *big.Int, planned []PlannedCall) {
	if r == nil {
		return nil, false, false, nil, false, "", nil, nil, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.Policy, r.NoGrant, r.SawWrite, append([]PlannedCall(nil), r.Missing...), r.NativeMiss, r.NativeMissDetail, cloneCaps(r.TokenSpend), cloneBudgetInt(r.NativeSpend), append([]PlannedCall(nil), r.Planned...)
}

func isNativeMessage(msg string) bool {
	// SESSION_POLICY_RECIPIENT_CODE_UNREADABLE stays off this list. An RPC
	// blip must not fail a Skill Test, and before acknowledgements were
	// re-read an installed grant was never looked up at test time. A
	// changed delegate is a real miss: the Test has to say not covered so
	// the owner can allow the new delegate.
	return strings.Contains(msg, SessionPolicyNativeNotAllowedCode) ||
		strings.Contains(msg, SessionPolicyRecipientNotAllowedCode) ||
		strings.Contains(msg, SessionPolicyRecipientNotEOACode) ||
		strings.Contains(msg, SessionPolicyRecipientNotAcknowledgedCode) ||
		strings.Contains(msg, SessionPolicyRecipientDelegateChangedCode) ||
		strings.Contains(msg, SessionPolicyNativeCapExceededCode)
}

func isNativeCapMessage(msg string) bool {
	return strings.Contains(msg, SessionPolicyNativeCapExceededCode)
}

// DeriveWorkflowNeeds walks contractWrite and ethTransfer nodes, including
// loop runners. A loop over the compiled split or on-demand batch template
// is sized from that shape. settings overrides the task's inputVariables;
// nil reads them from the task. Chain 0 buckets onto fallbackChain. A task
// with no runs left returns an empty map.
func DeriveWorkflowNeeds(task *avsproto.Task, settings map[string]any, sched SkillSchedule, fallbackChain int64) map[int64]*WorkflowNeed {
	if task == nil {
		return nil
	}
	if settings == nil {
		settings = settingsFromTask(task)
	}
	if sched.Now.IsZero() {
		sched.Now = time.Now()
	}
	runs, runsKnown := remainingRuns(sched, cronSchedules(task))
	if runsKnown && runs == 0 {
		return nil
	}
	needs := map[int64]*WorkflowNeed{}
	ensure := func(chain int64) *WorkflowNeed {
		if needs[chain] == nil {
			needs[chain] = &WorkflowNeed{
				ChainID:      chain,
				TaskID:       task.GetId(),
				Name:         task.GetName(),
				ValidUntilMs: taskValidUntil(sched, cronSchedules(task)),
			}
		}
		return needs[chain]
	}
	walkFundMoves(task.GetNodes(), settings, task.GetTrigger(), func(site fundSite) {
		chain := site.chain
		if chain <= 0 {
			chain = fallbackChain
		}
		need := ensure(chain)
		need.HasFundMove = true
		noteNativeOps(need, site, runs, runsKnown)
		if site.amountImprecise {
			need.AmountImprecise = true
		}
		// ETH send and payable value have no contract target. Size them
		// before the unresolved-call return, which would drop the cap.
		if site.kind == fundEth || site.kind == fundValue {
			if site.kind == fundEth {
				if site.recipientOK {
					addRecipient(need, site.recipient)
				} else {
					need.Unresolved = true
				}
			}
			native := nodeAsset{node: site.node, native: true}
			if site.amountUnknown || site.loopUnknown || !runsKnown {
				need.CapNeedsInput = true
				need.NativeUnsized = true
				noteNodeSend(need, native, nil)
				return
			}
			if site.amountOK {
				total, ok := scaleSpend(site.amount, runs, site.loopMult)
				if ok {
					noteNodeSend(need, native, total)
				} else {
					noteNodeSend(need, native, nil)
				}
				if !ok || !addNative(need, total) {
					need.CapNeedsInput = true
					need.NativeUnsized = true
					need.NativeSpendCap = nil
				}
			}
			return
		}
		if !site.targetOK || !site.selectorOK {
			// A template the walk cannot read still moves funds. Leaving
			// it off the need would let a new grant drop it.
			need.Unresolved = true
			if need.unreadNodes == nil {
				need.unreadNodes = map[string]bool{}
			}
			need.unreadNodes[site.node] = true
			if site.amountUnknown || site.loopUnknown || !runsKnown {
				need.CapNeedsInput = true
			}
			return
		}
		addAction(need, site.target, site.selector)
		spendLimited := site.selector == selectorTransfer || site.selector == selectorApprove
		token := nodeAsset{node: site.node, token: site.target}
		if site.ceiling && spendLimited {
			// The token is named. The amount is not a total, so it is not
			// stored and one simulation must not fill it in. Unknown runs
			// stay cap_needs_input without that ceiling flag: a typed cap
			// can prepare the grant, and simulate still asks for a run count.
			need.CapNeedsInput = true
			if runsKnown {
				need.CapCeiling = true
			}
			markUnsizedToken(need, site.target)
			noteNodeSend(need, token, nil)
			need.nodeSends[token].ceiling = true
			return
		}
		if spendLimited && !runsKnown && site.amount != nil && site.amount.Sign() == 0 {
			// Repeating a fixed zero still spends zero, even with no run limit.
			noteNodeSend(need, token, site.amount)
			return
		}
		if spendLimited && (site.amountUnknown || site.loopUnknown || !runsKnown) {
			need.CapNeedsInput = true
			markUnsizedToken(need, site.target)
			noteNodeSend(need, token, nil)
		} else if spendLimited && site.amountOK && runsKnown {
			total, ok := scaleSpend(site.amount, runs, site.loopMult)
			if ok {
				noteNodeSend(need, token, total)
			} else {
				noteNodeSend(need, token, nil)
			}
			if !ok || !addCap(need, site.target, total) {
				need.CapNeedsInput = true
				removeCap(need, site.target)
				markUnsizedToken(need, site.target)
			}
		}
	})
	for _, need := range needs {
		sortNeed(need)
	}
	return needs
}

// MergeSkillGrant unions the addition with what enabled tasks on chainID
// still need. With no current grant, caps start at zero and an unsized or
// unresolved fund move fails closed. Acknowledgements on that path are the
// addition's, plus WithPriorDelegatedRecipients when the caller has the
// wallet's last grant. An unsized payable is
// SESSION_POLICY_NATIVE_UNSIZED when this merge would install a native cap.
// Any other unsized amount stays ErrSessionPolicyUnsized. With a current
// grant, pass nil remainder only when the grant has not been applied: the
// stored caps are the remainder, because nothing can have been spent. An
// applied grant must pass the chain read. Nil there is refused so a missed
// read cannot be treated as nothing left.
func MergeSkillGrant(current *model.SessionPolicy, addition PolicyAddition, tasks []*avsproto.Task, chainID int64, now time.Time, expiresIn time.Duration) (SessionPermissions, PolicyChanges, error) {
	return MergeSkillGrantWithRemainder(current, nil, addition, tasks, chainID, now, expiresIn)
}

// MergeSkillGrantWithRemainder is MergeSkillGrant with the current grant's
// usable leftover supplied by the caller. remainder is ignored when current
// is nil.
func MergeSkillGrantWithRemainder(current *model.SessionPolicy, remainder *GrantRemainder, addition PolicyAddition, tasks []*avsproto.Task, chainID int64, now time.Time, expiresIn time.Duration, opts ...mergeOption) (SessionPermissions, PolicyChanges, error) {
	if now.IsZero() {
		now = time.Now()
	}
	if current != nil {
		if current.Grant.Applied() && remainder == nil {
			return SessionPermissions{}, PolicyChanges{}, fmt.Errorf("applied grant %s has no remaining-limit read", current.ID)
		}
		if remainder == nil {
			stored, err := storedGrantRemainder(current)
			if err != nil {
				return SessionPermissions{}, PolicyChanges{}, err
			}
			remainder = &stored
		}
		return mergeCarriedSkillGrant(current, *remainder, addition, tasks, chainID, now, expiresIn, opts...)
	}
	actions := map[string]map[string]struct{}{}
	caps := map[common.Address]*big.Int{}
	var recipients []*common.Address
	native := big.NewInt(0)
	var nativeSet bool
	var taskNeeds []*WorkflowNeed

	addActions := func(list []model.AllowedAction) {
		for _, a := range list {
			if a.Target == nil {
				continue
			}
			key := strings.ToLower(a.Target.Hex())
			if actions[key] == nil {
				actions[key] = map[string]struct{}{}
			}
			for _, s := range a.Selectors {
				actions[key][normalizeSelector(s)] = struct{}{}
			}
		}
	}
	addActions(addition.AllowedActions)
	for _, cap := range addition.SpendCaps {
		if cap.Token == nil {
			continue
		}
		amt, err := parseCapAmount(cap.Amount)
		if err != nil {
			return SessionPermissions{}, PolicyChanges{}, fmt.Errorf("%w: new automation cap %s: %v", ErrSessionPolicyUnsized, cap.Token.Hex(), err)
		}
		if caps[*cap.Token] == nil {
			caps[*cap.Token] = big.NewInt(0)
		}
		caps[*cap.Token].Add(caps[*cap.Token], amt)
		if caps[*cap.Token].Cmp(maxUint256) > 0 {
			return SessionPermissions{}, PolicyChanges{}, fmt.Errorf("%w: new automation cap %s exceeds uint256", ErrSessionPolicyUnsized, cap.Token.Hex())
		}
	}
	// Later tasks add their derived caps into caps. A ceiling may use only
	// the addition, so a sibling's total cannot cover it or change with
	// task order.
	additionCaps := cloneCaps(caps)
	recipients = append(recipients, addition.NativeRecipients...)
	if addition.NativeSpendCap != nil {
		amt, err := parseCapAmount(addition.NativeSpendCap.Amount)
		if err != nil {
			return SessionPermissions{}, PolicyChanges{}, fmt.Errorf("%w: new automation native cap: %v", ErrSessionPolicyUnsized, err)
		}
		native.Add(native, amt)
		if native.Cmp(maxUint256) > 0 {
			return SessionPermissions{}, PolicyChanges{}, fmt.Errorf("%w: new automation native cap exceeds uint256", ErrSessionPolicyUnsized)
		}
		nativeSet = true
	}

	var unresolved []*WorkflowNeed
	var nativeUnsized []*WorkflowNeed
	var unsized error
	// nativeSet is the addition. A sized running payable can install the
	// module too, including one that sits after an unsized sibling. The
	// sibling is not merged, but it still decides the error code.
	wouldInstallNative := nativeSet && native.Sign() > 0
	for _, task := range tasks {
		if task == nil {
			continue
		}
		derived := DeriveWorkflowNeeds(task, nil, scheduleFromTask(task, now), chainID)
		need := derived[chainID]
		if need == nil || !need.HasFundMove {
			continue
		}
		if need.Unresolved {
			// Not an amount the caller can type. The previous grant's rows
			// are not copied in to paper over it.
			unresolved = append(unresolved, need)
			continue
		}
		if need.NativeSpendCap != nil && !need.NativeUnsized {
			if amt, err := parseCapAmount(need.NativeSpendCap.Amount); err == nil && amt.Sign() > 0 {
				wouldInstallNative = true
			}
		}
		if need.CapNeedsInput {
			if need.NativeUnsized {
				nativeUnsized = append(nativeUnsized, need)
			}
			// A named transfer with no derived total contributes nothing.
			// Only the addition's positive cap covers it. A sibling task's
			// derived cap does not, and a missing cap still fails closed.
			if need.NativeUnsized || !namedSpendCovered(need, additionCaps) {
				if unsized == nil {
					unsized = fmt.Errorf("%w: task %s (%s)%s", ErrSessionPolicyUnsized, task.GetId(), displayName(task.GetName()), impreciseAmountSuffix(need))
				}
				continue
			}
		}
		if len(unresolved) > 0 || unsized != nil || len(nativeUnsized) > 0 {
			continue
		}
		taskNeeds = append(taskNeeds, need)
		addActions(need.Actions)
		for _, cap := range need.Caps {
			if cap.Token == nil {
				continue
			}
			amt, err := parseCapAmount(cap.Amount)
			if err != nil {
				return SessionPermissions{}, PolicyChanges{}, fmt.Errorf("%w: task %s: %v", ErrSessionPolicyUnsized, task.GetId(), err)
			}
			if caps[*cap.Token] == nil {
				caps[*cap.Token] = big.NewInt(0)
			}
			caps[*cap.Token].Add(caps[*cap.Token], amt)
			if caps[*cap.Token].Cmp(maxUint256) > 0 {
				return SessionPermissions{}, PolicyChanges{}, fmt.Errorf("%w: task %s cap exceeds uint256", ErrSessionPolicyUnsized, task.GetId())
			}
		}
		recipients = append(recipients, need.NativeRecipients...)
		if need.NativeSpendCap != nil {
			amt, err := parseCapAmount(need.NativeSpendCap.Amount)
			if err != nil {
				return SessionPermissions{}, PolicyChanges{}, fmt.Errorf("%w: task %s native: %v", ErrSessionPolicyUnsized, task.GetId(), err)
			}
			native.Add(native, amt)
			if native.Cmp(maxUint256) > 0 {
				return SessionPermissions{}, PolicyChanges{}, fmt.Errorf("%w: task %s native cap exceeds uint256", ErrSessionPolicyUnsized, task.GetId())
			}
			nativeSet = true
		}
	}
	if len(unresolved) > 0 {
		conflict := unresolvedTargetConflict(unresolved)
		if current != nil {
			conflict.PolicyID = current.ID
		}
		return SessionPermissions{}, PolicyChanges{}, conflict
	}
	if wouldInstallNative && len(nativeUnsized) > 0 {
		return SessionPermissions{}, PolicyChanges{}, nativeCapUnsized(nil, nativeUnsized)
	}
	if unsized != nil {
		return SessionPermissions{}, PolicyChanges{}, unsized
	}

	mergeCfg := applyMergeOptions(opts)
	fee := mergeCfg.fee(chainID)
	declaredGas, declaredErr := additionGasWei(addition)
	if declaredErr != nil {
		return SessionPermissions{}, PolicyChanges{}, declaredErr
	}
	// The install is sized for the grant this merge produces.
	shape := mergeCfg.installShape(grantGasShape{nativeRows: len(dedupeRecipients(recipients)), targets: len(actions)})
	gasAdded, gasNotes, gasErr := priceWalletNativeGas(taskNeeds, fee, native.Sign() > 0, &shape)
	if gasErr != nil {
		return SessionPermissions{}, PolicyChanges{}, gasErr
	}
	native.Add(native, gasAdded)
	extra := foldMissingInstall(native, taskNeeds, fee, native.Sign() > 0, shape)
	gasNotes = noteMissingInstall(gasNotes, extra, fee)
	gasAdded.Add(gasAdded, extra)
	if native.Cmp(maxUint256) > 0 {
		return SessionPermissions{}, PolicyChanges{}, fmt.Errorf("%w: self-funded gas exceeds uint256", ErrSessionPolicyUnsized)
	}
	if gasAdded.Sign() > 0 {
		nativeSet = true
	}
	reportedGas := new(big.Int).Add(new(big.Int).Set(gasAdded), declaredGas)

	mergedActions := actionsFromSet(actions)
	var spendCaps []model.ERC20SpendCap
	for token, amt := range caps {
		token := token
		if !actionHasTarget(mergedActions, token) {
			continue
		}
		if !transferApproveOnly(token, mergedActions) {
			continue
		}
		spendCaps = append(spendCaps, model.ERC20SpendCap{Token: &token, Amount: amt.String()})
	}
	sort.Slice(spendCaps, func(i, j int) bool {
		return strings.ToLower(spendCaps[i].Token.Hex()) < strings.ToLower(spendCaps[j].Token.Hex())
	})

	recipients = dedupeRecipients(recipients)
	perms := SessionPermissions{
		AllowedActions:            mergedActions,
		SpendCaps:                 spendCaps,
		NativeRecipients:          recipients,
		DelegatedNativeRecipients: carriedDelegatedRecipients(mergeCfg.priorDelegated, addition.DelegatedNativeRecipients, recipients),
		AllowContractRecipient:    addition.AllowContractRecipient || (current != nil && current.AllowContractRecipient),
	}
	if len(spendCaps) > 0 {
		first := spendCaps[0]
		perms.SpendCap = &first
	}
	for _, action := range mergedActions {
		if action.Target == nil || !transferApproveOnly(*action.Target, mergedActions) {
			continue
		}
		if caps[*action.Target] == nil || caps[*action.Target].Sign() <= 0 {
			return SessionPermissions{}, PolicyChanges{}, fmt.Errorf("%w: %s has no positive remaining cap", ErrSessionPolicyUnsized, action.Target.Hex())
		}
	}
	if len(recipients) > 0 || nativeSet {
		if native.Sign() <= 0 {
			return SessionPermissions{}, PolicyChanges{}, fmt.Errorf("%w: native spend has no positive total", ErrSessionPolicyUnsized)
		}
		perms.NativeSpendCap = &model.NativeSpendCap{Amount: native.String()}
	}

	horizon := addition.ValidUntilMs
	if horizon == 0 {
		horizon = now.Add(expiresIn).UnixMilli()
	}
	latest := horizon
	unknownEnd := false
	for _, need := range taskNeeds {
		if need.ValidUntilMs > latest {
			latest = need.ValidUntilMs
		}
		if need.ValidUntilMs == 0 {
			// An enabled automation with no computable end must not let a
			// new skill pull the wallet's single expiry earlier.
			unknownEnd = true
		}
	}
	if unknownEnd && current != nil && current.ValidUntil > latest {
		latest = current.ValidUntil
	}
	floor := now.Add(60 * time.Second).UnixMilli()
	if latest < floor {
		latest = floor
	}
	perms.ValidUntilMs = latest

	changes := withNativeGas(appendGasNotes(diffGrant(current, nil, perms, taskNeeds, latest), gasNotes), reportedGas)
	return perms, changes, nil
}

func impreciseAmountSuffix(need *WorkflowNeed) string {
	if need != nil && need.AmountImprecise {
		return "; send the amount as a decimal string"
	}
	return ""
}

// CoverageRefusal reports a concrete gap. A notification-only need returns
// nil. A fund move whose target could not be resolved refuses, so a new
// grant cannot drop that automation. An unsized amount does not refuse
// when the actions are covered. No grant plus any fund move refuses.
func CoverageRefusal(policy *model.SessionPolicy, need *WorkflowNeed) *PolicyConflictError {
	if need == nil || !need.HasFundMove {
		return nil
	}
	if policy == nil || !policy.Usable() {
		return &PolicyConflictError{
			Sentinel:        ErrSessionPolicyNotCovering,
			Code:            SessionPolicyNotCoveringCode,
			Detail:          fmt.Sprintf("%s moves funds and the runner has no usable grant", displayName(need.Name)),
			AffectedTaskIDs: nonEmptyID(need.TaskID),
			Required:        need,
		}
	}
	if need.Unresolved {
		conflict := unresolvedTargetConflict([]*WorkflowNeed{need})
		conflict.PolicyID = policy.ID
		return conflict
	}
	missing := missingActions(policy.AllowedActions, need.Actions)
	var nativeMiss bool
	for _, rec := range need.NativeRecipients {
		if rec == nil {
			continue
		}
		if !nativeRecipientAllowed(policy, *rec) {
			nativeMiss = true
			break
		}
	}
	if len(missing) > 0 || nativeMiss {
		return &PolicyConflictError{
			Sentinel:        ErrSessionPolicyNotCovering,
			Code:            SessionPolicyNotCoveringCode,
			Detail:          fmt.Sprintf("%s is outside the usable grant", displayName(need.Name)),
			PolicyID:        policy.ID,
			AffectedTaskIDs: nonEmptyID(need.TaskID),
			Missing:         missing,
			Required:        need,
		}
	}
	if short, nativeShort := capShortfall(policy, need); short || nativeShort {
		detail := fmt.Sprintf("%s needs a higher spend cap than the usable grant", displayName(need.Name))
		if nativeShort && !short {
			detail = fmt.Sprintf("%s needs a higher native cap than the usable grant", displayName(need.Name))
		}
		return &PolicyConflictError{
			Sentinel:        ErrSessionPolicyNotCovering,
			Code:            SessionPolicyNotCoveringCode,
			Detail:          detail,
			PolicyID:        policy.ID,
			AffectedTaskIDs: nonEmptyID(need.TaskID),
			Required:        need,
		}
	}
	// A live grant that ends before the workflow. An already-closed grant
	// is not a refusal here: submit and carry still need that record to
	// count as the grant occupying its entity. Create and resume call
	// Expired() themselves.
	if need.ValidUntilMs > 0 && policy.ValidUntil > 0 && policy.ValidUntil < need.ValidUntilMs {
		return &PolicyConflictError{
			Sentinel:        ErrSessionPolicyNotCovering,
			Code:            SessionPolicyNotCoveringCode,
			Detail:          fmt.Sprintf("%s runs until the grant has expired", displayName(need.Name)),
			PolicyID:        policy.ID,
			AffectedTaskIDs: nonEmptyID(need.TaskID),
			Required:        need,
		}
	}
	return nil
}

// namedSpendCovered reports whether every transfer or approve on need
// already has a positive cap, either derived onto the need or present in
// caps. caps must be the addition alone, not caps accumulated from
// earlier tasks. This applies to every named unsized transfer or approve,
// not only a recognized split or batch. No such action is not covered:
// an unsized native amount stays on today's error path.
func namedSpendCovered(need *WorkflowNeed, caps map[common.Address]*big.Int) bool {
	if need == nil {
		return false
	}
	sawSpend := false
	for _, action := range need.Actions {
		if action.Target == nil || !transferApproveOnly(*action.Target, need.Actions) {
			continue
		}
		sawSpend = true
		if amt := capAmount(need, *action.Target); amt != nil && amt.Sign() > 0 {
			continue
		}
		got := caps[*action.Target]
		if got == nil || got.Sign() <= 0 {
			return false
		}
	}
	return sawSpend
}

func cloneCaps(caps map[common.Address]*big.Int) map[common.Address]*big.Int {
	out := make(map[common.Address]*big.Int, len(caps))
	for token, amt := range caps {
		if amt == nil {
			continue
		}
		out[token] = new(big.Int).Set(amt)
	}
	return out
}

// ceilingGrantCovers is true when every unsized spend token on a ceiling
// need has a positive grant cap. Tokens the need already sized are left
// for capShortfall. Unknown runs are not a ceiling, so simulate stays
// cap_needs_input until the run count is stored.
func ceilingGrantCovers(policy *model.SessionPolicy, need *WorkflowNeed) bool {
	if policy == nil || need == nil || !need.CapCeiling {
		return false
	}
	have := map[common.Address]*big.Int{}
	for _, cap := range policyCaps(policy) {
		if cap.Token == nil {
			continue
		}
		amt, err := parseCapAmount(cap.Amount)
		if err != nil || amt.Sign() <= 0 {
			continue
		}
		have[*cap.Token] = amt
	}
	sawSpend := false
	for _, action := range need.Actions {
		if action.Target == nil || !transferApproveOnly(*action.Target, need.Actions) {
			continue
		}
		sawSpend = true
		if amt := capAmount(need, *action.Target); amt != nil && amt.Sign() > 0 {
			continue
		}
		got := have[*action.Target]
		if got == nil || got.Sign() <= 0 {
			return false
		}
	}
	return sawSpend
}

// priceDraftNativeGas folds steady self-funded gas into a simulate need
// after observed spend is applied. The draft does not include the wallet's
// one install; prepare adds that. A runner that already has a native cap
// is priced even when this draft sends no ETH.
func priceDraftNativeGas(need *WorkflowNeed, policy *model.SessionPolicy) error {
	if need == nil || need.priceFee == nil || need.priceFee.Sign() <= 0 || need.GasPriced {
		return nil
	}
	var policyCap *model.NativeSpendCap
	if policy != nil {
		policyCap = policy.NativeSpendCap
	}
	_, _, err := priceWalletNativeGas([]*WorkflowNeed{need}, need.priceFee, positiveNativeAmount(policyCap), nil)
	return err
}

// BuildAuthorization picks one simulate status. Simulation-resolved misses
// win over the static walk when the report saw a write. Required is set
// whenever the workflow moves funds.
//
// sched.Now is the clock. A zero Now means time.Now(). An expired grant is
// expires_too_soon even when the workflow has no end. A live grant that
// ends first stays on the window check. A missing call or a short cap
// still outranks expiry.
func BuildAuthorization(policy *model.SessionPolicy, need *WorkflowNeed, report *SessionGrantReport, sched SkillSchedule) *SessionAuthorization {
	repPolicy, noGrant, saw, missingCalls, nativeMiss, nativeDetail, tokenSpend, nativeSpend, planned := report.snapshot()
	if policy == nil {
		policy = repPolicy
	}
	if isWalletBudget(policy) {
		return BuildBudgetAuthorization(BudgetAuthorizationInput{Policy: policy, Need: need, Report: report, Schedule: sched})
	}
	if (need == nil || !need.HasFundMove) && !saw {
		return &SessionAuthorization{Status: AuthCovered}
	}
	filled := fillObserved(need, saw, planned, tokenSpend, nativeSpend, sched)
	if filled == nil {
		filled = &WorkflowNeed{HasFundMove: true}
	}
	// Preparation requires a positive cap for every new transfer/approve-only
	// target, even when its only call is an allowance reset worth zero.
	if len(missingSpendCapTokens(filled, policy)) > 0 {
		filled.CapNeedsInput = true
	}
	if priceErr := priceDraftNativeGas(filled, policy); priceErr != nil {
		auth := &SessionAuthorization{Status: AuthCapTooLow, Detail: priceErr.Error(), Required: filled}
		if policy != nil {
			auth.PolicyID = policy.ID
		}
		return auth
	}
	out := &SessionAuthorization{Required: filled}
	if policy != nil {
		out.PolicyID = policy.ID
	}
	if policy == nil || noGrant && policy == nil {
		out.Status = AuthNoGrant
		out.Detail = "no usable grant"
		return out
	}
	var missing []model.AllowedAction
	if saw {
		missing = actionsFromPlanned(missingCalls)
		if nativeMiss && !isNativeCapMessage(nativeDetail) {
			out.Detail = nativeDetail
			out.Status = AuthNotCovered
			out.Missing = missing
			return out
		}
	} else if need != nil {
		missing = missingActions(policy.AllowedActions, need.Actions)
	}
	// A ceiling whose static grant lacks the token is cap_needs_input.
	// An observed call outside the grant still wins as not_covered.
	if len(missing) > 0 && !(filled.CapCeiling && !saw) {
		out.Status = AuthNotCovered
		out.Missing = missing
		out.Detail = "a planned call is outside the usable grant"
		return out
	}
	if filled.Unresolved {
		// One observed iteration must not clear this. The call the report
		// saw can be covered and the status is still target_unresolved.
		out.Status = AuthTargetUnresolved
		out.Detail = "a fund-moving target could not be resolved"
		return out
	}
	if filled.CapNeedsInput && !ceilingGrantCovers(policy, filled) {
		out.Status = AuthCapNeedsInput
		out.Detail = "a spend amount is not a fixed number"
		return out
	}
	// A low balance can send the graph down the else branch, so the
	// simulation never notices a recipient the grant does not list.
	// Create and resume already compare recipients; this verdict does too.
	if rec := firstMissingNativeRecipient(policy, filled); rec != nil {
		out.Status = AuthNotCovered
		out.Detail = FormatSessionPolicyRecipientNotAllowed(*rec, policy.ID)
		return out
	}
	if len(missing) > 0 {
		out.Status = AuthNotCovered
		out.Missing = missing
		out.Detail = "a planned call is outside the usable grant"
		return out
	}
	short, nativeShort := capShortfall(policy, filled)
	if nativeMiss && isNativeCapMessage(nativeDetail) {
		nativeShort = true
		out.Detail = nativeDetail
	}
	if short || nativeShort {
		out.Status = AuthCapTooLow
		if out.Detail == "" {
			out.Detail = "a spend cap is lower than the runs still left"
		}
		return out
	}
	now := sched.Now
	if now.IsZero() {
		now = time.Now()
	}
	if policy.Expired(now) {
		out.Status = AuthExpiresTooSoon
		out.Detail = "the grant has expired"
		return out
	}
	if filled.ValidUntilMs > 0 && policy.ValidUntil > 0 && policy.ValidUntil < filled.ValidUntilMs {
		out.Status = AuthExpiresTooSoon
		out.Detail = "the grant ends before this workflow's window"
		return out
	}
	out.Status = AuthCovered
	if filled.CapCeiling {
		out.Detail = ceilingSharedCapDetail
	}
	return out
}

// ExpiryChangeLine is the approval copy for one task. Same calendar year
// omits the year: "Weekly swap: until Dec 28, was Nov 30".
func ExpiryChangeLine(name string, validUntil, previous time.Time) string {
	name = displayName(name)
	until := validUntil.UTC()
	was := previous.UTC()
	if until.Year() == was.Year() {
		return fmt.Sprintf("%s: until %s, was %s", name, until.Format("Jan 2"), was.Format("Jan 2"))
	}
	return fmt.Sprintf("%s: until %s, was %s", name, until.Format("Jan 2, 2006"), was.Format("Jan 2, 2006"))
}

func scheduleFromTask(task *avsproto.Task, now time.Time) SkillSchedule {
	if task == nil {
		return SkillSchedule{Now: now}
	}
	return SkillSchedule{
		MaxExecution:   task.GetMaxExecution(),
		StartAt:        task.GetStartAt(),
		ExpiredAt:      task.GetExpiredAt(),
		ExecutionCount: task.GetExecutionCount(),
		Now:            now,
		Crons:          cronSchedules(task),
	}
}

func remainingRuns(sched SkillSchedule, crons []string) (int64, bool) {
	now := sched.Now
	if now.IsZero() {
		now = time.Now()
	}
	var count int64
	var countKnown bool
	if sched.MaxExecution > 0 {
		count = sched.MaxExecution - sched.ExecutionCount
		if count < 0 {
			count = 0
		}
		countKnown = true
	}
	var cronCount int64
	var cronKnown bool
	if len(crons) > 0 && sched.ExpiredAt > now.UnixMilli() {
		from := now
		if sched.StartAt > from.UnixMilli() {
			from = time.UnixMilli(sched.StartAt)
		}
		n, ok := countCronFires(crons, from, sched.ExpiredAt, maxCronWalk)
		if ok {
			cronCount = n
			cronKnown = true
		}
	}
	switch {
	case cronKnown && countKnown:
		if cronCount < count {
			return cronCount, true
		}
		return count, true
	case cronKnown:
		return cronCount, true
	case countKnown:
		return count, true
	default:
		return 0, false
	}
}

func taskValidUntil(sched SkillSchedule, crons []string) int64 {
	now := sched.Now
	if now.IsZero() {
		now = time.Now()
	}
	if sched.ExpiredAt > now.UnixMilli() {
		return sched.ExpiredAt
	}
	if sched.MaxExecution <= 0 || len(crons) == 0 {
		return 0
	}
	remaining := sched.MaxExecution - sched.ExecutionCount
	if remaining <= 0 || remaining > maxCronWalk {
		return 0
	}
	from := now
	if sched.StartAt > from.UnixMilli() {
		from = time.UnixMilli(sched.StartAt)
	}
	last, ok := nthCronFire(crons, from, remaining)
	if !ok || !last.After(now) {
		return 0
	}
	// Expired is now >= ValidUntil. The last fire is the last run, so the
	// grant has to stay valid through that run and a queue delay. Gallery
	// imports and API callers often omit expiredAt; chat-made skills set
	// their own buffer and take the branch above.
	return last.Add(cronGrantSlack).UnixMilli()
}

// cronGrantSlack is how long after the last cron fire a grant with no
// expiredAt stays valid. One day covers the run itself without leaving the
// session key open for the rest of the month.
const cronGrantSlack = 24 * time.Hour

func countCronFires(schedules []string, from time.Time, untilMs int64, limit int) (int64, bool) {
	until := time.UnixMilli(untilMs)
	specs := parseCrons(schedules)
	if len(specs) == 0 || !until.After(from) {
		return 0, len(specs) > 0 && !until.After(from)
	}
	cursor := from
	var n int64
	for n < int64(limit) {
		next, ok := earliestNext(specs, cursor)
		if !ok || next.After(until) {
			return n, true
		}
		n++
		cursor = next
	}
	return 0, false
}

func nthCronFire(schedules []string, from time.Time, n int64) (time.Time, bool) {
	specs := parseCrons(schedules)
	if len(specs) == 0 || n <= 0 {
		return time.Time{}, false
	}
	cursor := from
	var last time.Time
	for i := int64(0); i < n; i++ {
		next, ok := earliestNext(specs, cursor)
		if !ok {
			return time.Time{}, false
		}
		last = next
		cursor = next
	}
	return last, true
}

func parseCrons(schedules []string) []interface{ Next(time.Time) time.Time } {
	var specs []interface{ Next(time.Time) time.Time }
	for _, raw := range schedules {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		spec, err := limitsCronParser.Parse(raw)
		if err != nil {
			continue
		}
		specs = append(specs, spec)
	}
	return specs
}

func earliestNext(specs []interface{ Next(time.Time) time.Time }, cursor time.Time) (time.Time, bool) {
	var next time.Time
	for _, spec := range specs {
		t := spec.Next(cursor)
		if t.IsZero() {
			continue
		}
		if next.IsZero() || t.Before(next) {
			next = t
		}
	}
	return next, !next.IsZero()
}

func cronSchedules(task *avsproto.Task) []string {
	if task == nil || task.GetTrigger() == nil || task.GetTrigger().GetCron() == nil || task.GetTrigger().GetCron().GetConfig() == nil {
		return nil
	}
	return task.GetTrigger().GetCron().GetConfig().GetSchedules()
}

type fundKind int

const (
	fundCall fundKind = iota
	fundEth
	fundValue
)

type fundSite struct {
	chain int64
	// node is the workflow node that sends: a loop's own id for its body.
	node          string
	kind          fundKind
	target        common.Address
	targetOK      bool
	selector      string
	selectorOK    bool
	recipient     common.Address
	recipientOK   bool
	amount        *big.Int
	amountOK      bool
	amountUnknown bool
	loopUnknown   bool
	// ceiling is a named spend whose amount is not a fixed number. The
	// visit records the action and does not store a derived cap.
	ceiling  bool
	loopMult int
	// userOp is 1 on the first fund site of one on-chain UserOp.
	// opsUnknown means the walk cannot say how many ops a run sends.
	userOp          int
	opsUnknown      bool
	amountImprecise bool
}

// fundScope is the settings map plus, inside a settings-list loop, the
// current element. hasValue is false outside that loop, so {{value}} on a
// node-output loop or a node that is not a loop stays unresolved.
type fundScope struct {
	settings map[string]any
	value    any
	hasValue bool
}

func walkFundMoves(nodes []*avsproto.TaskNode, settings map[string]any, trigger *avsproto.TaskTrigger, visitSite func(fundSite)) {
	scope := fundScope{settings: settings}
	for _, node := range nodes {
		if node == nil {
			continue
		}
		visit := func(site fundSite) {
			site.node = node.GetId()
			visitSite(site)
		}
		if cw := node.GetContractWrite(); cw != nil {
			visitContractWrite(cw, scope, false, 1, visit)
		}
		if et := node.GetEthTransfer(); et != nil {
			collectEth(et, scope, false, 1, visit)
		}
		if loop := node.GetLoop(); loop != nil {
			list, known := loopElements(loop.GetConfig(), settings)
			if known && len(list) == 0 {
				continue
			}
			if !known {
				if sites, ok := boundNodeOutputLoop(nodes, settings, trigger, loop); ok {
					for _, site := range sites {
						visit(site)
					}
					continue
				}
				if cw := loop.GetContractWrite(); cw != nil {
					visitContractWrite(cw, scope, true, 1, visit)
				}
				if et := loop.GetEthTransfer(); et != nil {
					collectEth(et, scope, true, 1, visit)
				}
				continue
			}
			// One visit per element, and the list length is applied once.
			// Multiplying each visit by len(list) would square the cap.
			for _, elem := range list {
				elemScope := fundScope{settings: settings, value: elem, hasValue: true}
				if cw := loop.GetContractWrite(); cw != nil {
					visitContractWrite(cw, elemScope, false, 1, visit)
				}
				if et := loop.GetEthTransfer(); et != nil {
					collectEth(et, elemScope, false, 1, visit)
				}
			}
		}
	}
}

// visitContractWrite marks one UserOp per method call. Deployed workflows
// submit each call on its own. Run-node batches them, and the grant is
// sized for the deployed path. A node-level value rides each of those
// calls, as the deployed path and the simulation send it.
func visitContractWrite(cw *avsproto.ContractWriteNode, scope fundScope, loopUnknown bool, loopMult int, visit func(fundSite)) {
	collectContractWrite(cw, scope, loopUnknown, loopMult, func(site fundSite) {
		if site.kind == fundCall {
			site.userOp = 1
		}
		visit(site)
	})
}

func collectContractWrite(cw *avsproto.ContractWriteNode, scope fundScope, loopUnknown bool, loopMult int, visit func(fundSite)) {
	cfg := cw.GetConfig()
	if cfg == nil {
		return
	}
	nodeTarget, nodeTargetOK := resolveAddress(cfg.GetContractAddress(), scope)
	// visitValue is the node's value on one call.
	visitValue := func() {
		if v, ok, unknown := resolveAmount(cfg.GetValue(), scope); ok && v.Sign() > 0 || unknown {
			visit(fundSite{
				chain: cfg.GetChainId(), kind: fundValue,
				amount: v, amountOK: ok && v != nil && v.Sign() > 0, amountUnknown: unknown,
				amountImprecise: unknown && resolvedAmountImprecise(cfg.GetValue(), scope),
				loopUnknown:     loopUnknown, loopMult: loopMult,
			})
		}
	}
	calls := cfg.GetMethodCalls()
	if len(calls) == 0 {
		sel, selOK, amt, amtOK, amtUnknown := decodeCall(cfg.GetCallData(), "", nil, scope)
		site := fundSite{
			chain: cfg.GetChainId(), kind: fundCall,
			target: nodeTarget, targetOK: nodeTargetOK,
			selector: sel, selectorOK: selOK,
			amount: amt, amountOK: amtOK, amountUnknown: amtUnknown,
			loopUnknown: loopUnknown, loopMult: loopMult,
		}
		visit(site)
		visitValue()
		return
	}
	for _, mc := range calls {
		target, targetOK := nodeTarget, nodeTargetOK
		if override := strings.TrimSpace(mc.GetContractAddress()); override != "" {
			target, targetOK = resolveAddress(override, scope)
		}
		sel, selOK, amt, amtOK, amtUnknown := decodeCall(mc.GetCallData(), mc.GetMethodName(), mc.GetMethodParams(), scope)
		if !selOK {
			if got, ok := selectorFromABI(cfg.GetContractAbi(), mc.GetMethodName()); ok {
				sel, selOK = got, true
			}
		}
		imprecise := false
		if amtUnknown && len(mc.GetMethodParams()) >= 2 {
			imprecise = resolvedAmountImprecise(mc.GetMethodParams()[1], scope)
		}
		visit(fundSite{
			chain: cfg.GetChainId(), kind: fundCall,
			target: target, targetOK: targetOK,
			selector: sel, selectorOK: selOK,
			amount: amt, amountOK: amtOK, amountUnknown: amtUnknown,
			amountImprecise: imprecise,
			loopUnknown:     loopUnknown, loopMult: loopMult,
		})
		visitValue()
	}
}

func collectEth(et *avsproto.ETHTransferNode, scope fundScope, loopUnknown bool, loopMult int, visit func(fundSite)) {
	cfg := et.GetConfig()
	if cfg == nil {
		return
	}
	rec, recOK := resolveAddress(cfg.GetDestination(), scope)
	amt, amtOK, amtUnknown := resolveAmount(cfg.GetAmount(), scope)
	visit(fundSite{
		chain: cfg.GetChainId(), kind: fundEth,
		recipient: rec, recipientOK: recOK,
		amount: amt, amountOK: amtOK, amountUnknown: amtUnknown,
		amountImprecise: amtUnknown && resolvedAmountImprecise(cfg.GetAmount(), scope),
		loopUnknown:     loopUnknown, loopMult: loopMult,
		userOp: 1,
	})
}

func decodeCall(calldata, method string, params []string, scope fundScope) (sel string, selOK bool, amt *big.Int, amtOK, amtUnknown bool) {
	raw, concrete := resolveString(calldata, scope)
	if concrete {
		data := common.FromHex(raw)
		if len(data) >= 4 && !strings.ContainsAny(raw, "{}$") {
			sel = SelectorFromCalldata(data)
			selOK = sel != "0x00000000"
			if decoded, ok := decodeSpendAmount(data); ok {
				if decoded.Sign() == 0 {
					// Keep the explicit zero for unbounded schedules. It
					// contributes no positive cap, as with method params.
					return sel, selOK, decoded, false, false
				}
				return sel, selOK, decoded, true, false
			}
			if sel == selectorTransfer || sel == selectorApprove {
				return sel, selOK, nil, false, true
			}
			return sel, selOK, nil, false, false
		}
	} else if strings.TrimSpace(calldata) != "" {
		amtUnknown = true
	}
	switch strings.ToLower(strings.TrimSpace(method)) {
	case "transfer":
		sel, selOK = selectorTransfer, true
	case "approve":
		sel, selOK = selectorApprove, true
	default:
		if sel == "" {
			return "", false, nil, false, amtUnknown
		}
		return sel, selOK, nil, false, amtUnknown
	}
	if len(params) >= 2 {
		amt, amtOK, amtUnknown = resolveAmount(params[1], scope)
		return sel, selOK, amt, amtOK, amtUnknown
	}
	return sel, selOK, nil, false, true
}

func decodeTransferAmount(data []byte) (*big.Int, bool) {
	amt, ok := decodeSpendAmount(data)
	if !ok || amt.Sign() <= 0 {
		return nil, false
	}
	return amt, true
}

// decodeSpendAmount is a transfer or approve's amount, zero included. A
// run that reached a send with nothing to move still reached it.
func decodeSpendAmount(data []byte) (*big.Int, bool) {
	if len(data) < 68 {
		return nil, false
	}
	sel := SelectorFromCalldata(data)
	if sel != selectorTransfer && sel != selectorApprove {
		return nil, false
	}
	return new(big.Int).SetBytes(data[36:68]), true
}

func resolveAddress(raw string, scope fundScope) (common.Address, bool) {
	s, ok := resolveString(raw, scope)
	if !ok || !common.IsHexAddress(s) || strings.ContainsAny(s, "{}$") {
		return common.Address{}, false
	}
	addr := common.HexToAddress(s)
	if addr == (common.Address{}) {
		return common.Address{}, false
	}
	return addr, true
}

func resolveAmount(raw string, scope fundScope) (*big.Int, bool, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, false, false
	}
	s, ok := resolveString(raw, scope)
	if !ok {
		return nil, false, true
	}
	if s == "" {
		return nil, false, false
	}
	if strings.EqualFold(s, "max") {
		return nil, false, true
	}
	if n, ok := new(big.Int).SetString(s, 10); ok && n.Sign() == 0 {
		return n, false, false
	}
	n, err := parseCapAmount(s)
	if err != nil {
		return nil, false, true
	}
	return n, true, false
}

func resolveString(raw string, scope fundScope) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", true
	}
	if strings.Contains(raw, "{{") || strings.Contains(raw, "${") {
		if scope.hasValue {
			if v, ok := lookupLoopValue(raw, scope.value); ok {
				return scalarString(v)
			}
		}
		v, ok := lookupSetting(raw, scope.settings)
		if !ok {
			return "", false
		}
		return scalarString(v)
	}
	return raw, true
}

// lookupLoopValue reads {{value}} or {{value.a.b}} from the current loop
// element. A non-scalar {{value}} (an object) is returned as-is; the caller
// leaves it unresolved rather than inventing an address.
func lookupLoopValue(expr string, value any) (any, bool) {
	m := valueRef.FindStringSubmatch(strings.TrimSpace(expr))
	if m == nil {
		return nil, false
	}
	if m[1] == "" {
		return value, true
	}
	cur := value
	for _, key := range strings.Split(m[1], ".") {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		next, ok := obj[key]
		if !ok {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

// scalarString formats a settings leaf. Floats are accepted only when they
// are an exact integer inside the 53-bit mantissa, so a JSON number cannot
// size a cap it cannot represent.
func scalarString(v any) (string, bool) {
	switch n := v.(type) {
	case string:
		return strings.TrimSpace(n), true
	case int:
		return strconv.Itoa(n), true
	case int32:
		return strconv.FormatInt(int64(n), 10), true
	case int64:
		return strconv.FormatInt(n, 10), true
	case uint32:
		return strconv.FormatUint(uint64(n), 10), true
	case uint64:
		return strconv.FormatUint(n, 10), true
	case float32:
		return exactFloatString(float64(n))
	case float64:
		return exactFloatString(n)
	case json.Number:
		return exactIntegerString(string(n))
	default:
		return "", false
	}
}

// exactIntegerString accepts a decimal integer, including one json.Number
// preserved past the 53-bit mantissa. Scientific notation and fractions
// are refused rather than rounded into a cap.
func exactIntegerString(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" || strings.ContainsAny(s, ".eE") {
		return "", false
	}
	n, ok := new(big.Int).SetString(s, 10)
	if !ok || n.Sign() < 0 {
		return "", false
	}
	return n.String(), true
}

// resolvedAmountImprecise reports a settings number that cannot size a cap.
// json.Number is exact. A float64 above the 53-bit mantissa is not, and
// the caller is told to send a decimal string instead.
func resolvedAmountImprecise(raw string, scope fundScope) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" || (!strings.Contains(raw, "{{") && !strings.Contains(raw, "${")) {
		return false
	}
	var v any
	var ok bool
	if scope.hasValue {
		if looked, found := lookupLoopValue(raw, scope.value); found {
			v, ok = looked, true
		}
	}
	if !ok {
		v, ok = lookupSetting(raw, scope.settings)
	}
	if !ok {
		return false
	}
	switch n := v.(type) {
	case float32:
		_, exact := exactFloatString(float64(n))
		return !exact
	case float64:
		_, exact := exactFloatString(n)
		return !exact
	default:
		return false
	}
}

func exactFloatString(n float64) (string, bool) {
	if math.IsNaN(n) || math.IsInf(n, 0) || n != math.Trunc(n) {
		return "", false
	}
	if n > 1<<53 || n < -(1<<53) {
		return "", false
	}
	return strconv.FormatFloat(n, 'f', 0, 64), true
}

func lookupSetting(expr string, settings map[string]any) (any, bool) {
	m := settingRef.FindStringSubmatch(strings.TrimSpace(expr))
	if m == nil || settings == nil {
		return nil, false
	}
	path := m[1]
	if path == "" {
		path = m[2]
	}
	var cur any = settings
	for _, key := range strings.Split(path, ".") {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		cur, ok = obj[key]
		if !ok {
			return nil, false
		}
	}
	return cur, true
}

// loopElements returns the settings list a loop iterates. An input that is
// not a settings list is unknown here. walkFundMoves may still recognize
// the compiled split or batch template; anything else is visited once
// with {{value}} unbound.
func loopElements(cfg *avsproto.LoopNode_Config, settings map[string]any) ([]any, bool) {
	if cfg == nil {
		return nil, false
	}
	v, ok := lookupSetting(cfg.GetInputVariable(), settings)
	if !ok {
		return nil, false
	}
	switch list := v.(type) {
	case []any:
		return list, true
	case []string:
		out := make([]any, len(list))
		for i, s := range list {
			out[i] = s
		}
		return out, true
	default:
		return nil, false
	}
}

func settingsFromTask(task *avsproto.Task) map[string]any {
	if task == nil || task.InputVariables == nil {
		return nil
	}
	v := task.InputVariables["settings"]
	if v == nil {
		return nil
	}
	m, _ := v.AsInterface().(map[string]any)
	return m
}

func addAction(need *WorkflowNeed, target common.Address, selector string) {
	selector = normalizeSelector(selector)
	for i, a := range need.Actions {
		if a.Target != nil && *a.Target == target {
			for _, s := range a.Selectors {
				if normalizeSelector(s) == selector {
					return
				}
			}
			need.Actions[i].Selectors = append(need.Actions[i].Selectors, selector)
			return
		}
	}
	t := target
	need.Actions = append(need.Actions, model.AllowedAction{Target: &t, Selectors: []string{selector}})
}

func addCap(need *WorkflowNeed, token common.Address, amt *big.Int) bool {
	if amt == nil || amt.Sign() <= 0 || amt.Cmp(maxUint256) > 0 {
		return false
	}
	for i, cap := range need.Caps {
		if cap.Token != nil && *cap.Token == token {
			cur, err := parseCapAmount(cap.Amount)
			if err != nil {
				cur = big.NewInt(0)
			}
			cur.Add(cur, amt)
			if cur.Cmp(maxUint256) > 0 {
				return false
			}
			need.Caps[i].Amount = cur.String()
			return true
		}
	}
	t := token
	need.Caps = append(need.Caps, model.ERC20SpendCap{Token: &t, Amount: amt.String()})
	return true
}

func removeCap(need *WorkflowNeed, token common.Address) {
	out := need.Caps[:0]
	for _, cap := range need.Caps {
		if cap.Token != nil && *cap.Token == token {
			continue
		}
		out = append(out, cap)
	}
	need.Caps = out
}

// markUnsizedToken records a token with a send the walk could not size.
func markUnsizedToken(need *WorkflowNeed, token common.Address) {
	for _, have := range need.UnsizedTokens {
		if have == token {
			return
		}
	}
	need.UnsizedTokens = append(need.UnsizedTokens, token)
}

func addNative(need *WorkflowNeed, amt *big.Int) bool {
	if amt == nil || amt.Sign() <= 0 || amt.Cmp(maxUint256) > 0 {
		return false
	}
	if need.NativeSpendCap == nil {
		need.NativeSpendCap = &model.NativeSpendCap{Amount: amt.String()}
		return true
	}
	cur, err := parseCapAmount(need.NativeSpendCap.Amount)
	if err != nil {
		cur = big.NewInt(0)
	}
	cur.Add(cur, amt)
	if cur.Cmp(maxUint256) > 0 {
		return false
	}
	need.NativeSpendCap.Amount = cur.String()
	return true
}

// scaleSpend is per-run amount times the runs still left. A product the
// hooks cannot store is unsized: packing it would wrap, and the summary
// would not be what the chain enforces.
func scaleSpend(perRun *big.Int, runs int64, loopMult int) (*big.Int, bool) {
	if perRun == nil || perRun.Sign() <= 0 || runs <= 0 || perRun.Cmp(maxUint256) > 0 {
		return nil, false
	}
	total := new(big.Int).Mul(perRun, big.NewInt(runs))
	if loopMult > 1 {
		total.Mul(total, big.NewInt(int64(loopMult)))
	}
	if total.Cmp(maxUint256) > 0 {
		return nil, false
	}
	return total, true
}

// selectorFromABI reads the 4-byte selector of method from the node's ABI.
// A swap named exactInputSingle has no calldata; without this it never
// becomes an allowed action.
func selectorFromABI(items []*structpb.Value, method string) (string, bool) {
	method = strings.TrimSpace(method)
	if method == "" || len(items) == 0 {
		return "", false
	}
	rawItems := make([]any, 0, len(items))
	for _, item := range items {
		if item == nil {
			continue
		}
		rawItems = append(rawItems, item.AsInterface())
	}
	if len(rawItems) == 0 {
		return "", false
	}
	encoded, err := json.Marshal(rawItems)
	if err != nil {
		return "", false
	}
	parsed, err := abi.JSON(bytes.NewReader(encoded))
	if err != nil {
		return "", false
	}
	m, ok := parsed.Methods[method]
	if !ok || len(m.ID) < 4 {
		return "", false
	}
	return "0x" + hex.EncodeToString(m.ID[:4]), true
}

func addRecipient(need *WorkflowNeed, addr common.Address) {
	for _, have := range need.NativeRecipients {
		if have != nil && *have == addr {
			return
		}
	}
	a := addr
	need.NativeRecipients = append(need.NativeRecipients, &a)
}

func sortNeed(need *WorkflowNeed) {
	if need == nil {
		return
	}
	for i := range need.Actions {
		sort.Strings(need.Actions[i].Selectors)
	}
	sort.Slice(need.Actions, func(i, j int) bool {
		return strings.ToLower(need.Actions[i].Target.Hex()) < strings.ToLower(need.Actions[j].Target.Hex())
	})
	sort.Slice(need.Caps, func(i, j int) bool {
		return strings.ToLower(need.Caps[i].Token.Hex()) < strings.ToLower(need.Caps[j].Token.Hex())
	})
	sort.Slice(need.NativeRecipients, func(i, j int) bool {
		return strings.ToLower(need.NativeRecipients[i].Hex()) < strings.ToLower(need.NativeRecipients[j].Hex())
	})
}

func actionsFromSet(set map[string]map[string]struct{}) []model.AllowedAction {
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []model.AllowedAction
	for _, key := range keys {
		addr := common.HexToAddress(key)
		sels := make([]string, 0, len(set[key]))
		for s := range set[key] {
			sels = append(sels, s)
		}
		sort.Strings(sels)
		out = append(out, model.AllowedAction{Target: &addr, Selectors: sels})
	}
	return out
}

func actionHasTarget(actions []model.AllowedAction, token common.Address) bool {
	for _, a := range actions {
		if a.Target != nil && *a.Target == token {
			return true
		}
	}
	return false
}

func transferApproveOnly(token common.Address, actions []model.AllowedAction) bool {
	for _, a := range actions {
		if a.Target == nil || *a.Target != token {
			continue
		}
		if len(a.Selectors) == 0 {
			return false
		}
		for _, s := range a.Selectors {
			n := normalizeSelector(s)
			if n != selectorTransfer && n != selectorApprove {
				return false
			}
		}
	}
	return true
}

func dedupeRecipients(in []*common.Address) []*common.Address {
	seen := map[common.Address]struct{}{}
	var out []*common.Address
	for _, r := range in {
		if r == nil || *r == (common.Address{}) {
			continue
		}
		if _, ok := seen[*r]; ok {
			continue
		}
		seen[*r] = struct{}{}
		addr := *r
		out = append(out, &addr)
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].Hex()) < strings.ToLower(out[j].Hex())
	})
	return out
}

func diffGrant(current *model.SessionPolicy, remainder *GrantRemainder, perms SessionPermissions, taskNeeds []*WorkflowNeed, newExpiry int64) PolicyChanges {
	var prev []model.AllowedAction
	prevCaps := map[common.Address]string{}
	var prevExpiry int64
	base := ""
	if current != nil {
		base = current.ID
		prev = current.AllowedActions
		prevExpiry = current.ValidUntil
		if remainder != nil {
			for token, amt := range remainder.ERC20 {
				if amt == nil {
					prevCaps[token] = "0"
					continue
				}
				prevCaps[token] = amt.String()
			}
		} else {
			for _, cap := range policyCaps(current) {
				if cap.Token != nil {
					prevCaps[*cap.Token] = cap.Amount
				}
			}
		}
	}
	kept, added, removed := diffActions(prev, perms.AllowedActions)
	var capChanges []CapChange
	for _, cap := range perms.SpendCaps {
		if cap.Token == nil {
			continue
		}
		prevAmt := prevCaps[*cap.Token]
		if prevAmt == cap.Amount {
			delete(prevCaps, *cap.Token)
			continue
		}
		capChanges = append(capChanges, CapChange{Token: *cap.Token, Amount: cap.Amount, PreviousAmount: prevAmt})
		delete(prevCaps, *cap.Token)
	}
	for token, prevAmt := range prevCaps {
		capChanges = append(capChanges, CapChange{Token: token, Amount: "0", PreviousAmount: prevAmt, Removed: true})
	}
	sort.Slice(capChanges, func(i, j int) bool {
		return strings.ToLower(capChanges[i].Token.Hex()) < strings.ToLower(capChanges[j].Token.Hex())
	})

	var expiry []ExpiryChange
	if prevExpiry > 0 && prevExpiry != newExpiry {
		sort.Slice(taskNeeds, func(i, j int) bool {
			if taskNeeds[i].Name == taskNeeds[j].Name {
				return taskNeeds[i].TaskID < taskNeeds[j].TaskID
			}
			return taskNeeds[i].Name < taskNeeds[j].Name
		})
		for _, need := range taskNeeds {
			expiry = append(expiry, ExpiryChange{
				TaskID:             need.TaskID,
				Name:               displayName(need.Name),
				ValidUntilMs:       newExpiry,
				PreviousValidUntil: prevExpiry,
			})
		}
	}

	ch := PolicyChanges{
		BasePolicyID:   base,
		KeptActions:    kept,
		AddedActions:   added,
		RemovedActions: removed,
		CapChanges:     capChanges,
		ExpiryChanges:  expiry,
	}
	ch.Summary = summaryLines(ch, perms)
	return ch
}

func summaryLines(ch PolicyChanges, perms SessionPermissions) []string {
	var lines []string
	for _, e := range ch.ExpiryChanges {
		lines = append(lines, ExpiryChangeLine(e.Name, time.UnixMilli(e.ValidUntilMs), time.UnixMilli(e.PreviousValidUntil)))
	}
	for _, c := range ch.CapChanges {
		switch {
		case c.Removed:
			lines = append(lines, fmt.Sprintf("Cap %s: removed (was %s)", c.Token.Hex(), c.PreviousAmount))
		case c.PreviousAmount != "":
			lines = append(lines, fmt.Sprintf("Cap %s: %s (was %s)", c.Token.Hex(), c.Amount, c.PreviousAmount))
		default:
			lines = append(lines, fmt.Sprintf("Cap %s: %s", c.Token.Hex(), c.Amount))
		}
	}
	if perms.NativeSpendCap != nil {
		lines = append(lines, fmt.Sprintf("Native cap: %s", perms.NativeSpendCap.Amount))
	}
	lines = append(lines, actionLines("Added", ch.AddedActions)...)
	lines = append(lines, actionLines("Removed", ch.RemovedActions)...)
	lines = append(lines, actionLines("Kept", ch.KeptActions)...)
	if lines == nil {
		lines = []string{}
	}
	return lines
}

func actionLines(verb string, actions []model.AllowedAction) []string {
	var lines []string
	for _, a := range actions {
		if a.Target == nil {
			continue
		}
		sels := append([]string(nil), a.Selectors...)
		sort.Strings(sels)
		for _, s := range sels {
			lines = append(lines, fmt.Sprintf("%s %s %s", verb, a.Target.Hex(), normalizeSelector(s)))
		}
	}
	return lines
}

func diffActions(prev, next []model.AllowedAction) (kept, added, removed []model.AllowedAction) {
	prevSet := actionSet(prev)
	nextSet := actionSet(next)
	kept = actionsInBoth(prevSet, nextSet)
	added = actionsOnly(nextSet, prevSet)
	removed = actionsOnly(prevSet, nextSet)
	return kept, added, removed
}

func actionSet(actions []model.AllowedAction) map[string]map[string]struct{} {
	set := map[string]map[string]struct{}{}
	for _, a := range actions {
		if a.Target == nil {
			continue
		}
		key := strings.ToLower(a.Target.Hex())
		if set[key] == nil {
			set[key] = map[string]struct{}{}
		}
		for _, s := range a.Selectors {
			set[key][normalizeSelector(s)] = struct{}{}
		}
	}
	return set
}

func actionsInBoth(a, b map[string]map[string]struct{}) []model.AllowedAction {
	both := map[string]map[string]struct{}{}
	for target, sels := range a {
		for sel := range sels {
			if _, ok := b[target][sel]; ok {
				if both[target] == nil {
					both[target] = map[string]struct{}{}
				}
				both[target][sel] = struct{}{}
			}
		}
	}
	return actionsFromSet(both)
}

func actionsOnly(a, b map[string]map[string]struct{}) []model.AllowedAction {
	only := map[string]map[string]struct{}{}
	for target, sels := range a {
		for sel := range sels {
			if _, ok := b[target][sel]; ok {
				continue
			}
			if only[target] == nil {
				only[target] = map[string]struct{}{}
			}
			only[target][sel] = struct{}{}
		}
	}
	return actionsFromSet(only)
}

func policyCaps(p *model.SessionPolicy) []model.ERC20SpendCap {
	if p == nil {
		return nil
	}
	if len(p.ERC20SpendCaps) > 0 {
		return p.ERC20SpendCaps
	}
	if p.ERC20SpendCap != nil {
		return []model.ERC20SpendCap{*p.ERC20SpendCap}
	}
	return nil
}

func missingActions(allowed, planned []model.AllowedAction) []model.AllowedAction {
	var calls []PlannedCall
	for _, a := range planned {
		if a.Target == nil {
			continue
		}
		for _, s := range a.Selectors {
			calls = append(calls, PlannedCall{Target: *a.Target, Selector: s})
		}
	}
	missing := MissingGrantCalls(allowed, calls)
	return actionsFromPlanned(missing)
}

func actionsFromPlanned(calls []PlannedCall) []model.AllowedAction {
	set := map[string]map[string]struct{}{}
	for _, c := range calls {
		key := strings.ToLower(c.Target.Hex())
		if set[key] == nil {
			set[key] = map[string]struct{}{}
		}
		set[key][normalizeSelector(c.Selector)] = struct{}{}
	}
	return actionsFromSet(set)
}

func capShortfall(policy *model.SessionPolicy, need *WorkflowNeed) (tokenShort, nativeShort bool) {
	if need == nil || policy == nil {
		return false, false
	}
	have := map[common.Address]*big.Int{}
	for _, cap := range policyCaps(policy) {
		if cap.Token == nil {
			continue
		}
		amt, err := parseCapAmount(cap.Amount)
		if err != nil {
			continue
		}
		have[*cap.Token] = amt
	}
	for _, cap := range need.Caps {
		if cap.Token == nil {
			continue
		}
		want, err := parseCapAmount(cap.Amount)
		if err != nil {
			continue
		}
		got := have[*cap.Token]
		if got == nil || got.Cmp(want) < 0 {
			tokenShort = true
		}
	}
	if need.NativeSpendCap != nil {
		want, err := parseCapAmount(need.NativeSpendCap.Amount)
		if err == nil {
			if policy.NativeSpendCap == nil {
				nativeShort = true
			} else if got, gerr := parseCapAmount(policy.NativeSpendCap.Amount); gerr != nil || got.Cmp(want) < 0 {
				nativeShort = true
			}
		}
	}
	return tokenShort, nativeShort
}

// fillObserved copies the static need and adds each transfer or approve
// the simulation actually ran. The cap is sized from that spend; the
// action is what makes the cap preparable.
func fillObserved(need *WorkflowNeed, saw bool, planned []PlannedCall, tokenSpend map[common.Address]*big.Int, nativeSpend *big.Int, sched SkillSchedule) *WorkflowNeed {
	if need == nil && !saw {
		return nil
	}
	var filled WorkflowNeed
	if need != nil {
		filled = *need
		filled.Actions = append([]model.AllowedAction(nil), need.Actions...)
		filled.Caps = append([]model.ERC20SpendCap(nil), need.Caps...)
		filled.NativeRecipients = append([]*common.Address(nil), need.NativeRecipients...)
		filled.UnsizedTokens = append([]common.Address(nil), need.UnsizedTokens...)
		if need.NativeSpendCap != nil {
			cp := *need.NativeSpendCap
			filled.NativeSpendCap = &cp
		}
	} else {
		filled.HasFundMove = true
	}
	defer sortNeed(&filled)
	if filled.CapCeiling {
		// One observed iteration is not the split or the batch total.
		// Leave the named actions as they are and do not copy the spend.
		filled.CapNeedsInput = true
		return &filled
	}
	for _, call := range planned {
		sel, ok := observedSpendSelector(call)
		if !ok || call.Target == (common.Address{}) {
			continue
		}
		addAction(&filled, call.Target, sel)
		filled.HasFundMove = true
	}
	runs, known := remainingRuns(sched, sched.Crons)
	if !known || runs <= 0 {
		// The walk already flags an unbounded positive or unknown send. Keep
		// report-only targets unsized unless the workflow fixes the token at
		// zero and the observed calls agree.
		if !filled.CapNeedsInput {
			for _, token := range missingSpendCapTokens(&filled, nil) {
				if !onlyFixedZeroSends(&filled, token, planned) {
					filled.CapNeedsInput = true
					break
				}
			}
		}
		return &filled
	}
	for token, perRun := range tokenSpend {
		if perRun == nil || perRun.Sign() <= 0 {
			continue
		}
		if capAmount(&filled, token) != nil {
			continue
		}
		total, ok := scaleSpend(perRun, runs, 1)
		if !ok || !addCap(&filled, token, total) {
			filled.CapNeedsInput = true
			continue
		}
	}
	if filled.NativeSpendCap == nil && nativeSpend != nil && nativeSpend.Sign() > 0 {
		total, ok := scaleSpend(nativeSpend, runs, 1)
		if !ok || !addNative(&filled, total) {
			filled.CapNeedsInput = true
			filled.NativeUnsized = true
		} else {
			filled.NativeUnsized = false
		}
	}
	if !filled.CapNeedsInput {
		return &filled
	}
	if filled.NativeUnsized {
		return &filled
	}
	// Observed totals replace an unsized static amount only when every
	// transfer/approve target now has a number. Otherwise the caller still
	// has to choose the cap.
	for _, a := range filled.Actions {
		if a.Target == nil || !transferApproveOnly(*a.Target, filled.Actions) {
			continue
		}
		if capAmount(&filled, *a.Target) == nil {
			return &filled
		}
	}
	filled.CapNeedsInput = false
	return &filled
}

// onlyFixedZeroSends requires evidence from the workflow itself. Observing
// zero once cannot establish how much another run will spend.
func onlyFixedZeroSends(need *WorkflowNeed, token common.Address, planned []PlannedCall) bool {
	if len(need.unreadNodes) > 0 {
		return false
	}
	found := false
	for asset, send := range need.nodeSends {
		if asset.native || asset.token != token {
			continue
		}
		if send.unsized || send.fixed.Sign() != 0 {
			return false
		}
		found = true
	}
	for _, call := range planned {
		if call.Target == token {
			amount, ok := decodeSpendAmount(call.Calldata)
			if !ok || amount.Sign() != 0 {
				return false
			}
		}
	}
	return found
}

// observedSpendSelector is the transfer or approve the simulation ran.
// Any other call stays out of the cap's action: a router selector is not
// a guess for how the token is spent.
func observedSpendSelector(call PlannedCall) (string, bool) {
	if strings.TrimSpace(call.Selector) != "" {
		sel := normalizeSelector(call.Selector)
		if sel == selectorTransfer || sel == selectorApprove {
			return sel, true
		}
	}
	if len(call.Calldata) >= 4 {
		sel := SelectorFromCalldata(call.Calldata)
		if sel == selectorTransfer || sel == selectorApprove {
			return sel, true
		}
	}
	return "", false
}

// missingSpendCapTokens lists actions that still require an owner-chosen
// cap after accounting for the amounts derived and permissions carried.
func missingSpendCapTokens(need *WorkflowNeed, policy *model.SessionPolicy) []common.Address {
	var tokens []common.Address
	for _, action := range need.Actions {
		if action.Target != nil && needsSpendCap(need, policy, *action.Target) {
			tokens = append(tokens, *action.Target)
		}
	}
	return tokens
}

func needsSpendCap(need *WorkflowNeed, policy *model.SessionPolicy, token common.Address) bool {
	if !transferApproveOnly(token, need.Actions) || capAmount(need, token) != nil {
		return false
	}
	if policy == nil {
		return true
	}
	if tokenCapAmount(policyCaps(policy), token) != nil || !transferApproveOnly(token, policy.AllowedActions) {
		return false
	}
	return !isWalletBudget(policy) || !budgetHasUnmeteredSpend(policy, token)
}

func capAmount(need *WorkflowNeed, token common.Address) *big.Int {
	return tokenCapAmount(need.Caps, token)
}

func tokenCapAmount(caps []model.ERC20SpendCap, token common.Address) *big.Int {
	for _, cap := range caps {
		if cap.Token != nil && *cap.Token == token {
			amt, err := parseCapAmount(cap.Amount)
			if err != nil {
				return nil
			}
			return amt
		}
	}
	return nil
}

func displayName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "Automation"
	}
	return name
}

func nonEmptyID(id string) []string {
	if id == "" {
		return nil
	}
	return []string{id}
}

func policyIDMatches(want string, current *model.SessionPolicy) bool {
	got := ""
	if current != nil {
		got = current.ID
	}
	return strings.EqualFold(strings.TrimSpace(want), got)
}

func newBaseChanged(current *model.SessionPolicy) *PolicyConflictError {
	id := ""
	if current != nil {
		id = current.ID
	}
	return &PolicyConflictError{
		Sentinel: ErrSessionPolicyBaseChanged,
		Code:     SessionPolicyBaseChangedCode,
		Detail:   "the runner's usable grant changed; prepare again",
		PolicyID: id,
	}
}

func permissionsAsPolicy(in SessionPolicyInput) *model.SessionPolicy {
	p := &model.SessionPolicy{
		AllowedActions:            in.Permissions.AllowedActions,
		ERC20SpendCap:             in.Permissions.SpendCap,
		ERC20SpendCaps:            in.Permissions.SpendCaps,
		NativeRecipients:          in.Permissions.NativeRecipients,
		DelegatedNativeRecipients: in.Permissions.DelegatedNativeRecipients,
		NativeSpendCap:            in.Permissions.NativeSpendCap,
		AllowContractRecipient:    in.Permissions.AllowContractRecipient,
		ValidUntil:                in.Permissions.ValidUntilMs,
		ChainID:                   in.ChainID,
		Runner:                    &in.Wallet,
		Status:                    model.SessionPolicyPending,
		Grant:                     &model.SessionGrantAuthorization{},
	}
	return p
}

// classifyRunnerCoverage checks each enabled task against the grant being
// stored. Tasks named in drop are reported and do not block. Any other
// concrete gap blocks the submit. usablePolicyID is the runner's current
// grant when one exists; the unsigned replacement has no id yet.
//
// A cap that fits each task can still be short of their combined remaining
// spend. That check runs only after every individual gap is clear, and it
// skips tasks named in drop. A dropped task is echoed when putting it back
// would make that combined spend exceed the cap.
func classifyRunnerCoverage(in SessionPolicyInput, tasks []*avsproto.Task, now time.Time, usablePolicyID string, opts ...mergeOption) (dropped []string, err error) {
	policy := permissionsAsPolicy(in)
	type coverageRow struct {
		task *avsproto.Task
		need *WorkflowNeed
	}
	rows := make([]coverageRow, 0, len(tasks))
	var priced []*WorkflowNeed
	for _, task := range tasks {
		if task == nil {
			continue
		}
		need := DeriveWorkflowNeeds(task, nil, scheduleFromTask(task, now), in.ChainID)[in.ChainID]
		rows = append(rows, coverageRow{task: task, need: need})
		if need != nil {
			priced = append(priced, need)
		}
	}
	// One price for the whole wallet. Per task would count an install twice
	// and refuse a grant that merged with a single install. An applied
	// grant already paid that install.
	// The permissions are the grant being prepared or submitted: a new
	// entity whose first operation installs it, whatever the current grant.
	cfg := applyMergeOptions(opts)
	install := cfg.installShape(shapeOfPermissions(in.Permissions))
	if _, _, priceErr := priceWalletNativeGas(priced, cfg.fee(in.ChainID), positiveNativeAmount(in.Permissions.NativeSpendCap), &install); priceErr != nil {
		return nil, priceErr
	}
	var blocking []string
	var missing []model.AllowedAction
	var required *WorkflowNeed
	var covered []runnerSpend
	var spared []runnerSpend
	code := SessionPolicyNotCoveringCode
	detail := "this grant would leave an enabled automation uncovered"
	for _, row := range rows {
		task := row.task
		need := row.need
		refusal := CoverageRefusal(policy, need)
		if refusal == nil {
			if need != nil && need.HasFundMove {
				row := runnerSpend{id: task.GetId(), need: need}
				if taskDropped(task.GetId(), in.DropTaskIDs) {
					spared = append(spared, row)
				} else {
					covered = append(covered, row)
				}
			}
			continue
		}
		if taskDropped(task.GetId(), in.DropTaskIDs) {
			dropped = append(dropped, task.GetId())
			continue
		}
		blocking = append(blocking, task.GetId())
		missing = append(missing, refusal.Missing...)
		if required == nil {
			required = refusal.Required
		}
		if refusal.Code == SessionPolicyTargetUnresolvedCode {
			code = SessionPolicyTargetUnresolvedCode
			detail = refusal.Detail
		}
	}
	if len(blocking) > 0 {
		if code == SessionPolicyTargetUnresolvedCode && len(blocking) > 1 {
			detail = "enabled automations move funds to a target the grant cannot resolve"
		}
		return dropped, &PolicyConflictError{
			Sentinel:        ErrSessionPolicyNotCovering,
			Code:            code,
			Detail:          detail,
			PolicyID:        usablePolicyID,
			AffectedTaskIDs: blocking,
			Missing:         missing,
			Required:        required,
		}
	}
	if ids, over := combinedSpendShortfall(policy, covered); over {
		return dropped, &PolicyConflictError{
			Sentinel:        ErrSessionPolicyNotCovering,
			Code:            SessionPolicyNotCoveringCode,
			Detail:          combinedSpendShortDetail,
			PolicyID:        usablePolicyID,
			AffectedTaskIDs: ids,
		}
	}
	for _, extra := range spared {
		trial := append(append([]runnerSpend{}, covered...), extra)
		if _, over := combinedSpendShortfall(policy, trial); over {
			dropped = append(dropped, extra.id)
		}
	}
	return dropped, nil
}

const combinedSpendShortDetail = "this grant's spend cap is below the combined remaining spend of enabled automations"

// runnerSpend is one enabled task whose own need fits the grant.
type runnerSpend struct {
	id   string
	need *WorkflowNeed
}

// combinedSpendShortfall reports tasks whose tokens or native value, added
// together, exceed the grant. Ids stay in task order. A sum above uint256
// cannot fit any legal cap.
func combinedSpendShortfall(policy *model.SessionPolicy, tasks []runnerSpend) (ids []string, short bool) {
	tokenSum := map[common.Address]*big.Int{}
	var nativeSum *big.Int
	type spendRow struct {
		id     string
		tokens map[common.Address]struct{}
		native bool
	}
	var rows []spendRow
	for _, task := range tasks {
		if task.need == nil {
			continue
		}
		row := spendRow{id: task.id, tokens: map[common.Address]struct{}{}}
		for _, cap := range task.need.Caps {
			if cap.Token == nil {
				continue
			}
			amt, err := parseCapAmount(cap.Amount)
			if err != nil {
				continue
			}
			sum := tokenSum[*cap.Token]
			if sum == nil {
				sum = new(big.Int)
				tokenSum[*cap.Token] = sum
			}
			sum.Add(sum, amt)
			row.tokens[*cap.Token] = struct{}{}
		}
		if task.need.NativeSpendCap != nil {
			amt, err := parseCapAmount(task.need.NativeSpendCap.Amount)
			if err == nil {
				if nativeSum == nil {
					nativeSum = new(big.Int)
				}
				nativeSum.Add(nativeSum, amt)
				row.native = true
			}
		}
		if len(row.tokens) > 0 || row.native {
			rows = append(rows, row)
		}
	}
	if len(rows) == 0 {
		return nil, false
	}
	have := map[common.Address]*big.Int{}
	for _, cap := range policyCaps(policy) {
		if cap.Token == nil {
			continue
		}
		amt, err := parseCapAmount(cap.Amount)
		if err != nil {
			continue
		}
		have[*cap.Token] = amt
	}
	shortTokens := map[common.Address]bool{}
	for token, sum := range tokenSum {
		if sum.Cmp(maxUint256) > 0 {
			shortTokens[token] = true
			continue
		}
		got := have[token]
		if got == nil || got.Cmp(sum) < 0 {
			shortTokens[token] = true
		}
	}
	nativeShort := false
	if nativeSum != nil && (nativeSum.Cmp(maxUint256) > 0 || policy == nil || policy.NativeSpendCap == nil) {
		nativeShort = true
	} else if nativeSum != nil {
		got, err := parseCapAmount(policy.NativeSpendCap.Amount)
		if err != nil || got.Cmp(nativeSum) < 0 {
			nativeShort = true
		}
	}
	if len(shortTokens) == 0 && !nativeShort {
		return nil, false
	}
	for _, row := range rows {
		hit := row.native && nativeShort
		if !hit {
			for token := range row.tokens {
				if shortTokens[token] {
					hit = true
					break
				}
			}
		}
		if hit {
			ids = append(ids, row.id)
		}
	}
	return ids, true
}

// tasksExceptDropped removes tasks the client named in dropTaskIds. The
// merged grant does not include their spend, and submit must receive the
// same ids or it refuses them as uncovered.
func tasksExceptDropped(tasks []*avsproto.Task, drop []string) (kept []*avsproto.Task, dropped []string) {
	return partitionDroppedTasks(tasks, func(task *avsproto.Task) bool { return taskDropped(task.GetId(), drop) })
}

func budgetTasksExceptDropped(tasks []*avsproto.Task, drop []string, chainID int64) (kept []*avsproto.Task, dropped []string) {
	return partitionDroppedTasks(tasks, func(task *avsproto.Task) bool {
		return taskDropped(task.GetId(), drop) && usesBudgetChain(&model.Workflow{Task: task}, chainID)
	})
}

func usesBudgetChain(task *model.Workflow, chainID int64) bool {
	return slices.Contains(billableExecutionChainIDs(task), chainID)
}

func partitionDroppedTasks(tasks []*avsproto.Task, shouldDrop func(*avsproto.Task) bool) (kept []*avsproto.Task, dropped []string) {
	for _, task := range tasks {
		if task == nil {
			continue
		}
		if shouldDrop(task) {
			if id := strings.TrimSpace(task.GetId()); id != "" {
				dropped = append(dropped, id)
			}
			continue
		}
		kept = append(kept, task)
	}
	return kept, dropped
}

func unresolvedTargetConflict(needs []*WorkflowNeed) *PolicyConflictError {
	var ids []string
	var first *WorkflowNeed
	for _, need := range needs {
		if need == nil {
			continue
		}
		if first == nil {
			first = need
		}
		if id := strings.TrimSpace(need.TaskID); id != "" {
			ids = append(ids, id)
		}
	}
	detail := "moves funds to a target the grant cannot resolve"
	if len(ids) > 1 {
		detail = "enabled automations move funds to a target the grant cannot resolve"
	} else if first != nil {
		detail = fmt.Sprintf("%s moves funds to a target the grant cannot resolve", displayName(first.Name))
	}
	return &PolicyConflictError{
		Sentinel:        ErrSessionPolicyNotCovering,
		Code:            SessionPolicyTargetUnresolvedCode,
		Detail:          detail,
		AffectedTaskIDs: ids,
		Required:        first,
	}
}

func taskDropped(id string, drop []string) bool {
	for _, d := range drop {
		if strings.EqualFold(strings.TrimSpace(d), id) {
			return true
		}
	}
	return false
}

// enabledTasksForRunner lists this owner and runner's task-index keys.
// It does not scan the whole database.
func (n *Engine) enabledTasksForRunner(owner, wallet common.Address) ([]*model.Workflow, error) {
	return n.enabledTasksForRunnerMatching(owner, wallet, nil, nil)
}

func (n *Engine) enabledTasksForRunnerMatching(owner, wallet common.Address, include func(string) bool, deletedIndex func([]byte)) ([]*model.Workflow, error) {
	if n == nil || n.db == nil {
		return nil, fmt.Errorf("storage unavailable")
	}
	var prefixes []string
	for _, b := range n.chainSmartWalletPrefixesBytes(owner, wallet) {
		prefixes = append(prefixes, string(b))
	}
	keys, err := n.db.ListKeysMulti(prefixes)
	if err != nil {
		return nil, err
	}
	var out []*model.Workflow
	for _, key := range keys {
		parsed, perr := ParseUserTaskKey([]byte(key))
		if perr != nil && !errors.Is(perr, ErrLegacyKey) {
			return nil, fmt.Errorf("task index %s: %w", key, perr)
		}
		if include != nil && !include(parsed.TaskID) {
			continue
		}
		statusValue, err := n.db.GetKey([]byte(key))
		if deletedIndex != nil && errors.Is(err, badger.ErrKeyNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("task index %s: %w", key, err)
		}
		statusInt, convErr := strconv.Atoi(string(statusValue))
		if convErr != nil {
			return nil, fmt.Errorf("task index %s: %w", key, convErr)
		}
		if avsproto.TaskStatus(statusInt) != avsproto.TaskStatus_Enabled {
			continue
		}
		raw, err := n.db.GetKey(n.findTaskKey(parsed.TaskID, avsproto.TaskStatus_Enabled))
		if deletedIndex != nil && errors.Is(err, badger.ErrKeyNotFound) {
			// Settlement holds workflowStatusMu. Only remove an index if all
			// status buckets confirm the workflow was deleted.
			_, lookupErr := n.GetWorkflowByID(parsed.TaskID)
			switch status.Code(lookupErr) {
			case codes.NotFound:
				deletedIndex([]byte(key))
			case codes.OK:
			default:
				return nil, lookupErr
			}
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("loading enabled task %s: %w", parsed.TaskID, err)
		}
		task := model.NewWorkflow()
		if err := task.FromStorageData(raw); err != nil {
			return nil, fmt.Errorf("decoding enabled task %s: %w", parsed.TaskID, err)
		}
		task.Id = parsed.TaskID
		if task.Status != avsproto.TaskStatus_Enabled {
			continue
		}
		out = append(out, task)
	}
	return out, nil
}

// authorizationRank orders simulate statuses when a workflow spans chains.
// An unresolved target on one chain must not hide a missing grant or an
// observed call the grant does not allow on another. One chain still
// decides inside BuildAuthorization, which returns no_grant first.
func authorizationRank(status string) int {
	switch status {
	case AuthNotCovered:
		return 7
	case AuthNoGrant:
		return 6
	case AuthTargetUnresolved:
		return 5
	case AuthCapNeedsInput:
		return 4
	case AuthCapTooLow:
		return 3
	case AuthExpiresTooSoon:
		return 2
	default:
		return 1
	}
}

// simulatePerRun is one run's need on chainID: the static walk sized for a
// single run (budgetNeedForTask), completed with what this simulation sent
// on chainID. A send on another network is that network's. It is never a
// run-count multiple. Its gas is priced by the caller once the network's
// grant is known (pricePerRunGas). Nil when the workflow moves no funds.
func simulatePerRun(task *avsproto.Task, settings map[string]any, chainID int64, reports *simulationGrantReports, now time.Time) *WorkflowNeed {
	if now.IsZero() {
		now = time.Now()
	}
	var need *WorkflowNeed
	if task != nil {
		need = budgetNeedForTask(task, settings, chainID, now)
	}
	sends := reports.lookup(chainID).runSends()
	saw := len(sends) > 0
	if (need == nil || !need.HasFundMove) && !saw {
		return nil
	}
	planned, tokens, native := runTotals(sends)
	filled := fillObserved(need, saw, planned, tokens, native, SkillSchedule{MaxExecution: 1, Now: now})
	if filled == nil {
		return nil
	}
	completePerRun(filled, need, sends)
	return filled
}

// runTotals is sends the way fillObserved reads a simulation: the calls,
// each token's transfers and approves, and the ETH sent.
func runTotals(sends []runSend) ([]PlannedCall, map[common.Address]*big.Int, *big.Int) {
	var planned []PlannedCall
	tokens := map[common.Address]*big.Int{}
	native := big.NewInt(0)
	for _, send := range sends {
		if send.call != nil {
			planned = append(planned, *send.call)
		}
		for asset, amount := range sendAmounts(send) {
			if asset.native {
				native.Add(native, amount)
				continue
			}
			if tokens[asset.token] == nil {
				tokens[asset.token] = big.NewInt(0)
			}
			tokens[asset.token].Add(tokens[asset.token], amount)
		}
	}
	return planned, tokens, native
}

// sendAmounts is what one send moved, keyed by its node: a token's
// transfer or approve, and ETH sent. A transfer, approve or ETH transfer
// of zero is recorded too, since the run reached it.
func sendAmounts(send runSend) map[nodeAsset]*big.Int {
	out := map[nodeAsset]*big.Int{}
	if send.sent != nil {
		out[nodeAsset{node: send.node, native: true}] = send.sent
	}
	if send.call == nil {
		return out
	}
	if amount, ok := decodeSpendAmount(send.call.Calldata); ok {
		out[nodeAsset{node: send.node, token: send.call.Target}] = amount
	}
	if send.call.Value != nil && send.call.Value.Sign() > 0 {
		out[nodeAsset{node: send.node, native: true}] = send.call.Value
	}
	return out
}

// runAmounts is one run's amount of each token, and of ETH, keyed with no
// node. A node's sized sends count whether or not this run reached them,
// for example on a branch it didn't take. A node with a send the walk
// could not size counts what it sent in this run, and so do a node's
// tokens when it has a call the walk could not read (unread): its fixed
// token sends are not its whole amount. Its ETH still comes from the
// node's value. A nil total marks a split or batch ceiling, an unreached
// unsized send, or a sum past uint256. Other assets keep their amounts.
func runAmounts(walked map[nodeAsset]*nodeSend, unread map[string]bool, sends []runSend) map[nodeAsset]*big.Int {
	ran := map[nodeAsset]*big.Int{}
	for _, send := range sends {
		for key, amount := range sendAmounts(send) {
			if ran[key] == nil {
				ran[key] = big.NewInt(0)
			}
			ran[key].Add(ran[key], amount)
		}
	}
	totals := map[nodeAsset]*big.Int{}
	unknown := map[nodeAsset]bool{}
	add := func(key nodeAsset, amount *big.Int) {
		asset := nodeAsset{token: key.token, native: key.native}
		if totals[asset] == nil {
			totals[asset] = big.NewInt(0)
		}
		totals[asset].Add(totals[asset], amount)
	}
	for key, walk := range walked {
		switch {
		case walk.ceiling:
			add(key, big.NewInt(0))
			unknown[nodeAsset{token: key.token, native: key.native}] = true
		case !walk.unsized && (key.native || !unread[key.node]):
			add(key, walk.fixed)
		case ran[key] != nil:
			add(key, ran[key])
		default:
			add(key, big.NewInt(0))
			unknown[nodeAsset{token: key.token, native: key.native}] = true
		}
	}
	for key, amount := range ran {
		if walked[key] == nil {
			add(key, amount)
		}
	}
	out := map[nodeAsset]*big.Int{}
	for asset, total := range totals {
		if unknown[asset] || total.Cmp(maxUint256) > 0 {
			out[asset] = nil
			continue
		}
		out[asset] = total
	}
	return out
}

// completePerRun gives each token and ETH one run's whole amount
// (runAmounts), or lists it as having none. fillObserved adds no observed
// action under a ceiling, so a token sized here gets its action too.
func completePerRun(filled, static *WorkflowNeed, sends []runSend) {
	unsized := map[common.Address]bool{}
	nativeUnknown := false
	var walked map[nodeAsset]*nodeSend
	var unread map[string]bool
	if static != nil {
		for _, token := range static.UnsizedTokens {
			unsized[token] = true
		}
		nativeUnknown = static.NativeUnsized
		walked = static.nodeSends
		unread = static.unreadNodes
	}
	for _, send := range sends {
		if send.call == nil || send.call.Target == (common.Address{}) {
			continue
		}
		if selector, ok := observedSpendSelector(*send.call); ok {
			addAction(filled, send.call.Target, selector)
			filled.HasFundMove = true
		}
	}
	for asset, amount := range runAmounts(walked, unread, sends) {
		if asset.native {
			// runAmounts has one combined ETH entry across all nodes.
			nativeUnknown = amount == nil
			filled.NativeSpendCap = nil
			if amount != nil && amount.Sign() > 0 {
				filled.NativeSpendCap = &model.NativeSpendCap{Amount: amount.String()}
			}
			continue
		}
		removeCap(filled, asset.token)
		if amount == nil {
			unsized[asset.token] = true
			continue
		}
		delete(unsized, asset.token)
		if amount.Sign() > 0 {
			addCap(filled, asset.token, amount)
		}
	}
	var tokens []common.Address
	for token := range unsized {
		removeCap(filled, token)
		tokens = append(tokens, token)
	}
	sort.Slice(tokens, func(i, j int) bool { return tokens[i].Hex() < tokens[j].Hex() })
	filled.UnsizedTokens = tokens
	filled.NativeUnsized = nativeUnknown
	if nativeUnknown {
		filled.NativeSpendCap = nil
	}
	if len(unsized) > 0 || nativeUnknown {
		filled.CapNeedsInput = true
	}
}

// perRunUnsized lists the tokens one run sends without an amount, in
// address order, and whether its ETH sent has none. completePerRun
// sizes the sends; withPerRun adds any new token caps the owner must choose.
func perRunUnsized(need *WorkflowNeed) ([]common.Address, bool) {
	if need == nil {
		return nil, false
	}
	tokens := append([]common.Address(nil), need.UnsizedTokens...)
	sort.Slice(tokens, func(i, j int) bool { return tokens[i].Hex() < tokens[j].Hex() })
	return tokens, need.NativeUnsized
}

// pricePerRunGas folds one run's self-funded gas into perRun the way the
// create check charges it per run: steady UserOps at the network's fee
// assumption, on a network that does not sponsor gas, when the run sends
// ETH or the wallet's grant already caps ETH. NativeGasWei is that part of
// NativeSpendCap, so NativeSpendCap less NativeGasWei is the ETH one run
// sends. The wallet's one install is not included: the grant's own
// preparation prices it. A send whose UserOp count is unknown (a loop over
// an earlier step's output) adds no gas, as at create. A run that sends no
// ETH can end with a NativeSpendCap that is gas alone.
func (n *Engine) pricePerRunGas(perRun *WorkflowNeed, policy *model.SessionPolicy, chainID int64, policyErr error) {
	if n == nil || perRun == nil {
		return
	}
	perRun.priceFee = n.selfFundedGrantFee(chainID)
	if perRun.priceFee == nil {
		return
	}
	// A token-only run charges gas if the existing grant caps ETH. An
	// unreadable policy leaves that native amount unknown.
	if policyErr != nil && perRun.NativeSpendCap == nil && (perRun.NativeSendOps > 0 || perRun.NativeValueOps > 0) {
		perRun.NativeUnsized = true
		perRun.CapNeedsInput = true
		return
	}
	if err := priceDraftNativeGas(perRun, policy); err != nil {
		perRun.NativeSpendCap = nil
		perRun.NativeUnsized = true
		perRun.CapNeedsInput = true
		if n.logger != nil {
			n.logger.Debug("Could not size one run's native budget including gas", "chain_id", chainID, "error", err)
		}
	}
}

// withPerRun attaches one run's need to a verdict.
func withPerRun(auth *SessionAuthorization, perRun *WorkflowNeed, policy *model.SessionPolicy) *SessionAuthorization {
	if auth == nil || perRun == nil {
		return auth
	}
	// Keep genuinely unknown amounts from completePerRun even for a covered
	// token. A known zero needs owner input only to establish a new cap.
	for _, token := range missingSpendCapTokens(perRun, policy) {
		markUnsizedToken(perRun, token)
		perRun.CapNeedsInput = true
	}
	auth.PerRun = perRun
	auth.PerRunUnsizedTokens, auth.PerRunNativeUnsized = perRunUnsized(perRun)
	return auth
}

// fillSimulateAuthorization writes the opt-in verdict onto the context
// the handler allocated. Enforce mode leaves it unset.
func (n *Engine) fillSimulateAuthorization(ctx context.Context, user *model.User, task *model.Workflow, vm *VM, chainID int64) {
	auth := SimulateAuthFrom(ctx)
	if auth == nil || !auth.Report || task == nil || task.Task == nil {
		return
	}
	sched := scheduleFromTask(task.Task, time.Now())
	if auth.MaxExecution > 0 {
		sched.MaxExecution = auth.MaxExecution
	}
	if auth.StartAt != 0 {
		sched.StartAt = auth.StartAt
	}
	if auth.ExpiredAt != 0 {
		sched.ExpiredAt = auth.ExpiredAt
	}
	var settings map[string]any
	if vm != nil && vm.vars != nil {
		if raw, ok := vm.vars["settings"].(map[string]any); ok {
			settings = raw
		}
	}
	if chainID <= 0 && n != nil {
		chainID = n.defaultChainID()
	}
	needs := DeriveWorkflowNeeds(task.Task, settings, sched, chainID)
	// Price after BuildAuthorization has applied observed spend and chosen
	// the policy. The fee rides the need into that call.
	for chain, need := range needs {
		if need == nil || n == nil {
			continue
		}
		need.priceFee = n.selfFundedGrantFee(chain)
	}
	var reports *simulationGrantReports
	if vm != nil {
		reports = vm.sessionGrantReport
	}
	// One run's need, whatever the grant: the caller sizes a budget
	// proposal from it, never from Required's run-count total. It is for
	// the network this simulation ran on, whichever chain's verdict is
	// reported, and reads only the sends made on that network. A workflow
	// on one other chain keeps that chain, as its verdict does. Its ETH
	// includes one run's self-funded gas once that network's grant is known
	// (pricePerRunGas).
	perRunChain := chainID
	if len(needs) == 1 {
		for chain := range needs {
			perRunChain = chain
		}
	}
	perRun := simulatePerRun(task.Task, settings, perRunChain, reports, sched.Now)
	if len(needs) == 0 {
		report := reports.lookup(chainID)
		var policy *model.SessionPolicy
		if report != nil {
			policy, _, _, _, _, _, _, _, _ = report.snapshot()
		}
		n.pricePerRunGas(perRun, policy, perRunChain, nil)
		auth.Result = withPerRun(BuildAuthorization(nil, nil, report, sched), perRun, policy)
		return
	}
	policyFor := func(chain int64) (*model.SessionPolicy, error) {
		if report := reports.lookup(chain); report != nil {
			if policy, _, _, _, _, _, _, _, _ := report.snapshot(); policy != nil {
				return policy, nil
			}
		}
		if vm != nil && vm.db != nil && user != nil {
			if sender := getAASenderAddress(vm); sender != nil {
				return ActiveSessionPolicyForWallet(vm.db, chain, user.Address, *sender)
			}
		}
		return nil, nil
	}
	// Price the simulated chain before another chain's lookup can end the
	// verdict. Reuse its lookup when assessing coverage on the same chain.
	var perRunPolicy *model.SessionPolicy
	var perRunPolicyErr error
	if perRun != nil || needs[perRunChain] != nil {
		perRunPolicy, perRunPolicyErr = policyFor(perRunChain)
		n.pricePerRunGas(perRun, perRunPolicy, perRunChain, perRunPolicyErr)
	}
	// Chains in a fixed order, so equally severe verdicts never depend on
	// map order. On a tie the simulated network's verdict wins.
	chains := make([]int64, 0, len(needs))
	for chain := range needs {
		chains = append(chains, chain)
	}
	sort.Slice(chains, func(i, j int) bool { return chains[i] < chains[j] })
	var worst *SessionAuthorization
	worstChain := int64(0)
	for _, chain := range chains {
		need := needs[chain]
		if need == nil || !need.HasFundMove {
			continue
		}
		chainReport := reports.lookup(chain)
		policy, err := perRunPolicy, perRunPolicyErr
		if chain != perRunChain {
			policy, err = policyFor(chain)
		}
		if err != nil {
			auth.Result = withPerRun(&SessionAuthorization{Status: AuthNoGrant, Detail: err.Error(), Required: need}, perRun, perRunPolicy)
			return
		}
		var got *SessionAuthorization
		if isWalletBudget(policy) {
			got = n.buildBudgetAuthorization(policy, task.Task, settings, chainReport, sched)
		} else {
			got = BuildAuthorization(policy, need, chainReport, sched)
		}
		// BuildAuthorization judges coverage only. A grant made for a signer
		// this gateway no longer holds cannot execute, so it is no usable
		// grant: the client's grant step, with the same requirement.
		effective := policy
		if effective == nil && chainReport != nil {
			effective, _, _, _, _, _, _, _, _ = chainReport.snapshot()
		}
		if n.sessionSignerRetired(effective) {
			required := got.Required
			if required == nil {
				required = need
			}
			got = &SessionAuthorization{
				Status:   AuthNoGrant,
				Detail:   "the grant was made for a session signer this gateway no longer uses; grant again",
				PolicyID: effective.ID,
				Required: required,
			}
		}
		rank, worstRank := authorizationRank(got.Status), 0
		if worst != nil {
			worstRank = authorizationRank(worst.Status)
		}
		if worst == nil || rank > worstRank || (rank == worstRank && chain == chainID && worstChain != chainID) {
			worst = got
			worstChain = chain
		}
	}
	if worst == nil {
		worst = BuildAuthorization(nil, nil, reports.lookup(chainID), sched)
	}
	// Required follows the worst verdict. PerRun uses the policy on the network it sizes.
	auth.Result = withPerRun(worst, perRun, perRunPolicy)
}

func (n *Engine) sessionPolicyDeployCheckEnabled() bool {
	return n != nil && n.config != nil && n.config.SessionPolicyDeployCheck
}

// enforceSessionPolicyDeployCheck refuses create and resume when the flag
// is on and the runner's grant does not cover this workflow. The flag
// defaults off, so a nil engine config is a no-op.
//
// An expired grant on a fund-moving workflow is SESSION_POLICY_EXPIRED,
// including when the workflow has no computable end. That check stays in
// this caller. CoverageRefusal is also submit and carry, and an expired
// grant still has to count there. A grant with no recorded expiry is not
// expired. A notification-only workflow never reaches the check.
//
// A live grant whose signer is not this gateway's session signer is
// SESSION_POLICY_SIGNER_RETIRED: covering the workflow does not let the
// gateway sign for it. Expiry outranks it when both apply, since either way
// the owner grants again; an unreadable target outranks both.
//
// Chains are visited in chain-id order. The first expired grant owns the
// response: its policy id and its chain's need. An earlier chain's coverage
// gap must not stay in required or missing, or a client renewing that
// policy id would sign the wrong actions.
//
// An unreadable fund-moving target outranks expiry on any chain, even
// when that target's own grant is still live. No new grant can name a
// target the workflow cannot read, so the refusal stays
// SESSION_POLICY_TARGET_UNRESOLVED, also when another chain has an
// ordinary coverage gap. Without an unreadable target, an ordinary gap
// still loses to expiry or a retired signer: the owner grants again, then
// meets that gap.
//
// Needs are derived before any lock: the cron walk reads only the task
// being saved. On success the returned function holds sessionAuthorityLock
// for every Modular Account v2 chain this workflow moves funds on, and the
// caller must persist the task before releasing it. A concurrent submit on
// one of those chains then sees the new task. The function is safe to call
// more than once. A refusal or a storage error releases the locks before
// returning.
func (n *Engine) enforceSessionPolicyDeployCheck(user *model.User, task *model.Workflow) (func(), error) {
	noop := func() {}
	if !n.sessionPolicyDeployCheckEnabled() || task == nil || task.Task == nil {
		return noop, nil
	}
	needs := DeriveWorkflowNeeds(task.Task, nil, scheduleFromTask(task.Task, time.Now()), n.defaultChainID())
	chains := make([]int64, 0, len(needs))
	for chainID, need := range needs {
		if need != nil && need.HasFundMove {
			chains = append(chains, chainID)
		}
	}
	if len(chains) == 0 {
		return noop, nil
	}
	if !common.IsHexAddress(task.SmartWalletAddress) {
		return noop, fmt.Errorf("%w: workflow has no runner", ErrSessionPolicyNotCovering)
	}
	if user == nil {
		return noop, fmt.Errorf("%w: workflow has no owner", ErrSessionPolicyNotCovering)
	}
	runner := common.HexToAddress(task.SmartWalletAddress)
	sort.Slice(chains, func(i, j int) bool { return chains[i] < chains[j] })

	type checkedChain struct {
		chain int64
		need  *WorkflowNeed
	}
	var mav2 []checkedChain
	for _, chainID := range chains {
		cfg := n.ResolveSmartWalletConfig(chainID)
		if cfg == nil {
			if n.logger != nil {
				n.logger.Warn("session policy deploy check: chain has no smart wallet config",
					"chain_id", chainID, "task_id", task.GetId())
			}
			return noop, fmt.Errorf("%w: chain %d has no smart wallet config", ErrSessionPolicyNotCovering, chainID)
		}
		mav2 = append(mav2, checkedChain{chain: chainID, need: needs[chainID]})
	}
	if len(mav2) == 0 {
		return noop, nil
	}

	// Shards are shared. Two chains can hash to one mutex, and locking
	// that mutex twice on this goroutine deadlocks. Distinct shards are
	// taken in shard-index order so two multi-chain creates cannot cross.
	chainIDs := make([]int64, len(mav2))
	for i, item := range mav2 {
		chainIDs[i] = item.chain
	}
	locks := orderedSessionLocks(chainIDs, user.Address, runner)
	var held []*sync.RWMutex
	released := false
	unlock := func() {
		if released {
			return
		}
		released = true
		for i := len(held) - 1; i >= 0; i-- {
			held[i].Unlock()
		}
		held = nil
	}
	for _, mu := range locks {
		mu.Lock()
		held = append(held, mu)
	}

	var blocking []string
	var missing []model.AllowedAction
	var required *WorkflowNeed
	var policyID string
	var expiredUntil int64
	var unresolvedRefusal *PolicyConflictError
	var retiredPolicyID string
	var retiredNeed *WorkflowNeed
	beatExpiry := false
	refusals := 0
	now := time.Now()
	for _, item := range mav2 {
		// The write lock is already held. ActiveSessionPolicyForWallet
		// would take the same mutex's read lock and deadlock.
		policy, err := activeSessionPolicyLocked(n.db, item.chain, user.Address, runner)
		if err != nil {
			unlock()
			return noop, err
		}
		// Price after the grant is known. An ERC-20 workflow on a runner
		// that already has a native cap still burns that cap. An applied
		// grant does not pay the install premium again.
		applied := policy != nil && policy.Grant.Applied()
		var policyCap *model.NativeSpendCap
		if policy != nil {
			policyCap = policy.NativeSpendCap
		}
		force := positiveNativeAmount(policyCap) || needsInstallNative([]*WorkflowNeed{item.need})
		var install *grantGasShape
		if !applied {
			// The pending grant's install as prepare priced it, or this
			// automation's own when no grant exists.
			shape := pendingInstallShape(policy)
			if policy == nil {
				shape = shapeOfNeed(item.need)
			}
			install = &shape
		}
		if _, _, priceErr := priceWalletNativeGas([]*WorkflowNeed{item.need}, n.selfFundedGrantFee(item.chain), force, install); priceErr != nil {
			unlock()
			return noop, priceErr
		}
		// Expired() is false for a nil policy and for ValidUntil == 0.
		// Those stay on CoverageRefusal, which is also what submit and
		// carry use. An already-closed grant is "grant again", unless the
		// target itself cannot be read: re-signing does not fix that.
		if item.need != nil && item.need.HasFundMove && policy.Expired(now) && !item.need.Unresolved {
			refusals++
			if item.need.TaskID != "" {
				blocking = append(blocking, item.need.TaskID)
			}
			// The first expired grant replaces whatever an earlier
			// coverage gap already stored. Later chains keep their
			// task ids, but they do not take this policy's need.
			if expiredUntil == 0 {
				expiredUntil = policy.ValidUntil
				policyID = policy.ID
				required = item.need
			}
			continue
		}
		// A grant whose signer this gateway no longer holds cannot execute,
		// however well it covers the workflow. Like expiry, the remedy is
		// granting again, and the same unreadable-target exception applies.
		retired := n.sessionSignerRetired(policy)
		if item.need != nil && item.need.HasFundMove && retired && !item.need.Unresolved {
			refusals++
			if item.need.TaskID != "" {
				blocking = append(blocking, item.need.TaskID)
			}
			if retiredPolicyID == "" {
				retiredPolicyID = policy.ID
				retiredNeed = item.need
			}
			continue
		}
		if item.need != nil && item.need.Unresolved && (policy.Expired(now) || retired) {
			beatExpiry = true
		}
		refusal := CoverageRefusal(policy, item.need)
		if refusal == nil {
			continue
		}
		refusals++
		if item.need != nil && item.need.TaskID != "" {
			blocking = append(blocking, item.need.TaskID)
		}
		missing = append(missing, refusal.Missing...)
		if required == nil {
			required = refusal.Required
		}
		if expiredUntil == 0 && refusal.PolicyID != "" {
			policyID = refusal.PolicyID
		}
		if refusal.Code == SessionPolicyTargetUnresolvedCode && unresolvedRefusal == nil {
			unresolvedRefusal = refusal
		}
	}
	if refusals == 0 {
		return unlock, nil
	}
	unlock()
	// A grant-again refusal (expiry or a retired signer) must not win over an
	// unreadable target, whether it sits on the target's own chain
	// (beatExpiry) or another one, and even beside an ordinary gap: the owner
	// would re-sign and then hit the same unreadable target. Without one, an
	// unreadable target stays an ordinary coverage gap.
	grantAgain := expiredUntil > 0 || retiredPolicyID != "" || beatExpiry
	code := SessionPolicyNotCoveringCode
	detail := "this workflow's fund-moving steps are outside the runner's usable grant"
	if unresolvedRefusal != nil && grantAgain {
		code = SessionPolicyTargetUnresolvedCode
		detail = unresolvedRefusal.Detail
		// The response names the unreadable target's grant. A grant-again
		// policy is not the one to renew, and other chains' gaps belong to
		// other grants, so neither may leak into policyId or required.
		policyID = unresolvedRefusal.PolicyID
		if unresolvedRefusal.Required != nil {
			required = unresolvedRefusal.Required
		}
		missing = nil
	} else if expiredUntil > 0 {
		code = SessionPolicyExpiredCode
		detail = fmt.Sprintf(
			"the runner's grant expired at %s; grant again before this workflow can run",
			time.UnixMilli(expiredUntil).UTC().Format(time.RFC3339),
		)
		// missing was collected from other chains' coverage gaps. Those
		// actions belong to a different grant than policyID.
		missing = nil
	} else if retiredPolicyID != "" {
		// No colon in the detail: clients that show gateway text keep only
		// what follows the last one.
		code = SessionPolicySignerRetiredCode
		detail = "the runner's grant was made for a session signer this gateway no longer uses; grant again before this workflow can run"
		policyID = retiredPolicyID
		required = retiredNeed
		missing = nil
	}
	return noop, &PolicyConflictError{
		Sentinel:        ErrSessionPolicyNotCovering,
		Code:            code,
		Detail:          detail,
		PolicyID:        policyID,
		AffectedTaskIDs: blocking,
		Missing:         missing,
		Required:        required,
	}
}
