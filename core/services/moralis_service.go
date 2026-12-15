package services

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	sdklogging "github.com/Layr-Labs/eigensdk-go/logging"
	"github.com/go-resty/resty/v2"
)

// MoralisService provides Web3 data using Moralis Web3 Data API
// Currently focused on native token price data but can be extended for other Moralis features such as:
// - NFT data and metadata
// - DeFi protocol data
// - Token transfers and transaction history
// - Wallet balances and portfolio data
// - Block and transaction data
// Implements singleton pattern for aggregator-wide shared instance
type MoralisService struct {
	apiKey     string
	httpClient *resty.Client
	logger     sdklogging.Logger

	// Cache for price data with TTL
	cache    map[string]*CachedPrice
	cacheMux sync.RWMutex
	cacheTTL time.Duration

	// Chain ID to native token mapping
	chainTokens map[int64]ChainToken
}

// ChainToken represents native token information for a blockchain
type ChainToken struct {
	Symbol       string `json:"symbol"`
	Decimals     int    `json:"decimals"`
	ContractAddr string `json:"contract_addr,omitempty"` // For wrapped tokens like WETH
}

// CachedPrice represents a cached price entry with timestamp
type CachedPrice struct {
	Price     *big.Float `json:"price"`
	Symbol    string     `json:"symbol"`
	Timestamp time.Time  `json:"timestamp"`
}

// MoralisTokenPriceResponse represents Moralis API response for token price
type MoralisTokenPriceResponse struct {
	TokenName     string `json:"tokenName"`
	TokenSymbol   string `json:"tokenSymbol"`
	TokenLogo     string `json:"tokenLogo"`
	TokenDecimals string `json:"tokenDecimals"`
	NativePrice   struct {
		Value    string `json:"value"`
		Decimals int    `json:"decimals"`
		Name     string `json:"name"`
		Symbol   string `json:"symbol"`
		Address  string `json:"address"`
	} `json:"nativePrice"`
	UsdPrice                float64 `json:"usdPrice"`
	UsdPriceFormatted       string  `json:"usdPriceFormatted"`
	ExchangeAddress         string  `json:"exchangeAddress"`
	ExchangeName            string  `json:"exchangeName"`
	TokenAddress            string  `json:"tokenAddress"`
	PriceLastChangedAtBlock string  `json:"priceLastChangedAtBlock"`
	BlockTimestamp          string  `json:"blockTimestamp"`
	PossibleSpam            bool    `json:"possibleSpam"`
	VerifiedContract        bool    `json:"verifiedContract"`
}

// Singleton instance
var (
	moralisServiceInstance *MoralisService
	moralisOnce            sync.Once
)

// GetMoralisService returns the singleton instance of MoralisService
func GetMoralisService(apiKey string, logger sdklogging.Logger) *MoralisService {
	moralisOnce.Do(func() {
		moralisServiceInstance = &MoralisService{
			apiKey:      apiKey,
			httpClient:  resty.New().SetTimeout(10 * time.Second),
			logger:      logger,
			cache:       make(map[string]*CachedPrice),
			cacheTTL:    5 * time.Minute, // Cache prices for 5 minutes
			chainTokens: getChainTokenMapping(),
		}

		// Set common headers for Moralis API
		moralisServiceInstance.httpClient.SetHeaders(map[string]string{
			"Accept":     "application/json",
			"X-API-Key":  apiKey,
			"User-Agent": "AvaProtocol-EigenLayer-AVS/1.0",
		})

		logger.Info("🌐 Moralis Service initialized",
			"cache_ttl_minutes", 5,
			"supported_chains", len(moralisServiceInstance.chainTokens))
	})

	return moralisServiceInstance
}

// =============================================================================
// CONFIGURATION AND INITIALIZATION
// =============================================================================

