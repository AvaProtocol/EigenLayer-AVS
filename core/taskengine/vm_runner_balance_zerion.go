package taskengine

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	avsproto "github.com/AvaProtocol/EigenLayer-AVS/protobuf"
	"github.com/ethereum/go-ethereum/common"
	"github.com/go-resty/resty/v2"
)

// Zerion is the BalanceNode's provider for chains the Moralis Data API does not
// index: Unichain (130), Robinhood Chain (4663) and HyperEVM (999). Decided
// 2026-12-13 (avs-infra chains/unichain.md, chains/robinhood.md); GoldRush was
// the alternative.
//
// Accepted limitations: Zerion has no approvals endpoint (the BalanceNode
// doesn't need one), and the account's free-tier key allows 1 request/second
// and 300 calls a day. A 429 gets one retry after the rate-limit window resets.
//
// Chain ids confirmed with GET /v1/chains/ on 2026-12-13.
var zerionChainIDMap = map[string]string{
	"unichain": "unichain",
	"130":      "unichain",
	"0x82":     "unichain",

	"robinhood":       "robinhood",
	"robinhood chain": "robinhood",
	"robinhood-chain": "robinhood",
	"4663":            "robinhood",
	"0x1237":          "robinhood",

	"hyperevm":        "hyperevm",
	"hyperliquid":     "hyperevm",
	"hyperliquid evm": "hyperevm",
	"999":             "hyperevm",
	"0x3e7":           "hyperevm",
}

// normalizeZerionChain maps a BalanceNode chain value to a Zerion chain id.
func normalizeZerionChain(chain string) (string, bool) {
	zerionChain, ok := zerionChainIDMap[strings.ToLower(strings.TrimSpace(chain))]
	return zerionChain, ok
}

// testZerionAPIBaseURL lets tests point the Zerion client at an httptest server.
var testZerionAPIBaseURL string

const (
	zerionAPIBaseURL = "https://api.zerion.io"
	// zerionPageSize is Zerion's maximum page size for wallet positions.
	zerionPageSize = 100
	// zerionMaxPages bounds a single BalanceNode read. A wallet with more simple
	// positions than this on one chain fails as incomplete rather than truncating.
	zerionMaxPages = 5
	// zerionRateLimitMaxWait caps the wait before the one retry after a 429.
	zerionRateLimitMaxWait = 2 * time.Second
)

type zerionImplementation struct {
	ChainID  string  `json:"chain_id"`
	Address  *string `json:"address"`
	Decimals int     `json:"decimals"`
}

type zerionPosition struct {
	Attributes struct {
		Quantity struct {
			Int      string `json:"int"`
			Decimals int    `json:"decimals"`
			Numeric  string `json:"numeric"`
		} `json:"quantity"`
		Value        *float64 `json:"value"`
		Price        *float64 `json:"price"`
		FungibleInfo struct {
			Name            string                 `json:"name"`
			Symbol          string                 `json:"symbol"`
			Implementations []zerionImplementation `json:"implementations"`
		} `json:"fungible_info"`
		Flags struct {
			IsTrash bool `json:"is_trash"`
		} `json:"flags"`
	} `json:"attributes"`
}

type zerionPositionsPage struct {
	Data  []zerionPosition `json:"data"`
	Links struct {
		Next *string `json:"next"`
	} `json:"links"`
}

// fetchZerionBalancesWithFiltering returns the same token maps as the Moralis
// path, applying the same tokenAddresses, zero-balance, spam and min-USD rules.
// Zerion lists only held positions, so a requested token the wallet doesn't
// hold is synthesized with a zero balance, as Moralis Phase 3 does.
func (vm *VM) fetchZerionBalancesWithFiltering(
	address, zerionChain, apiKey string,
	config *avsproto.BalanceNode_Config,
) ([]interface{}, error) {
	positions, err := vm.fetchZerionPositions(address, zerionChain, apiKey, config.IncludeSpam)
	if err != nil {
		return nil, err
	}

	requested := make(map[string]string) // lowercase -> checksummed
	for _, tokenAddr := range config.TokenAddresses {
		if !strings.EqualFold(tokenAddr, NativeTokenAddress) && common.IsHexAddress(tokenAddr) {
			checksummed := common.HexToAddress(tokenAddr).Hex()
			requested[strings.ToLower(checksummed)] = checksummed
		}
	}
	filterByAddress := len(config.TokenAddresses) > 0
	// Same smart default as Moralis: listing tokens implies keeping zero balances.
	includeZero := config.IncludeZeroBalances || filterByAddress

	result := make([]interface{}, 0, len(positions))
	found := make(map[string]bool)
	for _, position := range positions {
		token, isNative := zerionTokenMap(position, zerionChain)
		tokenAddr, _ := token["tokenAddress"].(string)

		if filterByAddress && !isNative {
			if _, ok := requested[strings.ToLower(tokenAddr)]; !ok {
				continue
			}
		}
		if position.Attributes.Flags.IsTrash && !config.IncludeSpam {
			continue
		}
		if !includeZero && token["balance"] == "0" {
			continue
		}
		if config.MinUsdValueCents > 0 {
			usdValue, _ := token["usdValue"].(float64)
			if usdValue < float64(config.MinUsdValueCents)/100.0 {
				continue
			}
		}
		found[strings.ToLower(tokenAddr)] = true
		result = append(result, token)
	}

	for lowercaseAddr, checksummed := range requested {
		if found[lowercaseAddr] {
			continue
		}
		result = append(result, map[string]interface{}{
			"symbol":           "UNKNOWN",
			"name":             "Unknown Token",
			"balance":          "0",
			"balanceFormatted": "0",
			"decimals":         18,
			"tokenAddress":     checksummed,
		})
	}
	return result, nil
}

