package taskengine

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	avsproto "github.com/AvaProtocol/EigenLayer-AVS/protobuf"
)

const (
	zerionTestWallet = "0xB5A2a236581dbd6BCECD8A25EeBFF140595f138C"
	zerionTestUSDC   = "0x078D782b760474a361dDA0AF3839290b0EF57AD6"
	zerionTestTrash  = "0x02311c1205c1cbf04269767a27683cf5e028e1bd"
	zerionTestKey    = "zerion-test-key"
)

// zerionPositionJSON builds one simple position. A nil address is the native coin.
func zerionPositionJSON(symbol string, address *string, quantityInt string, decimals int, value string, trash bool) string {
	addressJSON := "null"
	if address != nil {
		addressJSON = fmt.Sprintf("%q", *address)
	}
	return fmt.Sprintf(`{"type":"positions","id":%q,"attributes":{
		"quantity":{"int":%q,"decimals":%d,"numeric":"0"},
		"value":%s,"price":%s,
		"fungible_info":{"name":%q,"symbol":%q,"implementations":[{"chain_id":"unichain","address":%s,"decimals":%d}]},
		"flags":{"displayable":true,"is_trash":%t}}}`,
		symbol, quantityInt, decimals, value, value, symbol, symbol, addressJSON, decimals, trash)
}

func stringPointer(value string) *string { return &value }