// getChainTokenMapping returns native token information for supported chains.
// Keep in lockstep with chainIDToMoralisChain.
func getChainTokenMapping() map[int64]ChainToken {
	return map[int64]ChainToken{
		// Ethereum Mainnet and Testnet
		1: {
			Symbol:       "ETH",
			Decimals:     18,
			ContractAddr: "0xC02aaA39b223FE8D0A0e5C4F27eAD9083C756Cc2", // WETH for price lookup
		},
		11155111: { // Sepolia
			Symbol:       "ETH",
			Decimals:     18,
			ContractAddr: "0xfFf9976782d46CC05630D1f6eBAb18b2324d6B14", // WETH on Sepolia
		},

		// Base Mainnet and Testnet
		8453: {
			Symbol:       "ETH",
			Decimals:     18,
			ContractAddr: "0x4200000000000000000000000000000000000006", // WETH on Base
		},
		84532: { // Base Sepolia
			Symbol:       "ETH",
			Decimals:     18,
			ContractAddr: "0x4200000000000000000000000000000000000006", // WETH on Base Sepolia
		},

		// BNB Smart Chain — native is BNB; Moralis prices via WBNB.
		56: {
			Symbol:       "BNB",
			Decimals:     18,
			ContractAddr: "0xbb4CdB9CBd36B01bD1cBaEBF2De08d9173bc095c",
		},

		// Arbitrum One — native is ETH; price via WETH.
		42161: {
			Symbol:       "ETH",
			Decimals:     18,
			ContractAddr: "0x82aF49447D8a07e3bd95BD0d56f35241523fBab1",
		},

		// OP Mainnet — native is ETH; price via OP-stack WETH predeploy.
		10: {
			Symbol:       "ETH",
			Decimals:     18,
			ContractAddr: "0x4200000000000000000000000000000000000006",
		},

		// Polygon PoS — native is POL; Moralis prices via WPOL (legacy WMATIC).
		137: {
			Symbol:       "POL",
			Decimals:     18,
			ContractAddr: "0x0d500B1d8E8eF31E21C99d1Db9A6444d3ADf1270",
		},

		// Hyperliquid EVM — native is HYPE. Moralis Data API does not list 999,
		// so nativePricingSupportedChains omits it and getFallbackPrice("HYPE")
		// fails closed (never the $2500 ETH fallback). ContractAddr is WHYPE
		// for if/when a price probe lands.
		999: {
			Symbol:       "HYPE",
			Decimals:     18,
			ContractAddr: "0x5555555555555555555555555555555555555555",
		},
		// Unichain (130) and Robinhood (4663) are deliberately absent: Moralis
		// Data API does not list them. GetNativeTokenPriceUSD then uses
		// getETHPrice() (live ETH on chain 1) — correct because both natives
		// are ETH. Do not add them here just to hit the $2500 hardcoded fallback.
		// Hyperliquid is listed above because its native is HYPE, not ETH.
	}
}

// =============================================================================
// PRICE DATA METHODS
// =============================================================================

// nativePricingSupportedChains lists the chain IDs for which Moralis
// actually returns a native-token price. Testnets aren't priced
// (their native tokens have no market value), so calling Moralis for
// them returns HTTP 400 "Chain is not supported" — captured as Sentry
// noise (EIGENLAYER-AVS-1R) without any change in user-visible
// behavior. Skip the HTTP call entirely for these chains and use the
// hardcoded fallback price directly.
//
// Add a chain here ONLY when Moralis's /erc20/.../price endpoint is
// verified to return data for it. ETH-native mainnets (Ethereum, Base,
// Arbitrum) may reuse the ETH hardcoded fallback if Moralis is down.
// BNB must not — see getFallbackPrice.
var nativePricingSupportedChains = map[int64]bool{
	1:     true, // Ethereum mainnet
	8453:  true, // Base mainnet
	56:    true, // BNB Smart Chain
	42161: true, // Arbitrum One
	10:    true, // OP Mainnet
	137:   true, // Polygon PoS
	// Unichain (130), Robinhood (4663), Hyperliquid (999) intentionally
	// absent — Moralis Data API does not list them. Hyperliquid is still in
	// chainTokens so GetNativeTokenSymbol returns HYPE and the ETH $2500
	// fallback cannot fire.
	// Testnets intentionally absent: 11155111 (Sepolia), 84532 (Base-Sepolia).
}

