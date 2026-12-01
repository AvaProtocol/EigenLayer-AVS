package taskengine

import (
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/AvaProtocol/EigenLayer-AVS/model"
	avsproto "github.com/AvaProtocol/EigenLayer-AVS/protobuf"
)

const skillUSDT = "0x7169D38820dfd117C3FA1f22a697dBA58d90BA06"

// splitTemplateSource is the custom code SplitNodeUtils.generateSource emits
// for the shipped template: 0.2 of a 6-decimal token, 30 percent, and the rest.
const splitTemplateSource = `const input = BigInt({{eventTrigger.data.value}});
return [
  { name: "", tokenAddress: "{{eventTrigger.data.contractAddress}}", recipient: "", amount: (200000n).toString() },
  { name: "", tokenAddress: "{{eventTrigger.data.contractAddress}}", recipient: "", amount: (input * 30n / 100n).toString() },
  { name: "", tokenAddress: "{{eventTrigger.data.contractAddress}}", recipient: "", amount: (input - (200000n + input * 30n / 100n)).toString() }
];`

func splitSource(token string, exprs ...string) string {
	var b strings.Builder
	b.WriteString("const input = BigInt({{eventTrigger.data.value}});\nreturn [\n")
	for i, expr := range exprs {
		if i > 0 {
			b.WriteString(",\n")
		}
		fmt.Fprintf(&b, "  { name: \"team\", tokenAddress: %q, recipient: \"0x0000000000000000000000000000000000000001\", amount: (%s).toString() }", token, expr)
	}
	b.WriteString("\n];")
	return b.String()
}

func splitLoopTask(source string, queries [][]string, runs int64) *avsproto.Task {
	var qs []*avsproto.EventTrigger_Query
	for _, addrs := range queries {
		qs = append(qs, &avsproto.EventTrigger_Query{Addresses: addrs})
	}
	return &avsproto.Task{
		Id:           "split",
		Name:         "Split Incoming Payments",
		MaxExecution: runs,
		Trigger: &avsproto.TaskTrigger{
			Name: "eventTrigger",
			TriggerType: &avsproto.TaskTrigger_Event{
				Event: &avsproto.EventTrigger{
					Config: &avsproto.EventTrigger_Config{Queries: qs},
				},
			},
		},
		Nodes: []*avsproto.TaskNode{
			{
				Name: "split1",
				TaskType: &avsproto.TaskNode_CustomCode{
					CustomCode: &avsproto.CustomCodeNode{
						Config: &avsproto.CustomCodeNode_Config{Source: source},
					},
				},
			},
			loopTransferNode("loop1", "{{split1.data}}", "value", "{{value.tokenAddress}}", "{{value.recipient}}", "{{value.amount}}"),
		},
	}
}

func loopTransferNode(name, input, iter, contract, recipient, amount string) *avsproto.TaskNode {
	return &avsproto.TaskNode{
		Name: name,
		TaskType: &avsproto.TaskNode_Loop{
			Loop: &avsproto.LoopNode{
				Config: &avsproto.LoopNode_Config{InputVariable: input, IterVal: iter},
				Runner: &avsproto.LoopNode_ContractWrite{
					ContractWrite: &avsproto.ContractWriteNode{
						Config: &avsproto.ContractWriteNode_Config{
							ChainId:         skillSepolia,
							ContractAddress: contract,
							MethodCalls: []*avsproto.ContractWriteNode_MethodCall{{
								MethodName:   "transfer",
								MethodParams: []string{recipient, amount},
							}},
						},
					},
				},
			},
		},
	}
}

func batchLoopTask(t *testing.T, source string, runs int64, transfers []any) *avsproto.Task {
	t.Helper()
	task := &avsproto.Task{
		Id:           "batch",
		Name:         "On-Demand Batch Transfer",
		MaxExecution: runs,
		Nodes: []*avsproto.TaskNode{
			{
				Name: "code1",
				TaskType: &avsproto.TaskNode_CustomCode{
					CustomCode: &avsproto.CustomCodeNode{
						Config: &avsproto.CustomCodeNode_Config{Source: source},
					},
				},
			},
			{
				Name: "filter1",
				TaskType: &avsproto.TaskNode_Filter{
					Filter: &avsproto.FilterNode{
						Config: &avsproto.FilterNode_Config{
							Expression:    "value.fundable === true",
							InputVariable: "{{code1.data.transfers}}",
						},
					},
				},
			},
			loopTransferNode("loopTransfer", "{{filter1.data}}", "value", "{{value.token_amount.address}}", "{{value.recipient}}", "{{value.token_amount.amount}}"),
		},
	}
	if transfers == nil {
		return task
	}
	raw, err := structpb.NewValue(map[string]any{"transfers": transfers})
	if err != nil {
		t.Fatal(err)
	}
	task.InputVariables = map[string]*structpb.Value{"settings": raw}
	return task
}

func transferRow(token, amount string) map[string]any {
	return transferRowAmount(token, amount)
}

func transferRowAmount(token string, amount any) map[string]any {
	return map[string]any{
		"recipient": "0x0000000000000000000000000000000000000001",
		"token_amount": map[string]any{
			"address":  token,
			"amount":   amount,
			"decimals": "6",
		},
	}
}

func needCap(need *WorkflowNeed, token string) (string, bool) {
	if need == nil {
		return "", false
	}
	want := common.HexToAddress(token)
	for _, cap := range need.Caps {
		if cap.Token != nil && *cap.Token == want {
			return cap.Amount, true
		}
	}
	return "", false
}

func deriveSepolia(task *avsproto.Task, now time.Time) *WorkflowNeed {
	return DeriveWorkflowNeeds(task, nil, scheduleFromTask(task, now), skillSepolia)[skillSepolia]
}