// newZerionServer serves pages in order and records the trash filter it was asked for.
func newZerionServer(t *testing.T, pages []string, trashFilter *string) *httptest.Server {
	t.Helper()
	var served int32
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expectedAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte(zerionTestKey+":"))
		if r.Header.Get("Authorization") != expectedAuth {
			t.Errorf("unexpected Authorization header %q", r.Header.Get("Authorization"))
		}
		if got := r.URL.Query().Get("filter[chain_ids]"); r.URL.Query().Get("page[after]") == "" && got != "unichain" {
			t.Errorf("expected filter[chain_ids]=unichain, got %q", got)
		}
		if trashFilter != nil && r.URL.Query().Get("filter[trash]") != "" {
			*trashFilter = r.URL.Query().Get("filter[trash]")
		}
		index := int(atomic.AddInt32(&served, 1)) - 1
		if index >= len(pages) {
			t.Fatalf("unexpected extra request %d", index)
		}
		next := "null"
		if index+1 < len(pages) {
			next = fmt.Sprintf("%q", fmt.Sprintf("%s/v1/wallets/%s/positions/?page%%5Bafter%%5D=%d", server.URL, zerionTestWallet, index+1))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"data":[%s],"links":{"next":%s}}`, pages[index], next)
	}))
	return server
}

func useZerionServer(t *testing.T, server *httptest.Server) {
	t.Helper()
	testZerionAPIBaseURL = server.URL
	t.Cleanup(func() {
		testZerionAPIBaseURL = ""
		server.Close()
	})
}

func zerionBalancesBySymbol(t *testing.T, balances []interface{}) map[string]map[string]interface{} {
	t.Helper()
	bySymbol := make(map[string]map[string]interface{})
	for _, balance := range balances {
		token, ok := balance.(map[string]interface{})
		if !ok {
			t.Fatalf("expected token map, got %T", balance)
		}
		bySymbol[token["symbol"].(string)] = token
	}
	return bySymbol
}

func TestNormalizeZerionChain(t *testing.T) {
	cases := map[string]string{
		"130": "unichain", "unichain": "unichain", "0x82": "unichain",
		"4663": "robinhood", "Robinhood": "robinhood", "0x1237": "robinhood",
		"999": "hyperevm", "hyperliquid": "hyperevm", "0x3e7": "hyperevm",
	}
	for input, expected := range cases {
		got, ok := normalizeZerionChain(input)
		if !ok || got != expected {
			t.Errorf("normalizeZerionChain(%q) = %q, %v; want %q", input, got, ok, expected)
		}
	}
	if _, ok := normalizeZerionChain("8453"); ok {
		t.Error("Base must stay on Moralis")
	}
	if _, err := normalizeChainID("130"); err == nil {
		t.Error("Unichain must not be sent to Moralis")
	}
}

func TestBalanceNode_Zerion_MapsAndPaginates(t *testing.T) {
	server := newZerionServer(t, []string{
		zerionPositionJSON("ETH", nil, "36378112871087678279", 18, "53534.03", false),
		zerionPositionJSON("USDC", stringPointer(strings.ToLower(zerionTestUSDC)), "4098209510345", 6, "4096705.47", false),
	}, nil)
	useZerionServer(t, server)

	config := &avsproto.BalanceNode_Config{Address: zerionTestWallet, Chain: "130"}
	vm, _ := setupBalanceVM(t, config)

	balances, err := vm.fetchZerionBalancesWithFiltering(zerionTestWallet, "unichain", zerionTestKey, config)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	bySymbol := zerionBalancesBySymbol(t, balances)
	if len(bySymbol) != 2 {
		t.Fatalf("expected 2 tokens across two pages, got %d", len(bySymbol))
	}
	eth := bySymbol["ETH"]
	if eth["tokenAddress"] != NativeTokenAddressChecksummed || eth["balanceFormatted"] != "36.378112871087678279" {
		t.Errorf("unexpected native token: %v", eth)
	}
	usdc := bySymbol["USDC"]
	if usdc["tokenAddress"] != zerionTestUSDC || usdc["decimals"] != 6 || usdc["balanceFormatted"] != "4098209.510345" {
		t.Errorf("unexpected USDC: %v", usdc)
	}
	if usdc["usdValue"] != 4096705.47 {
		t.Errorf("expected usdValue 4096705.47, got %v", usdc["usdValue"])
	}
}

func TestBalanceNode_Zerion_Filters(t *testing.T) {
	positions := []string{
		zerionPositionJSON("ETH", nil, "1000000000000000000", 18, "3000", false) + "," +
			zerionPositionJSON("USDC", stringPointer(zerionTestUSDC), "500000", 6, "0.5", false) + "," +
			zerionPositionJSON("MAGN", stringPointer(zerionTestTrash), "7000", 18, "null", true),
	}

	t.Run("drops trash and applies the min USD value", func(t *testing.T) {
		var trashFilter string
		useZerionServer(t, newZerionServer(t, positions, &trashFilter))
		config := &avsproto.BalanceNode_Config{Address: zerionTestWallet, Chain: "unichain", MinUsdValueCents: 100}
		vm, _ := setupBalanceVM(t, config)
		balances, err := vm.fetchZerionBalancesWithFiltering(zerionTestWallet, "unichain", zerionTestKey, config)
		if err != nil {
			t.Fatalf("fetch: %v", err)
		}
		bySymbol := zerionBalancesBySymbol(t, balances)
		if _, ok := bySymbol["ETH"]; !ok || len(bySymbol) != 1 {
			t.Errorf("expected only ETH (USDC is under $1, MAGN is trash), got %v", bySymbol)
		}
		if trashFilter != "only_non_trash" {
			t.Errorf("expected filter[trash]=only_non_trash, got %q", trashFilter)
		}
	})

	t.Run("keeps requested tokens and native, synthesizes an unheld one", func(t *testing.T) {
		useZerionServer(t, newZerionServer(t, positions, nil))
		unheld := "0x9151434b16b9763660705744891fA906F660EcC5"
		config := &avsproto.BalanceNode_Config{
			Address:        zerionTestWallet,
			Chain:          "unichain",
			TokenAddresses: []string{strings.ToLower(zerionTestUSDC), unheld},
		}
		vm, _ := setupBalanceVM(t, config)
		balances, err := vm.fetchZerionBalancesWithFiltering(zerionTestWallet, "unichain", zerionTestKey, config)
		if err != nil {
			t.Fatalf("fetch: %v", err)
		}
		bySymbol := zerionBalancesBySymbol(t, balances)
		if len(bySymbol) != 3 {
			t.Fatalf("expected ETH, USDC and the synthesized token, got %v", bySymbol)
		}
		if bySymbol["UNKNOWN"]["tokenAddress"] != unheld || bySymbol["UNKNOWN"]["balance"] != "0" {
			t.Errorf("unexpected synthesized token: %v", bySymbol["UNKNOWN"])
		}
	})

	t.Run("asks Zerion for trash when spam is included", func(t *testing.T) {
		var trashFilter string
		useZerionServer(t, newZerionServer(t, positions, &trashFilter))
		config := &avsproto.BalanceNode_Config{Address: zerionTestWallet, Chain: "unichain", IncludeSpam: true}
		vm, _ := setupBalanceVM(t, config)
		balances, err := vm.fetchZerionBalancesWithFiltering(zerionTestWallet, "unichain", zerionTestKey, config)
		if err != nil {
			t.Fatalf("fetch: %v", err)
		}
		if len(balances) != 3 || trashFilter != "no_filter" {
			t.Errorf("expected 3 tokens with filter[trash]=no_filter, got %d with %q", len(balances), trashFilter)
		}
	})
}

func TestBalanceNode_Zerion_RetriesOnceAfter429(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			w.Header().Set("ratelimit-reset", "0.01")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"errors":[{"title":"Too many requests"}]}`))
			return
		}
		_, _ = fmt.Fprintf(w, `{"data":[%s],"links":{"next":null}}`, zerionPositionJSON("ETH", nil, "1", 18, "1", false))
	}))
	useZerionServer(t, server)

	config := &avsproto.BalanceNode_Config{Address: zerionTestWallet, Chain: "unichain"}
	vm, _ := setupBalanceVM(t, config)
	balances, err := vm.fetchZerionBalancesWithFiltering(zerionTestWallet, "unichain", zerionTestKey, config)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(balances) != 1 || atomic.LoadInt32(&calls) != 2 {
		t.Errorf("expected one retry and one token, got %d calls and %d tokens", calls, len(balances))
	}
}