// GetNativeTokenPriceUSD implements PriceService interface
func (ms *MoralisService) GetNativeTokenPriceUSD(chainID int64) (*big.Float, error) {
	chainToken, exists := ms.chainTokens[chainID]
	if !exists {
		ms.logger.Warn("Unsupported chain ID for price lookup", "chain_id", chainID)
		// Return ETH price as fallback for unsupported chains
		return ms.getETHPrice()
	}

	// Check cache first — applies before the testnet-skip check so a
	// recent fallback value stays warm across calls in the same window.
	cacheKey := fmt.Sprintf("chain_%d", chainID)
	if cachedPrice := ms.getCachedPrice(cacheKey); cachedPrice != nil {
		ms.logger.Debug("Using cached price",
			"chain_id", chainID,
			"symbol", cachedPrice.Symbol,
			"price_usd", cachedPrice.Price,
			"age_seconds", int(time.Since(cachedPrice.Timestamp).Seconds()))
		return cachedPrice.Price, nil
	}

	// Testnet skip: Moralis returns 400 "Chain is not supported" for testnet
	// native pricing. Use the hardcoded fallback directly — same value the
	// existing error path would produce after the 400, but without one round-
	// trip of latency or a Sentry capture. Cache the fallback so subsequent
	// calls within the cache window hit the warm path.
	if !nativePricingSupportedChains[chainID] {
		fallback, fbErr := ms.getFallbackPrice(chainToken.Symbol)
		if fbErr != nil {
			return nil, fbErr
		}
		ms.setCachedPrice(cacheKey, fallback, chainToken.Symbol)
		return fallback, nil
	}

	// Fetch fresh price from Moralis API
	price, err := ms.fetchTokenPrice(chainID, chainToken)
	if err != nil {
		ms.logger.Error("Failed to fetch token price from Moralis",
			"chain_id", chainID,
			"symbol", chainToken.Symbol,
			"error", err)

		fallback, fbErr := ms.getFallbackPrice(chainToken.Symbol)
		if fbErr != nil {
			return nil, fmt.Errorf("moralis price fetch failed and no safe fallback for %s: %w", chainToken.Symbol, err)
		}
		return fallback, nil
	}

	// Cache the result
	ms.setCachedPrice(cacheKey, price, chainToken.Symbol)

	ms.logger.Debug("Fetched fresh token price",
		"chain_id", chainID,
		"symbol", chainToken.Symbol,
		"price_usd", price)

	return price, nil
}

// GetNativeTokenSymbol implements PriceService interface
func (ms *MoralisService) GetNativeTokenSymbol(chainID int64) string {
	if chainToken, exists := ms.chainTokens[chainID]; exists {
		return chainToken.Symbol
	}
	return "ETH" // Default fallback
}

// NativeTokenSymbol is GetNativeTokenSymbol without a MoralisService, for
// user-facing copy that must name the coin that pays gas (BNB on BNB Smart
// Chain) even when the gateway has no Moralis API key.
func NativeTokenSymbol(chainID int64) string {
	if chainToken, exists := getChainTokenMapping()[chainID]; exists {
		return chainToken.Symbol
	}
	return "ETH"
}

// NativeUsdPriceIsLive reports whether GetNativeTokenPriceUSD can obtain a
// native USD price for chainID. Unmapped IDs and ETH-natives inherit the ETH
// fallback. Non-ETH natives without a Moralis Data API source (Hyperliquid
// HYPE today) return false, so the gateway can flag unpriceable outstanding balances.
//
// Instance-free so taskengine can still fail closed when priceService is nil
// (no Moralis API key). MoralisService.HasLiveNativeUsdPrice uses the same
// rule against the instance map.
func NativeUsdPriceIsLive(chainID int64) bool {
	return nativeUsdPriceIsLive(getChainTokenMapping(), chainID)
}

// HasLiveNativeUsdPrice implements taskengine.PriceService.
func (ms *MoralisService) HasLiveNativeUsdPrice(chainID int64) bool {
	return nativeUsdPriceIsLive(ms.chainTokens, chainID)
}

func nativeUsdPriceIsLive(chainTokens map[int64]ChainToken, chainID int64) bool {
	tok, ok := chainTokens[chainID]
	if !ok || strings.EqualFold(tok.Symbol, "ETH") {
		return true
	}
	return nativePricingSupportedChains[chainID]
}