func TestFixedSplitSizesEachTriggerToken(t *testing.T) {
	now := skillNow()
	// One run spends only the token that arrived, so each watched token is
	// capped at the full per-run sum times the runs still left.
	task := splitLoopTask(splitSource("{{eventTrigger.data.contractAddress}}", "200000n", "300000n"), [][]string{{skillUSDC, skillUSDT}}, 5)
	need := deriveSepolia(task, now)
	if need == nil || need.Unresolved || need.CapNeedsInput || need.CapCeiling || len(need.Caps) != 2 {
		t.Fatalf("fixed split = %#v", need)
	}
	if !actionHasSelector(need.Actions, skillUSDC, selectorTransfer) || !actionHasSelector(need.Actions, skillUSDT, selectorTransfer) {
		t.Fatalf("actions = %+v", need.Actions)
	}
	for _, token := range []string{skillUSDC, skillUSDT} {
		if got, ok := needCap(need, token); !ok || got != "2500000" {
			t.Fatalf("%s cap = %q, want 500000 x 5", token, got)
		}
	}
	perms, _, err := MergeSkillGrant(nil, PolicyAddition{}, []*avsproto.Task{task}, skillSepolia, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{skillUSDC, skillUSDT} {
		if got, ok := spendCapAmount(perms, common.HexToAddress(token)); !ok || got != "2500000" {
			t.Fatalf("merged %s = %q", token, got)
		}
	}

	// A literal token does not pull the other contracts the trigger watches.
	literal := splitLoopTask(splitSource(skillUSDC, "200000n"), [][]string{{skillUSDC, skillUSDT}}, 5)
	literal.Nodes[1].GetLoop().Config.IterVal = ""
	one := deriveSepolia(literal, now)
	if one == nil || one.Unresolved || one.CapNeedsInput || len(one.Actions) != 1 || len(one.Caps) != 1 {
		t.Fatalf("literal token = %#v", one)
	}
	if got, ok := needCap(one, skillUSDC); !ok || got != "1000000" {
		t.Fatalf("USDC cap = %q, want 200000 x 5", got)
	}
	if actionHasSelector(one.Actions, skillUSDT, selectorTransfer) {
		t.Fatal("a literal USDC split must not allow USDT")
	}

	// Unknown runs name the tokens and do not invent one run or a ceiling.
	open := splitLoopTask(splitSource(skillUSDC, "200000n"), [][]string{{skillUSDC}}, 0)
	unknown := deriveSepolia(open, now)
	if unknown == nil || unknown.Unresolved || !unknown.CapNeedsInput || unknown.CapCeiling || len(unknown.Caps) != 0 {
		t.Fatalf("unknown runs = %#v", unknown)
	}
	if !actionHasSelector(unknown.Actions, skillUSDC, selectorTransfer) {
		t.Fatalf("unknown-run actions = %+v", unknown.Actions)
	}
	capped, _, err := MergeSkillGrant(nil, PolicyAddition{
		AllowedActions: modelAllowed(skillUSDC),
		SpendCaps:      modelCap(skillUSDC, "40"),
	}, []*avsproto.Task{open}, skillSepolia, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := spendCapAmount(capped, common.HexToAddress(skillUSDC)); !ok || got != "40" {
		t.Fatalf("unknown-run merge cap = %q, want the addition only", got)
	}
	cover := usableGrant("01COVER", now.Add(time.Hour).UnixMilli(), modelAllowed(skillUSDC), modelCap(skillUSDC, "40"))
	if auth := BuildAuthorization(cover, unknown, nil, scheduleFromTask(open, now)); auth.Status != AuthCapNeedsInput {
		t.Fatalf("unknown runs stay cap_needs_input once a cap exists, got %#v", auth)
	}
}

func TestPercentageSplitAsksForACeiling(t *testing.T) {
	now := skillNow()
	task := splitLoopTask(splitTemplateSource, [][]string{{skillUSDC}, {skillUSDT}}, 5)
	need := deriveSepolia(task, now)
	if need == nil || need.Unresolved || !need.CapNeedsInput || !need.CapCeiling || len(need.Caps) != 0 || len(need.Actions) != 2 {
		t.Fatalf("percentage split = %#v", need)
	}
	if !actionHasSelector(need.Actions, skillUSDC, selectorTransfer) || !actionHasSelector(need.Actions, skillUSDT, selectorTransfer) {
		t.Fatalf("actions = %+v", need.Actions)
	}

	_, _, err := MergeSkillGrant(nil, PolicyAddition{}, []*avsproto.Task{task}, skillSepolia, now, time.Hour)
	if !errors.Is(err, ErrSessionPolicyUnsized) || unresolvedConflict(t, err, "split") {
		t.Fatalf("an empty addition must be unsized, not unresolved, got %v", err)
	}
	perms, _, err := MergeSkillGrant(nil, PolicyAddition{
		AllowedActions: modelAllowed(skillUSDC, skillUSDT),
		SpendCaps:      modelCap(skillUSDC, "10", skillUSDT, "20"),
	}, []*avsproto.Task{task}, skillSepolia, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := spendCapAmount(perms, common.HexToAddress(skillUSDC)); !ok || got != "10" {
		t.Fatalf("USDC cap = %q, want the addition only", got)
	}
	if got, ok := spendCapAmount(perms, common.HexToAddress(skillUSDT)); !ok || got != "20" {
		t.Fatalf("USDT cap = %q, want the addition only", got)
	}

	later := now.Add(24 * time.Hour).UnixMilli()
	missing := usableGrant("01MISS", later, modelAllowed(skillWETH), modelCap(skillWETH, "1"))
	if auth := BuildAuthorization(missing, need, nil, scheduleFromTask(task, now)); auth.Status != AuthCapNeedsInput || strings.Contains(auth.Detail, "could not be resolved") {
		t.Fatalf("missing ceiling = %#v", auth)
	}
	if auth := BuildAuthorization(nil, need, nil, scheduleFromTask(task, now)); auth.Status != AuthNoGrant || auth.Required == nil || len(auth.Required.Caps) != 0 || len(auth.Required.Actions) != 2 {
		t.Fatalf("no grant = %#v", auth)
	}
	cover := usableGrant("01COVER", later, modelAllowed(skillUSDC, skillUSDT), modelCap(skillUSDC, "10", skillUSDT, "20"))
	if auth := BuildAuthorization(cover, need, nil, scheduleFromTask(task, now)); auth.Status != AuthCovered || auth.Detail != ceilingSharedCapDetail {
		t.Fatalf("a positive ceiling must cover and say the cap is shared, got %#v", auth)
	}

	payee := common.HexToAddress("0x0000000000000000000000000000000000000001")
	call := PlannedCall{
		Target:   common.HexToAddress(skillUSDC),
		Selector: selectorTransfer,
		Calldata: common.FromHex(transferCalldata(payee, bigInt(1000))),
	}
	outside := &SessionGrantReport{}
	outside.notePolicy(missing)
	outside.observeCalls("", []PlannedCall{call})
	outside.noteGrantMiss("outside", []PlannedCall{call})
	if auth := BuildAuthorization(missing, need, outside, scheduleFromTask(task, now)); auth.Status != AuthNotCovered || auth.Required == nil || !auth.Required.CapCeiling || len(auth.Required.Caps) != 0 {
		t.Fatalf("an observed miss must stay not_covered without a derived cap, got %#v", auth)
	}
	inside := &SessionGrantReport{}
	inside.notePolicy(cover)
	inside.observeCalls("", []PlannedCall{call})
	if auth := BuildAuthorization(cover, need, inside, scheduleFromTask(task, now)); auth.Status != AuthCovered || auth.Required == nil || !auth.Required.CapCeiling || len(auth.Required.Caps) != 0 {
		t.Fatalf("one observed deposit must not become the cap, got %#v", auth)
	}
}

func TestSplitProgramRejectsEditedExpressions(t *testing.T) {
	rejects := []string{
		splitSource(skillUSDC, "200000n") + "\ntrailing",
		splitSource(skillUSDC, "input - input"),
		splitSource(skillUSDC, "input - ((200000n))"),
		splitSource(skillUSDC, "1_000n"),
		splitSource(skillUSDC, "input * 30n / 99n"),
		strings.Replace(splitSource(skillUSDC, "200000n"), `name: "team"`, `name: "\q"`, 1),
		"",
		"{",
		"const input = BigInt({{",
	}
	for _, src := range rejects {
		if _, _, ok := parseSplitProgram(src); ok {
			t.Fatalf("accepted %q", src)
		}
	}
	escaped := strings.Replace(splitSource(skillUSDC, "200000n"), `name: "team"`, `name: "caf\u00e9"`, 1)
	_, rows, ok := parseSplitProgram(escaped)
	if !ok || len(rows) != 1 || rows[0].unbounded || rows[0].amount.Cmp(big.NewInt(200000)) != 0 {
		t.Fatalf("escaped name = ok %v rows %+v", ok, rows)
	}
}

func TestSplitShapeStaysUnresolved(t *testing.T) {
	now := skillNow()
	queries := [][]string{{skillUSDC, skillUSDT}}
	cases := []struct {
		name string
		task *avsproto.Task
	}{
		{"extra statement", splitLoopTask(splitTemplateSource+"\nconst extra = 1;", queries, 5)},
		{"empty query", splitLoopTask(splitSource(skillUSDC, "200000n"), [][]string{{}}, 5)},
		{"no queries", splitLoopTask(splitSource(skillUSDC, "200000n"), nil, 5)},
		{"sentinel token", splitLoopTask(splitSource("0xeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", "200000n"), queries, 5)},
		{"non-hex token", splitLoopTask(splitSource("not-a-token", "200000n"), queries, 5)},
		{"two token literals", splitLoopTask(splitSource(skillUSDC, "200000n")+"\n"+splitSource(skillUSDT, "1n"), queries, 5)},
	}
	// The two-literal case above is two programs concatenated, which is
	// already not the grammar. Also reject one program whose rows name
	// different tokens.
	mixed := splitLoopTask(splitSource(skillUSDC, "200000n"), queries, 5)
	mixed.Nodes[0].GetCustomCode().Config.Source = splitSource(skillUSDC, "200000n", "1n")
	mixed.Nodes[0].GetCustomCode().Config.Source = strings.Replace(mixed.Nodes[0].GetCustomCode().Config.Source, skillUSDC, skillUSDT, 1)
	cases = append(cases, struct {
		name string
		task *avsproto.Task
	}{"mixed row tokens", mixed})

	payable := splitLoopTask(splitSource(skillUSDC, "200000n"), queries, 5)
	value := "1"
	payable.Nodes[1].GetLoop().GetContractWrite().Config.Value = &value
	cases = append(cases, struct {
		name string
		task *avsproto.Task
	}{"payable runner", payable})

	for _, tc := range cases {
		got := deriveSepolia(tc.task, now)
		if got == nil || !got.Unresolved || len(got.Caps) != 0 {
			t.Fatalf("%s must stay unresolved with no cap, got %#v", tc.name, got)
		}
		if _, _, err := MergeSkillGrant(nil, PolicyAddition{
			AllowedActions: modelAllowed(skillUSDC),
			SpendCaps:      modelCap(skillUSDC, "100"),
		}, []*avsproto.Task{tc.task}, skillSepolia, now, time.Hour); !unresolvedConflict(t, err, "split") {
			t.Fatalf("%s merge = %v", tc.name, err)
		}
	}

	// No split1 node: the weekly-pay shape must not be treated as this template.
	bare := splitLoopTask(splitSource(skillUSDC, "200000n"), queries, 5)
	bare.Nodes = bare.Nodes[1:]
	if got := deriveSepolia(bare, now); got == nil || !got.Unresolved || len(got.Actions) != 0 {
		t.Fatalf("loop without split1 = %#v", got)
	}
}

func TestBatchNumericSizesFromSettings(t *testing.T) {
	now := skillNow()
	rows := []any{transferRow(skillUSDC, "100000"), transferRow(skillUSDC, "250000")}
	task := batchLoopTask(t, batchFundingSource, 3, rows)
	need := deriveSepolia(task, now)
	if need == nil || need.Unresolved || need.CapNeedsInput || need.CapCeiling || len(need.Actions) != 1 || len(need.Caps) != 1 {
		t.Fatalf("batch = %#v", need)
	}
	if got, ok := needCap(need, skillUSDC); !ok || got != "1050000" {
		t.Fatalf("USDC cap = %q, want (100000+250000) x 3", got)
	}
	crlf := batchLoopTask(t, strings.ReplaceAll(batchFundingSource, "\n", "\r\n"), 3, rows)
	if got := deriveSepolia(crlf, now); got == nil || got.Unresolved || needCapAmount(got, skillUSDC) != "1050000" {
		t.Fatalf("CRLF code1 = %#v", got)
	}

	both := batchLoopTask(t, batchFundingSource, 2, []any{transferRow(skillUSDC, "100000"), transferRow(skillUSDT, "200000")})
	two := deriveSepolia(both, now)
	if got, ok := needCap(two, skillUSDC); !ok || got != "200000" {
		t.Fatalf("USDC = %q", got)
	}
	if got, ok := needCap(two, skillUSDT); !ok || got != "400000" {
		t.Fatalf("USDT = %q", got)
	}

	open := batchLoopTask(t, batchFundingSource, 0, rows)
	unknown := deriveSepolia(open, now)
	if unknown == nil || unknown.Unresolved || !unknown.CapNeedsInput || unknown.CapCeiling || len(unknown.Caps) != 0 {
		t.Fatalf("maxExecution 0 = %#v", unknown)
	}
	if !actionHasSelector(unknown.Actions, skillUSDC, selectorTransfer) {
		t.Fatalf("actions = %+v", unknown.Actions)
	}
	capped, _, err := MergeSkillGrant(nil, PolicyAddition{
		AllowedActions: modelAllowed(skillUSDC),
		SpendCaps:      modelCap(skillUSDC, "75"),
	}, []*avsproto.Task{open}, skillSepolia, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := spendCapAmount(capped, common.HexToAddress(skillUSDC)); !ok || got != "75" {
		t.Fatalf("unknown batch cap = %q", got)
	}
	cover := usableGrant("01COVER", now.Add(time.Hour).UnixMilli(), modelAllowed(skillUSDC), modelCap(skillUSDC, "75"))
	if auth := BuildAuthorization(cover, unknown, nil, scheduleFromTask(open, now)); auth.Status != AuthCapNeedsInput {
		t.Fatalf("unknown batch simulate = %#v", auth)
	}

	empty := batchLoopTask(t, batchFundingSource, 3, []any{})
	if got := deriveSepolia(empty, now); got != nil {
		t.Fatalf("empty transfers must not move funds, got %#v", got)
	}

	// A JSON number is how structpb stores a numeric amount. An exact integer
	// still sizes; it is not a ceiling.
	numbered := batchLoopTask(t, batchFundingSource, 2, []any{transferRowAmount(skillUSDC, float64(100000))})
	if got, ok := needCap(deriveSepolia(numbered, now), skillUSDC); !ok || got != "200000" {
		t.Fatalf("JSON number cap = %q", got)
	}
}

func TestBatchShapeStaysUnresolved(t *testing.T) {
	now := skillNow()
	rows := []any{transferRow(skillUSDC, "999999")}
	edited := batchLoopTask(t, strings.Replace(batchFundingSource, "fundable", "fundablf", 1), 3, rows)
	assertUnresolvedBatch(t, edited, now)

	badFilter := batchLoopTask(t, batchFundingSource, 3, rows)
	badFilter.Nodes[1].GetFilter().Config.Expression = "value.fundable == true"
	assertUnresolvedBatch(t, badFilter, now)

	negative := batchLoopTask(t, batchFundingSource, 3, []any{transferRow(skillUSDC, "100000"), transferRow(skillUSDC, "-1")})
	assertUnresolvedBatch(t, negative, now)

	// MAX is code1's "spend the rest" sentinel, and transfer cannot encode
	// it as a uint256. These values stay unrecognized, sibling rows included.
	for _, amount := range []any{"MAX", "max", "hello", "", " 100", "1.5", float64(1.5)} {
		bad := batchLoopTask(t, batchFundingSource, 3, []any{transferRow(skillUSDC, "100000"), transferRowAmount(skillUSDT, amount)})
		assertUnresolvedBatch(t, bad, now)
	}

	sentinel := batchLoopTask(t, batchFundingSource, 3, []any{transferRow("0xeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", "100000")})
	assertUnresolvedBatch(t, sentinel, now)

	malformed := batchLoopTask(t, batchFundingSource, 3, []any{map[string]any{"recipient": "0x0000000000000000000000000000000000000001"}})
	assertUnresolvedBatch(t, malformed, now)

	missing := batchLoopTask(t, batchFundingSource, 3, nil)
	assertUnresolvedBatch(t, missing, now)
}

func TestCeilingCoverageIgnoresSiblingOrder(t *testing.T) {
	now := skillNow()
	payee := common.HexToAddress("0x0000000000000000000000000000000000000002")
	later := now.Add(60 * 24 * time.Hour).UnixMilli()
	sized := skillWriteTask("pay", "Weekly pay", skillUSDC, transferCalldata(payee, big.NewInt(1_000_000)), skillSepolia, 4, 0, later)
	split := splitLoopTask(splitTemplateSource, [][]string{{skillUSDC}}, 5)
	split.Id = "split"

	_, _, sizedFirst := MergeSkillGrant(nil, PolicyAddition{}, []*avsproto.Task{sized, split}, skillSepolia, now, time.Hour)
	_, _, splitFirst := MergeSkillGrant(nil, PolicyAddition{}, []*avsproto.Task{split, sized}, skillSepolia, now, time.Hour)
	if !errors.Is(sizedFirst, ErrSessionPolicyUnsized) || !errors.Is(splitFirst, ErrSessionPolicyUnsized) {
		t.Fatalf("empty addition: sized-first %v, split-first %v", sizedFirst, splitFirst)
	}

	addition := PolicyAddition{
		AllowedActions: modelAllowed(skillUSDC),
		SpendCaps:      modelCap(skillUSDC, "10"),
	}
	payThenSplit, _, err := MergeSkillGrant(nil, addition, []*avsproto.Task{sized, split}, skillSepolia, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	splitThenPay, _, err := MergeSkillGrant(nil, addition, []*avsproto.Task{split, sized}, skillSepolia, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for _, perms := range []SessionPermissions{payThenSplit, splitThenPay} {
		if got, ok := spendCapAmount(perms, common.HexToAddress(skillUSDC)); !ok || got != "4000010" {
			t.Fatalf("cap = %q, want the pay's 4000000 plus the addition 10", got)
		}
	}
}

func TestCarriedGrantDoesNotFreezeOnARecognizedSplit(t *testing.T) {
	now := skillNow()
	later := now.Add(24 * time.Hour).UnixMilli()
	task := splitLoopTask(splitTemplateSource, [][]string{{skillUSDC}}, 5)
	current := usableGrant("01OLD", later, modelAllowed(skillWETH), modelCap(skillWETH, "5"))
	perms, _, err := MergeSkillGrant(current, PolicyAddition{}, []*avsproto.Task{task}, skillSepolia, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if actionHasSelector(perms.AllowedActions, skillUSDC, selectorTransfer) {
		t.Fatalf("a ceiling the grant never capped must be omitted, actions %+v", perms.AllowedActions)
	}
	if got, ok := spendCapAmount(perms, common.HexToAddress(skillWETH)); !ok || got != "5" {
		t.Fatalf("WETH cap = %q", got)
	}
	_, err = classifyCarriedCoverage(current, GrantRemainder{ERC20: map[common.Address]*big.Int{
		common.HexToAddress(skillWETH): bigInt(5),
	}}, SessionPolicyInput{ChainID: skillSepolia, Permissions: perms}, []*avsproto.Task{task}, now)
	if err != nil {
		t.Fatalf("a grant that already skipped the split must not 409, got %v", err)
	}

	holding := usableGrant("01HOLD", later, modelAllowed(skillUSDC), modelCap(skillUSDC, "24"))
	kept, _, err := MergeSkillGrant(holding, PolicyAddition{}, []*avsproto.Task{task}, skillSepolia, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := spendCapAmount(kept, common.HexToAddress(skillUSDC)); !ok || got != "24" {
		t.Fatalf("ceiling must not raise the carried 24, got %q", got)
	}
	added, _, err := MergeSkillGrant(holding, PolicyAddition{
		AllowedActions: modelAllowed(skillUSDC),
		SpendCaps:      modelCap(skillUSDC, "10"),
	}, []*avsproto.Task{task}, skillSepolia, now, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := spendCapAmount(added, common.HexToAddress(skillUSDC)); !ok || got != "34" {
		t.Fatalf("carried ceiling = %q, want max(24, 0) + 10", got)
	}
}

func assertUnresolvedBatch(t *testing.T, task *avsproto.Task, now time.Time) {
	t.Helper()
	got := deriveSepolia(task, now)
	if got == nil || !got.Unresolved || len(got.Caps) != 0 {
		t.Fatalf("batch shape = %#v", got)
	}
	if _, _, err := MergeSkillGrant(nil, PolicyAddition{
		AllowedActions: modelAllowed(skillUSDC),
		SpendCaps:      modelCap(skillUSDC, "100"),
	}, []*avsproto.Task{task}, skillSepolia, now, time.Hour); !unresolvedConflict(t, err, "batch") {
		t.Fatalf("merge = %v", err)
	}
}

func needCapAmount(need *WorkflowNeed, token string) string {
	got, _ := needCap(need, token)
	return got
}

func modelAllowed(tokens ...string) []model.AllowedAction {
	out := make([]model.AllowedAction, len(tokens))
	for i, token := range tokens {
		out[i] = skillAction(token, selectorTransfer)
	}
	return out
}

func modelCap(pairs ...string) []model.ERC20SpendCap {
	var out []model.ERC20SpendCap
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, skillCap(pairs[i], pairs[i+1]))
	}
	return out
}

func bigInt(n int64) *big.Int {
	return big.NewInt(n)
}

const (
	skillETH        = "0xeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	batchSendAlice  = "0x00000000000000000000000000000000000000a1"
	batchSendBob    = "0x00000000000000000000000000000000000000b2"
	batchSendCarol  = "0x00000000000000000000000000000000000000c3"
	batchSendDaniel = "0x00000000000000000000000000000000000000d4"
)

func loopEthNode(name, input, iter, recipient, amount string) *avsproto.TaskNode {
	return &avsproto.TaskNode{
		Name: name,
		TaskType: &avsproto.TaskNode_Loop{
			Loop: &avsproto.LoopNode{
				Config: &avsproto.LoopNode_Config{InputVariable: input, IterVal: iter},
				Runner: &avsproto.LoopNode_EthTransfer{
					EthTransfer: &avsproto.ETHTransferNode{
						Config: &avsproto.ETHTransferNode_Config{ChainId: skillSepolia, Destination: recipient, Amount: amount},
					},
				},
			},
		},
	}
}

// batchSendTask is the compiled Batch send to wallets graph: code1 splits the
// funded rows, one loop sends the ERC-20 rows and one the ETH rows.
func batchSendTask(t *testing.T, source string, runs int64, transfers []any) *avsproto.Task {
	t.Helper()
	task := &avsproto.Task{
		Id:           "batch-send",
		Name:         "Batch send to wallets",
		MaxExecution: runs,
		Nodes: []*avsproto.TaskNode{
			{
				Name: "code1",
				TaskType: &avsproto.TaskNode_CustomCode{
					CustomCode: &avsproto.CustomCodeNode{
						Config: &avsproto.CustomCodeNode_Config{Source: source},
					},
				},
			},
			loopTransferNode("sendTokens", "{{code1.data.tokenSends}}", "value", "{{value.token_amount.address}}", "{{value.recipient}}", "{{value.token_amount.amount}}"),
			loopEthNode("sendEth", "{{code1.data.ethSends}}", "value", "{{value.recipient}}", "{{value.token_amount.amount}}"),
		},
	}
	if transfers == nil {
		return task
	}
	raw, err := structpb.NewValue(map[string]any{"transfers": transfers})
	if err != nil {
		t.Fatal(err)
	}
	task.InputVariables = map[string]*structpb.Value{"settings": raw}
	return task
}

func batchSendRow(token, recipient string, amount any) map[string]any {
	return map[string]any{
		"recipient":    recipient,
		"token_amount": map[string]any{"address": token, "amount": amount, "decimals": "18"},
	}
}

func nativeRecipientSet(need *WorkflowNeed) []string {
	out := make([]string, 0, len(need.NativeRecipients))
	for _, rec := range need.NativeRecipients {
		if rec != nil {
			out = append(out, strings.ToLower(rec.Hex()))
		}
	}
	return out
}

func TestBatchSendSizesTokensAndEthFromSettings(t *testing.T) {
	now := skillNow()
	rows := []any{
		batchSendRow(skillUSDC, batchSendAlice, "100000"),
		batchSendRow(skillUSDT, batchSendBob, "200000"),
		batchSendRow(skillETH, batchSendCarol, "1000"),
		// The same wallet twice is one recipient on the grant, both amounts in the cap.
		batchSendRow(skillETH, batchSendCarol, "2000"),
		// code1 never sends a zero row.
		batchSendRow(skillETH, batchSendDaniel, "0"),
	}
	need := deriveSepolia(batchSendTask(t, batchSendFundingSource, 3, rows), now)
	if need == nil || need.Unresolved || need.CapNeedsInput || need.CapCeiling || need.NativeUnsized {
		t.Fatalf("batch send = %#v", need)
	}
	if got := needCapAmount(need, skillUSDC); got != "300000" {
		t.Fatalf("USDC cap = %q, want 100000 x 3", got)
	}
	if got := needCapAmount(need, skillUSDT); got != "600000" {
		t.Fatalf("USDT cap = %q, want 200000 x 3", got)
	}
	if !actionHasSelector(need.Actions, skillUSDC, selectorTransfer) || !actionHasSelector(need.Actions, skillUSDT, selectorTransfer) {
		t.Fatalf("actions = %+v", need.Actions)
	}
	if got := nativeRecipientSet(need); len(got) != 1 || got[0] != batchSendCarol {
		t.Fatalf("native recipients = %v, want only %s", got, batchSendCarol)
	}
	if need.NativeSpendCap == nil || need.NativeSpendCap.Amount != "9000" {
		t.Fatalf("native cap = %#v, want (1000+2000) x 3", need.NativeSpendCap)
	}
	if need.NativeSendOps != 6 {
		t.Fatalf("native send ops = %d, want 2 ETH rows x 3 runs", need.NativeSendOps)
	}

	crlf := batchSendTask(t, strings.ReplaceAll(batchSendFundingSource, "\n", "\r\n"), 3, rows)
	if got := deriveSepolia(crlf, now); got == nil || got.Unresolved || needCapAmount(got, skillUSDC) != "300000" {
		t.Fatalf("CRLF code1 = %#v", got)
	}

	ethOnly := deriveSepolia(batchSendTask(t, batchSendFundingSource, 1, []any{batchSendRow(skillETH, batchSendAlice, "5")}), now)
	if ethOnly == nil || ethOnly.Unresolved || len(ethOnly.Actions) != 0 || len(ethOnly.Caps) != 0 {
		t.Fatalf("ETH only = %#v", ethOnly)
	}
	if got := nativeRecipientSet(ethOnly); len(got) != 1 || got[0] != batchSendAlice || ethOnly.NativeSpendCap.Amount != "5" {
		t.Fatalf("ETH only recipients = %v, cap = %#v", got, ethOnly.NativeSpendCap)
	}

	tokenOnly := deriveSepolia(batchSendTask(t, batchSendFundingSource, 2, []any{batchSendRow(skillUSDC, batchSendAlice, "7")}), now)
	if tokenOnly == nil || tokenOnly.Unresolved || len(tokenOnly.NativeRecipients) != 0 || tokenOnly.NativeSpendCap != nil {
		t.Fatalf("ERC-20 only = %#v", tokenOnly)
	}
	if got := needCapAmount(tokenOnly, skillUSDC); got != "14" {
		t.Fatalf("ERC-20 only cap = %q", got)
	}

	if got := deriveSepolia(batchSendTask(t, batchSendFundingSource, 3, []any{}), now); got != nil {
		t.Fatalf("empty transfers must not move funds, got %#v", got)
	}
}

func TestBatchSendShapeStaysUnresolved(t *testing.T) {
	now := skillNow()
	rows := []any{batchSendRow(skillUSDC, batchSendAlice, "100"), batchSendRow(skillETH, batchSendBob, "100")}
	assertUnresolved := func(name string, task *avsproto.Task) {
		t.Helper()
		got := deriveSepolia(task, now)
		if got == nil || !got.Unresolved {
			t.Fatalf("%s = %#v", name, got)
		}
	}

	assertUnresolved("edited code1", batchSendTask(t, strings.Replace(batchSendFundingSource, "ethSends", "ethSendz", 1), 3, rows))
	assertUnresolved("old batch code1", batchSendTask(t, batchFundingSource, 3, rows))

	swapped := batchSendTask(t, batchSendFundingSource, 3, rows)
	swapped.Nodes[1].GetLoop().Config.InputVariable = "{{code1.data.ethSends}}"
	swapped.Nodes[2].GetLoop().Config.InputVariable = "{{code1.data.tokenSends}}"
	assertUnresolved("runners swapped", swapped)

	wrongAmount := batchSendTask(t, batchSendFundingSource, 3, rows)
	wrongAmount.Nodes[2].GetLoop().GetEthTransfer().Config.Amount = "{{value.amount}}"
	assertUnresolved("ETH amount expression", wrongAmount)

	for name, row := range map[string]map[string]any{
		"ETH row without a recipient": batchSendRow(skillETH, "", "100"),
		"ETH row to the zero address": batchSendRow(skillETH, "0x0000000000000000000000000000000000000000", "100"),
		"ETH row with MAX":            batchSendRow(skillETH, batchSendBob, "MAX"),
		"token row with a fraction":   batchSendRow(skillUSDC, batchSendAlice, "1.5"),
		"row with no token":           batchSendRow("", batchSendAlice, "100"),
	} {
		assertUnresolved(name, batchSendTask(t, batchSendFundingSource, 3, []any{rows[0], row}))
	}

	assertUnresolved("no settings", batchSendTask(t, batchSendFundingSource, 3, nil))
}

// Mixed rows share the native cap on a self-funded chain, so each ERC-20 row
// is a priced UserOp, not unsized gas: two ERC-20 rows and one ETH row over
// 12 runs are 24 transfer ops and 12 native sends.
func TestBatchSendPricesERC20OpsOnTheNativeCap(t *testing.T) {
	now := skillNow()
	rows := []any{
		batchSendRow(skillUSDC, batchSendAlice, "100"),
		batchSendRow(skillUSDT, batchSendBob, "200"),
		batchSendRow(skillETH, batchSendCarol, "1000"),
	}
	task := batchSendTask(t, batchSendFundingSource, 12, rows)
	need := deriveSepolia(task, now)
	if need == nil || need.Unresolved || need.GasUnsized {
		t.Fatalf("mixed batch = %#v", need)
	}
	if need.NativeValueOps != 24 || need.NativeSendOps != 12 {
		t.Fatalf("ops = %d ERC-20, %d native; want 24 and 12", need.NativeValueOps, need.NativeSendOps)
	}
	perms, changes, err := MergeSkillGrantWithRemainder(nil, nil, PolicyAddition{}, []*avsproto.Task{task}, skillSepolia, now, time.Hour, WithSelfFundedGrantFee(skillSepolia, big.NewInt(1)))
	if err != nil {
		t.Fatal(err)
	}
	want := plusWei("12000", gasAt1Wei(12, 24, installOf(perms)))
	if perms.NativeSpendCap == nil || perms.NativeSpendCap.Amount != want {
		t.Fatalf("native cap = %+v, want %s", perms.NativeSpendCap, want)
	}
	if summaryHas(changes, "remaining runs are unknown") {
		t.Fatalf("a known batch must not be unsized: %#v", changes.Summary)
	}
}

const sweepDestination = "0x00000000000000000000000000000000000000e5"

// sweepTask is the compiled Sweep graph, run once: sweepPlan picks the held
// selections, one loop sends each ERC-20's balance and one sends ETH as MAX.
func sweepTask(t *testing.T, source string, settings map[string]any) *avsproto.Task {
	t.Helper()
	task := &avsproto.Task{
		Id:           "sweep",
		Name:         "Sweep all tokens from a smart wallet",
		MaxExecution: 1,
		Nodes: []*avsproto.TaskNode{
			{
				Name: "sweepPlan",
				TaskType: &avsproto.TaskNode_CustomCode{
					CustomCode: &avsproto.CustomCodeNode{
						Config: &avsproto.CustomCodeNode_Config{Source: source},
					},
				},
			},
			loopTransferNode("sendTokens", "{{sweepPlan.data.tokenSends}}", "value", "{{value.token}}", "{{value.recipient}}", "{{value.amount}}"),
			loopEthNode("sendEth", "{{sweepPlan.data.ethSends}}", "value", "{{value.recipient}}", "MAX"),
		},
	}
	if settings == nil {
		return task
	}
	raw, err := structpb.NewValue(settings)
	if err != nil {
		t.Fatal(err)
	}
	task.InputVariables = map[string]*structpb.Value{"settings": raw}
	return task
}

func sweepSettings(selections ...any) map[string]any {
	return map[string]any{"tokenSelections": selections, "destination": sweepDestination}
}

func TestSweepSizesSelectedTokensAndEth(t *testing.T) {
	now := skillNow()

	// Amounts are balances at run time: the transfer is named, the cap is
	// left to the simulated run.
	tokens := deriveSepolia(sweepTask(t, sweepPlanSource, sweepSettings(strings.ToLower(skillUSDC), skillUSDT)), now)
	if tokens == nil || tokens.Unresolved || !tokens.CapNeedsInput || len(tokens.Caps) != 0 || tokens.GasUnsized {
		t.Fatalf("tokens only = %#v", tokens)
	}
	if !actionHasSelector(tokens.Actions, skillUSDC, selectorTransfer) || !actionHasSelector(tokens.Actions, skillUSDT, selectorTransfer) || len(tokens.Actions) != 2 {
		t.Fatalf("tokens only actions = %+v", tokens.Actions)
	}
	if len(tokens.NativeRecipients) != 0 || tokens.NativeSpendCap != nil || tokens.NativeUnsized {
		t.Fatalf("tokens only must not touch native: %#v", tokens)
	}
	if tokens.NativeValueOps != 2 || tokens.NativeSendOps != 0 {
		t.Fatalf("tokens only ops = %d ERC-20, %d native; want 2 and 0", tokens.NativeValueOps, tokens.NativeSendOps)
	}

	eth := deriveSepolia(sweepTask(t, sweepPlanSource, sweepSettings(skillETH)), now)
	if eth == nil || eth.Unresolved || len(eth.Actions) != 0 || len(eth.Caps) != 0 {
		t.Fatalf("ETH only = %#v", eth)
	}
	if got := nativeRecipientSet(eth); len(got) != 1 || got[0] != sweepDestination {
		t.Fatalf("ETH only recipients = %v, want %s", got, sweepDestination)
	}
	if !eth.NativeUnsized || !eth.CapNeedsInput || eth.NativeSpendCap != nil || eth.NativeSendOps != 1 {
		t.Fatalf("ETH only = %#v", eth)
	}

	// Checksummed sentinel, as Studio's token list may store it.
	both := deriveSepolia(sweepTask(t, sweepPlanSource, sweepSettings(skillUSDC, "0xEeeeeEeeeEeEeeEeEeEeeEEEeeeeEeeeeeeeEEeE")), now)
	if both == nil || both.Unresolved || !actionHasSelector(both.Actions, skillUSDC, selectorTransfer) || len(both.Actions) != 1 {
		t.Fatalf("both = %#v", both)
	}
	if got := nativeRecipientSet(both); len(got) != 1 || got[0] != sweepDestination || !both.NativeUnsized {
		t.Fatalf("both recipients = %v, need = %#v", got, both)
	}
	if both.NativeValueOps != 1 || both.NativeSendOps != 1 {
		t.Fatalf("both ops = %d ERC-20, %d native; want 1 and 1", both.NativeValueOps, both.NativeSendOps)
	}

	crlf := sweepTask(t, strings.ReplaceAll(sweepPlanSource, "\n", "\r\n"), sweepSettings(skillUSDC))
	if got := deriveSepolia(crlf, now); got == nil || got.Unresolved || !actionHasSelector(got.Actions, skillUSDC, selectorTransfer) {
		t.Fatalf("CRLF sweepPlan = %#v", got)
	}

	if got := deriveSepolia(sweepTask(t, sweepPlanSource, map[string]any{"tokenSelections": []any{}}), now); got != nil {
		t.Fatalf("nothing selected must not move funds, got %#v", got)
	}
}

// A Sweep saved from the template before #910 keeps that sweepPlan, whose
// comment said the ETH MAX needed sponsorship: data-sync updates only the
// catalog. It sizes as the current version does, and an edit to its code
// still stays unresolved.
func TestSweepSavedBeforeSelfFundedMaxStillSizes(t *testing.T) {
	now := skillNow()
	settings := sweepSettings(skillUSDC, skillETH)
	if sweepPlanSponsoredMaxSource == sweepPlanSource {
		t.Fatal("the earlier sweepPlan must differ from the current one")
	}

	current := deriveSepolia(sweepTask(t, sweepPlanSource, settings), now)
	saved := deriveSepolia(sweepTask(t, sweepPlanSponsoredMaxSource, settings), now)
	if saved == nil || saved.Unresolved {
		t.Fatalf("saved Sweep = %#v", saved)
	}
	if !reflect.DeepEqual(saved, current) {
		t.Fatalf("saved Sweep = %#v, want %#v", saved, current)
	}

	edited := strings.Replace(sweepPlanSponsoredMaxSource, "have <= BigInt(0)", "have < BigInt(0)", 1)
	if edited == sweepPlanSponsoredMaxSource {
		t.Fatal("the edit must change the earlier sweepPlan")
	}
	if got := deriveSepolia(sweepTask(t, edited, settings), now); got == nil || !got.Unresolved {
		t.Fatalf("edited saved Sweep = %#v", got)
	}
}

func TestSweepShapeStaysUnresolved(t *testing.T) {
	now := skillNow()
	settings := sweepSettings(skillUSDC, skillETH)
	assertUnresolved := func(name string, task *avsproto.Task) {
		t.Helper()
		got := deriveSepolia(task, now)
		if got == nil || !got.Unresolved {
			t.Fatalf("%s = %#v", name, got)
		}
	}

	assertUnresolved("one character of sweepPlan", sweepTask(t, strings.Replace(sweepPlanSource, "have <= BigInt(0)", "have < BigInt(0)", 1), settings))
	assertUnresolved("batch send code1", sweepTask(t, batchSendFundingSource, settings))

	tokenContract := sweepTask(t, sweepPlanSource, settings)
	tokenContract.Nodes[1].GetLoop().GetContractWrite().Config.ContractAddress = "{{value.token_amount.address}}"
	assertUnresolved("token loop contract expression", tokenContract)

	tokenAmount := sweepTask(t, sweepPlanSource, settings)
	tokenAmount.Nodes[1].GetLoop().GetContractWrite().Config.MethodCalls[0].MethodParams[1] = "MAX"
	assertUnresolved("token loop amount expression", tokenAmount)

	ethAmount := sweepTask(t, sweepPlanSource, settings)
	ethAmount.Nodes[2].GetLoop().GetEthTransfer().Config.Amount = "{{value.amount}}"
	assertUnresolved("ETH loop amount expression", ethAmount)

	ethRecipient := sweepTask(t, sweepPlanSource, settings)
	ethRecipient.Nodes[2].GetLoop().GetEthTransfer().Config.Destination = "{{value.to}}"
	assertUnresolved("ETH loop recipient expression", ethRecipient)

	swapped := sweepTask(t, sweepPlanSource, settings)
	swapped.Nodes[1].GetLoop().Config.InputVariable = "{{sweepPlan.data.ethSends}}"
	swapped.Nodes[2].GetLoop().Config.InputVariable = "{{sweepPlan.data.tokenSends}}"
	assertUnresolved("runners swapped", swapped)

	for name, s := range map[string]map[string]any{
		"selection that is not a string":   sweepSettings(skillUSDC, 7),
		"selection that is not an address": sweepSettings(skillUSDC, "USDC"),
		"zero address selection":           sweepSettings("0x0000000000000000000000000000000000000000"),
		"no destination":                   {"tokenSelections": []any{skillUSDC}},
		"zero destination":                 {"tokenSelections": []any{skillETH}, "destination": "0x0000000000000000000000000000000000000000"},
		"no selections":                    {"destination": sweepDestination},
	} {
		assertUnresolved(name, sweepTask(t, sweepPlanSource, s))
	}
	assertUnresolved("no settings", sweepTask(t, sweepPlanSource, nil))
}

// In budget mode a sweep's whole balances are sized by the simulated run
// against what is left: a balance above the remainder is cap_too_low, not a
// smaller send.
func TestSweepBudgetSizesFromTheSimulatedRun(t *testing.T) {
	dest := common.HexToAddress(sweepDestination)
	task := sweepTask(t, sweepPlanSource, sweepSettings(skillUSDC, skillETH))
	for _, tc := range []struct {
		name          string
		token, native int64
		want          string
	}{
		{"balances fit the remainder", 300, 200, AuthCovered},
		{"token balance above the remainder", 500, 200, AuthCapTooLow},
		{"ETH balance above the remainder", 300, 500, AuthCapTooLow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, rem := semanticsBudget()
			p.NativeRecipients = []*common.Address{&dest}
			need := budgetNeedForTask(task, nil, p.ChainID, time.Now())
			if need == nil || need.Unresolved {
				t.Fatalf("budget need = %#v", need)
			}
			report := &SessionGrantReport{}
			report.observeCalls("", []PlannedCall{{Target: testTokenAddr, Selector: selectorTransfer, Calldata: common.FromHex(transferCalldata(dest, big.NewInt(tc.token)))}})
			report.observeNative(dest, big.NewInt(tc.native))
			got := BuildBudgetAuthorization(BudgetAuthorizationInput{Policy: p, Remainder: rem, Need: need, Report: report})
			if got.Status != tc.want {
				t.Fatalf("status = %s (%s), want %s", got.Status, got.Detail, tc.want)
			}
			if amt, _ := needCap(got.Required, skillUSDC); amt != big.NewInt(tc.token).String() {
				t.Fatalf("required token = %q, want the observed %d", amt, tc.token)
			}
			if got.Required.NativeSpendCap == nil || got.Required.NativeSpendCap.Amount != big.NewInt(tc.native).String() {
				t.Fatalf("required native = %#v, want the observed %d", got.Required.NativeSpendCap, tc.native)
			}
		})
	}
}