func TestZerionRateLimitWait(t *testing.T) {
	if got := zerionRateLimitWait("0.5"); got != 500*time.Millisecond {
		t.Errorf("expected 500ms, got %v", got)
	}
	if got := zerionRateLimitWait("60"); got != zerionRateLimitMaxWait {
		t.Errorf("expected the cap, got %v", got)
	}
	if got := zerionRateLimitWait(""); got != time.Second {
		t.Errorf("expected 1s default, got %v", got)
	}
}

func TestBalanceNode_Zerion_RunBalanceRoutesAndNeedsKey(t *testing.T) {
	server := newZerionServer(t, []string{zerionPositionJSON("ETH", nil, "1000000000000000000", 18, "3000", false)}, nil)
	useZerionServer(t, server)

	config := &avsproto.BalanceNode_Config{Address: zerionTestWallet, Chain: "130"}
	vm, node := setupBalanceVM(t, config)
	taskNode := &avsproto.TaskNode{
		Id:       "balance-node-1",
		Type:     avsproto.NodeType_NODE_TYPE_BALANCE,
		TaskType: &avsproto.TaskNode_Balance{Balance: node},
	}

	// setupBalanceVM sets only the Moralis key.
	if _, err := vm.runBalance(taskNode); err == nil || !strings.Contains(err.Error(), "zerion API key") {
		t.Fatalf("expected a missing Zerion key error, got %v", err)
	}

	SetMacroSecrets(map[string]string{platformSecretZerionAPIKey: zerionTestKey})
	t.Cleanup(func() { SetMacroSecrets(nil) })
	step, err := vm.runBalance(taskNode)
	if err != nil || !step.Success {
		t.Fatalf("expected success through Zerion, got err=%v step=%v", err, step.Error)
	}
}

func TestZerionAPIKeyIsPlatformSecret(t *testing.T) {
	if !isPlatformSecretName("zerion_api_key") || !isPlatformSecretName("ZERION_API_KEY") {
		t.Error("zerion_api_key must stay out of apContext.configVars")
	}
}