// GetERC20PriceUSD fetches the USD price for an ERC20 contract on the given
// chain. Returns an error when the price isn't available — callers render
// "$?" rather than fabricate a number. No internal $1.00 / fallback.
//
// NOTE: Stablecoin shortcut (taskengine.LookupStablecoinSymbol → $1.00) is
// applied at the caller layer in taskengine, not here, to keep the
// services/taskengine dependency direction correct.
func (ms *MoralisService) GetERC20PriceUSD(chainID int64, contractAddress string) (*big.Float, error) {
	if contractAddress == "" {
		return nil, fmt.Errorf("contract address required")
	}

	moralisChain := ms.chainIDToMoralisChain(chainID)
	if moralisChain == "" {
		return nil, fmt.Errorf("unsupported chain ID: %d", chainID)
	}

	cacheKey := fmt.Sprintf("erc20_%d_%s", chainID, contractAddress)
	if cached := ms.getCachedPrice(cacheKey); cached != nil {
		return cached.Price, nil
	}

	if ms.apiKey == "" {
		return nil, fmt.Errorf("moralis API key not configured")
	}

	url := fmt.Sprintf("https://deep-index.moralis.io/api/v2.2/erc20/%s/price", contractAddress)
	resp, err := ms.httpClient.R().
		SetQueryParams(map[string]string{"chain": moralisChain}).
		SetHeader("X-API-Key", ms.apiKey).
		SetResult(&MoralisTokenPriceResponse{}).
		Get(url)
	if err != nil {
		return nil, fmt.Errorf("moralis ERC20 price request failed: %w", err)
	}
	if resp.StatusCode() != 200 {
		return nil, fmt.Errorf("moralis ERC20 price returned status %d: %s", resp.StatusCode(), resp.String())
	}
	result := resp.Result().(*MoralisTokenPriceResponse)
	if result.UsdPrice <= 0 {
		return nil, fmt.Errorf("invalid ERC20 price from Moralis: %f", result.UsdPrice)
	}
	price := big.NewFloat(result.UsdPrice)
	ms.setCachedPrice(cacheKey, price, "")
	return price, nil
}

// GetPriceDataAge returns the age of cached price data in seconds
func (ms *MoralisService) GetPriceDataAge(chainID int64) int64 {
	cacheKey := fmt.Sprintf("chain_%d", chainID)
	ms.cacheMux.RLock()
	defer ms.cacheMux.RUnlock()

	if cachedPrice, exists := ms.cache[cacheKey]; exists {
		return int64(time.Since(cachedPrice.Timestamp).Seconds())
	}
	return -1 // No cached data
}

// fetchTokenPrice fetches token price from Moralis Web3 Data API
func (ms *MoralisService) fetchTokenPrice(chainID int64, chainToken ChainToken) (*big.Float, error) {
	if ms.apiKey == "" {
		// Try to return cached price as fallback
		cacheKey := fmt.Sprintf("chain_%d", chainID)
		ms.cacheMux.RLock()
		cachedPrice, exists := ms.cache[cacheKey]
		ms.cacheMux.RUnlock()
		if exists {
			return cachedPrice.Price, nil
		}
		return nil, fmt.Errorf("moralis API key not configured and no cached price available")
	}

	// Convert chainID to Moralis chain format
	moralisChain := ms.chainIDToMoralisChain(chainID)
	if moralisChain == "" {
		return nil, fmt.Errorf("unsupported chain ID: %d", chainID)
	}

	url := fmt.Sprintf("https://deep-index.moralis.io/api/v2.2/erc20/%s/price", chainToken.ContractAddr)

	resp, err := ms.httpClient.R().
		SetQueryParams(map[string]string{
			"chain": moralisChain,
		}).
		SetResult(&MoralisTokenPriceResponse{}).
		Get(url)

	if err != nil {
		return nil, fmt.Errorf("moralis API request failed: %w", err)
	}

	if resp.StatusCode() != 200 {
		return nil, fmt.Errorf("moralis API returned status %d: %s", resp.StatusCode(), resp.String())
	}

	result := resp.Result().(*MoralisTokenPriceResponse)

	// Validate response
	if result.UsdPrice <= 0 {
		return nil, fmt.Errorf("invalid price data from Moralis: %f", result.UsdPrice)
	}

	return big.NewFloat(result.UsdPrice), nil
}

// chainIDToMoralisChain converts chain ID to Moralis chain identifier.
func (ms *MoralisService) chainIDToMoralisChain(chainID int64) string {
	switch chainID {
	case 1:
		return "eth"
	case 11155111:
		return "sepolia"
	case 8453:
		return "base"
	case 84532:
		return "base-sepolia"
	case 56:
		return "bsc"
	case 42161:
		return "arbitrum"
	case 10:
		return "optimism"
	case 137:
		return "polygon"
	default:
		return ""
	}
}