// zerionTokenMap converts one simple position to the BalanceNode token map.
func zerionTokenMap(position zerionPosition, zerionChain string) (map[string]interface{}, bool) {
	attributes := position.Attributes
	decimals := attributes.Quantity.Decimals
	var contract string
	for _, implementation := range attributes.FungibleInfo.Implementations {
		if implementation.ChainID == zerionChain {
			decimals = implementation.Decimals
			if implementation.Address != nil {
				contract = *implementation.Address
			}
			break
		}
	}
	isNative := contract == "" || strings.EqualFold(contract, NativeTokenAddress)

	balance := attributes.Quantity.Int
	if balance == "" {
		balance = "0"
	}
	balanceFormatted := formatBalance(balance, decimals)

	token := map[string]interface{}{
		"symbol":           attributes.FungibleInfo.Symbol,
		"name":             attributes.FungibleInfo.Name,
		"balance":          balance,
		"balanceFormatted": balanceFormatted,
		"decimals":         decimals,
	}
	if isNative {
		token["tokenAddress"] = NativeTokenAddressChecksummed
	} else {
		token["tokenAddress"] = common.HexToAddress(contract).Hex()
	}
	// Like the Moralis path: omit a price or value Zerion doesn't have.
	if attributes.Price != nil && *attributes.Price > 0 {
		token["usdPrice"] = *attributes.Price
	}
	if attributes.Value != nil && *attributes.Value > 0 {
		token["usdValue"] = *attributes.Value
	}
	return token, isNative
}

// fetchZerionPositions reads the wallet's simple positions on one chain,
// following links.next up to zerionMaxPages.
func (vm *VM) fetchZerionPositions(address, zerionChain, apiKey string, includeSpam bool) ([]zerionPosition, error) {
	baseURL := zerionAPIBaseURL
	if testZerionAPIBaseURL != "" {
		baseURL = testZerionAPIBaseURL
	}
	trashFilter := "only_non_trash"
	if includeSpam {
		trashFilter = "no_filter"
	}

	client := resty.New().SetTimeout(30 * time.Second)
	// Don't carry the Authorization header to another host.
	client.SetRedirectPolicy(resty.NoRedirectPolicy())

	next := fmt.Sprintf(
		"%s/v1/wallets/%s/positions/?currency=usd&filter%%5Bpositions%%5D=only_simple&filter%%5Bchain_ids%%5D=%s&filter%%5Btrash%%5D=%s&page%%5Bsize%%5D=%d",
		baseURL, address, zerionChain, trashFilter, zerionPageSize,
	)
	positions := make([]zerionPosition, 0)
	for page := 0; page < zerionMaxPages; page++ {
		body, err := zerionGet(client, next, apiKey)
		if err != nil {
			return nil, err
		}
		var parsed zerionPositionsPage
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, fmt.Errorf("failed to parse Zerion positions: %w", err)
		}
		if parsed.Data == nil {
			return nil, fmt.Errorf("balance provider response has no token list")
		}
		positions = append(positions, parsed.Data...)
		if parsed.Links.Next == nil || strings.TrimSpace(*parsed.Links.Next) == "" {
			return positions, nil
		}
		next = *parsed.Links.Next
		if testZerionAPIBaseURL == "" && !strings.HasPrefix(next, zerionAPIBaseURL+"/") {
			return nil, fmt.Errorf("zerion pagination link points off-host")
		}
	}
	return nil, fmt.Errorf("balance provider response is incomplete: more than %d pages of holdings", zerionMaxPages)
}

// zerionGet sends one authenticated GET, retrying once after a 429.
func zerionGet(client *resty.Client, url, apiKey string) ([]byte, error) {
	send := func() (*resty.Response, error) {
		// HTTP Basic: the key is the username, the password is empty.
		return client.R().SetBasicAuth(apiKey, "").SetHeader("Accept", "application/json").Get(url)
	}
	resp, err := send()
	if err != nil {
		return nil, fmt.Errorf("failed to call Zerion API: %w", err)
	}
	if resp.StatusCode() == 429 {
		time.Sleep(zerionRateLimitWait(resp.Header().Get("ratelimit-reset")))
		resp, err = send()
		if err != nil {
			return nil, fmt.Errorf("failed to call Zerion API: %w", err)
		}
	}
	if resp.StatusCode() != 200 {
		body := resp.String()
		if len(body) > 300 {
			body = body[:300]
		}
		return nil, fmt.Errorf("zerion API returned status %d: %s", resp.StatusCode(), body)
	}
	return resp.Body(), nil
}

// zerionRateLimitWait turns a ratelimit-reset header (seconds) into a capped wait.
func zerionRateLimitWait(reset string) time.Duration {
	seconds, err := strconv.ParseFloat(strings.TrimSpace(reset), 64)
	if err != nil || seconds <= 0 {
		seconds = 1
	}
	wait := time.Duration(seconds * float64(time.Second))
	if wait > zerionRateLimitMaxWait {
		return zerionRateLimitMaxWait
	}
	return wait
}