// getCachedPrice retrieves cached price if still valid
func (ms *MoralisService) getCachedPrice(cacheKey string) *CachedPrice {
	ms.cacheMux.RLock()
	defer ms.cacheMux.RUnlock()

	if cachedPrice, exists := ms.cache[cacheKey]; exists {
		if time.Since(cachedPrice.Timestamp) < ms.cacheTTL {
			return cachedPrice
		}
		// Cache expired, will be cleaned up later
	}
	return nil
}

// setCachedPrice stores price in cache
func (ms *MoralisService) setCachedPrice(cacheKey string, price *big.Float, symbol string) {
	ms.cacheMux.Lock()
	defer ms.cacheMux.Unlock()

	ms.cache[cacheKey] = &CachedPrice{
		Price:     price,
		Symbol:    symbol,
		Timestamp: time.Now(),
	}
}

// getETHPrice returns ETH price as fallback
func (ms *MoralisService) getETHPrice() (*big.Float, error) {
	return ms.GetNativeTokenPriceUSD(1) // Ethereum mainnet
}

// getFallbackPrice returns a hardcoded USD price when Moralis is unavailable.
// Only ETH has a fallback: it is the native on Ethereum / Base / Arbitrum, and
// the existing testnet skip path depends on it. Non-ETH natives (BNB) must
// not inherit $2500 — ConvertUSDToWei divides by this number, so an ETH-shaped
// BNB price would silently undercharge. Callers treat a non-nil error as
// "no price", not "use ETH anyway".
func (ms *MoralisService) getFallbackPrice(symbol string) (*big.Float, error) {
	switch strings.ToUpper(strings.TrimSpace(symbol)) {
	case "ETH":
		return big.NewFloat(2500.0), nil
	default:
		return nil, fmt.Errorf("no hardcoded fallback price for native token %q", symbol)
	}
}

// CleanupCache removes expired cache entries (called periodically)
func (ms *MoralisService) CleanupCache() {
	ms.cacheMux.Lock()
	defer ms.cacheMux.Unlock()

	now := time.Now()
	for key, cachedPrice := range ms.cache {
		if now.Sub(cachedPrice.Timestamp) > ms.cacheTTL {
			delete(ms.cache, key)
		}
	}
}

// GetSupportedChains returns list of supported chain IDs
func (ms *MoralisService) GetSupportedChains() []int64 {
	chains := make([]int64, 0, len(ms.chainTokens))
	for chainID := range ms.chainTokens {
		chains = append(chains, chainID)
	}
	return chains
}

// =============================================================================
// UTILITY AND HEALTH METHODS
// =============================================================================

// Health check method for monitoring
func (ms *MoralisService) HealthCheck(ctx context.Context) error {
	// Try to fetch ETH price as a health check
	_, err := ms.GetNativeTokenPriceUSD(1) // Ethereum mainnet
	if err != nil {
		return fmt.Errorf("moralis service health check failed: %w", err)
	}
	return nil
}

// =============================================================================
// FUTURE FEATURES (PLACEHOLDER)
// =============================================================================
// The following methods can be added as needed:
//
// NFT DATA METHODS:
// - GetNFTsByWallet(walletAddress, chainID) - Get NFTs owned by a wallet
// - GetNFTMetadata(contractAddr, tokenId, chainID) - Get NFT metadata
// - GetNFTTransfers(contractAddr, chainID) - Get NFT transfer history
//
// TOKEN DATA METHODS:
// - GetTokenBalances(walletAddress, chainID) - Get all token balances
// - GetTokenTransfers(walletAddress, chainID) - Get token transfer history
// - GetTokenMetadata(contractAddr, chainID) - Get token metadata
//
// DEFI DATA METHODS:
// - GetDeFiPositions(walletAddress, chainID) - Get DeFi positions
// - GetLiquidityPools(chainID) - Get liquidity pool data
//
// TRANSACTION DATA METHODS:
// - GetTransactionsByWallet(walletAddress, chainID) - Get transaction history
// - GetBlockData(blockNumber, chainID) - Get block information
