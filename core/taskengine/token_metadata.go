package taskengine

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/AvaProtocol/EigenLayer-AVS/core/taskengine/tokenwhitelist"
	sdklogging "github.com/Layr-Labs/eigensdk-go/logging"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
)

// TokenMetadata represents ERC20 token information
type TokenMetadata struct {
	Id       string `json:"id"`
	Name     string `json:"name"`
	Symbol   string `json:"symbol"`
	Decimals uint32 `json:"decimals"`
	Source   string `json:"source"` // "whitelist" or "rpc"
}

// TokenMetadataFetcher fetches metadata for a single ERC-20 contract.
// Replaces TokenEnrichmentService.fetchTokenMetadataFromRPC when set —
// the gateway uses a worker-routed implementation (see worker_token_fetcher.go)
// so the gateway itself doesn't need direct chain-RPC connections.
//
// Returning (nil, nil) is interpreted as "not found in any source"
// (matches the no-rpc-client fallback behavior). Returning a non-nil
// error means the fetch itself failed (worker unreachable, network etc).
//
// TODO(phase-b): thread context.Context through this signature so
// callers can propagate graceful-shutdown cancellation instead of
// relying on the worker-fetcher's internal timeout. Deferred to keep
// Phase A's blast radius zero: adding ctx here ripples to all five
// callsites that consume TokenEnrichmentService.GetTokenMetadata.
type TokenMetadataFetcher func(contractAddress string) (*TokenMetadata, error)

// TokenEnrichmentService handles token metadata lookup and enrichment
type TokenEnrichmentService struct {
	cache    map[string]*TokenMetadata // In-memory cache: address -> metadata
	cacheMux sync.RWMutex              // Protect cache access

	// rpcClient is used when fetcher is nil. Either rpcClient OR fetcher
	// must be non-nil for cache-miss lookups to work; if both are nil the
	// service is whitelist-only.
	rpcClient *ethclient.Client
	fetcher   TokenMetadataFetcher

	chainID uint64
	logger  sdklogging.Logger

	// ERC20 ABI for contract calls (used only when rpcClient is set)
	erc20ABI abi.ABI
}

// Standard ERC20 function signatures
const (
	erc20ABI_JSON = `[
		{
			"constant": true,
			"inputs": [],
			"name": "name",
			"outputs": [{"name": "", "type": "string"}],
			"type": "function"
		},
		{
			"constant": true,
			"inputs": [],
			"name": "symbol", 
			"outputs": [{"name": "", "type": "string"}],
			"type": "function"
		},
		{
			"constant": true,
			"inputs": [],
			"name": "decimals",
			"outputs": [{"name": "", "type": "uint8"}],
			"type": "function"
		}
	]`
)

// Chain ID constants
const (
	ChainIDEthereum           uint64 = 1
	ChainIDSepolia            uint64 = 11155111
	ChainIDBase               uint64 = 8453
	ChainIDBaseSepolia        uint64 = 84532
	ChainIDBNBMainnet         uint64 = 56
	ChainIDArbitrumOne        uint64 = 42161
	ChainIDOptimismMainnet    uint64 = 10
	ChainIDUnichainMainnet    uint64 = 130
	ChainIDRobinhoodMainnet   uint64 = 4663
	ChainIDPolygonMainnet     uint64 = 137
	ChainIDHyperliquidMainnet uint64 = 999
)

// Native token sentinel address used by Moralis and other services
// to represent native ETH across all chains
const NativeTokenAddress = "0xeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"

// NativeTokenAddressChecksummed is the EIP-55 checksummed form of the sentinel,
// used in balance node output so clients can match it case-insensitively.
const NativeTokenAddressChecksummed = "0xEeeeeEeeeEeEeeEeEeEeeEEEeeeeEeeeeeeeEEeE"

// isNativeToken checks if the given address is the native token sentinel
func isNativeToken(address string) bool {
	return strings.ToLower(address) == NativeTokenAddress
}

// nativeTokenMetadataForChain returns metadata for the native gas token
// on chainID. ETH-native chains (and unknown IDs) return Ether; BNB, POL,
// and HYPE are the named exceptions.
func nativeTokenMetadataForChain(chainID uint64) *TokenMetadata {
	meta := &TokenMetadata{
		Id:       NativeTokenAddress,
		Name:     "Ether",
		Symbol:   "ETH",
		Decimals: 18,
		Source:   "native",
	}
	switch chainID {
	case ChainIDBNBMainnet:
		meta.Name = "BNB"
		meta.Symbol = "BNB"
	case ChainIDPolygonMainnet:
		meta.Name = "POL"
		meta.Symbol = "POL"
	case ChainIDHyperliquidMainnet:
		meta.Name = "HYPE"
		meta.Symbol = "HYPE"
	}
	return meta
}

// NewTokenEnrichmentService creates a token enrichment service that talks
// to the chain directly via rpcClient. The constructor calls rpcClient.ChainID
// to detect the chain — useful in single-chain mode where the chain isn't
// known up front. Gateway-mode callers should prefer
// NewWorkerRoutedTokenEnrichmentService instead, which doesn't require a
// direct chain RPC connection.
func NewTokenEnrichmentService(rpcClient *ethclient.Client, logger sdklogging.Logger) (*TokenEnrichmentService, error) {
	if rpcClient == nil {
		return nil, fmt.Errorf("RPC client is required for TokenEnrichmentService - cannot operate without chain connection")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	chainID, err := rpcClient.ChainID(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get chain ID from RPC: %w", err)
	}

	return newTokenEnrichmentService(chainID.Uint64(), rpcClient, nil, logger)
}

// NewWorkerRoutedTokenEnrichmentService creates a token enrichment service that
// fetches metadata via the supplied fetcher (typically backed by a chain
// worker's GetTokenMetadata gRPC) instead of dialing the chain itself. This is
// the gateway's path: it removes the gateway's direct-RPC dependency for each
// chain it doesn't natively serve (only its own AVS chain).
//
// chainID is explicit (not detected) because there's no local RPC to ask.
// The whitelist load uses chainID to pick the right token-list file.
func NewWorkerRoutedTokenEnrichmentService(chainID uint64, fetcher TokenMetadataFetcher, logger sdklogging.Logger) (*TokenEnrichmentService, error) {
	if chainID == 0 {
		return nil, fmt.Errorf("chainID is required for worker-routed TokenEnrichmentService")
	}
	if fetcher == nil {
		return nil, fmt.Errorf("fetcher is required for worker-routed TokenEnrichmentService")
	}
	return newTokenEnrichmentService(chainID, nil, fetcher, logger)
}

// newTokenEnrichmentService is the shared constructor used by both public
// constructors. Caller is responsible for ensuring at least one of
// (rpcClient, fetcher) is non-nil if cache-miss lookups should succeed —
// when both are nil the service is whitelist-only.
func newTokenEnrichmentService(
	chainID uint64,
	rpcClient *ethclient.Client,
	fetcher TokenMetadataFetcher,
	logger sdklogging.Logger,
) (*TokenEnrichmentService, error) {
	parsedABI, err := abi.JSON(strings.NewReader(erc20ABI_JSON))
	if err != nil {
		return nil, fmt.Errorf("failed to parse ERC20 ABI: %w", err)
	}

	service := &TokenEnrichmentService{
		cache:     make(map[string]*TokenMetadata),
		rpcClient: rpcClient,
		fetcher:   fetcher,
		chainID:   chainID,
		logger:    logger,
		erc20ABI:  parsedABI,
	}

	if logger != nil {
		mode := "rpc"
		if fetcher != nil {
			mode = "worker-routed"
		}
		// "detected" was historically accurate when chainID came from
		// rpcClient.ChainID(); in worker-routed mode the chainID is
		// supplied by the caller, so use neutral wording.
		logger.Info("TokenEnrichmentService initializing", "chainID", service.chainID, "mode", mode)
	}

	if err := service.LoadWhitelist(); err != nil {
		if logger != nil {
			logger.Warn("Failed to load token whitelist", "error", err, "chainID", service.chainID)
		}
		// Don't fail initialization - we can still work with RPC/fetcher calls
	}

	if logger != nil {
		logger.Debug("TokenEnrichmentService initialized",
			"chainID", service.chainID,
			"whitelistTokens", len(service.cache))
	}

	return service, nil
}

// whitelistFileForChain returns the embedded token-list filename for chainID.
// skip=true means this chain has no sidecar yet — do not load another chain's
// list (CREATE2-shared addresses would be attributed to the wrong chain).
func whitelistFileForChain(chainID uint64) (filename string, skip bool) {
	switch chainID {
	case ChainIDEthereum:
		return "ethereum.json", false
	case ChainIDSepolia:
		return "sepolia.json", false
	case ChainIDBase:
		return "base.json", false
	case ChainIDBaseSepolia:
		return "base-sepolia.json", false
	case ChainIDBNBMainnet:
		return "bnb-mainnet.json", false
	case ChainIDUnichainMainnet:
		return "unichain.json", false
	case ChainIDRobinhoodMainnet:
		return "robinhood.json", false
	case ChainIDArbitrumOne:
		return "arbitrum.json", false
	case ChainIDOptimismMainnet, ChainIDPolygonMainnet, ChainIDHyperliquidMainnet:
		return "", true
	default:
		// Unknown chain: skip, don't inherit Ethereum's list. A CREATE2
		// address that exists on both would otherwise get ETH metadata.
		return "", true
	}
}

// LoadWhitelist loads token metadata from whitelist files
func (t *TokenEnrichmentService) LoadWhitelist() error {
	filename, skip := whitelistFileForChain(t.chainID)
	if skip {
		if t.logger != nil {
			t.logger.Info("No token whitelist sidecar for chain; metadata will come from RPC",
				"chainID", t.chainID)
		}
		return nil
	}

	// Read from the embedded FS — see core/taskengine/tokenwhitelist for
	// the source of truth. The data is baked into the binary so the
	// runtime doesn't care about the working directory.
	data, err := tokenwhitelist.FS.ReadFile(filename)
	if err != nil {
		return fmt.Errorf("failed to read embedded whitelist %s: %w", filename, err)
	}

	var tokens []TokenMetadata
	if err := json.Unmarshal(data, &tokens); err != nil {
		return fmt.Errorf("failed to parse embedded whitelist %s: %w", filename, err)
	}

	loaded, skipped := t.loadTokensIntoCache(tokens, filename)

	if t.logger != nil {
		t.logger.Debug("Loaded token whitelist",
			"file", filename,
			"loaded", loaded,
			"skipped", skipped,
			"chainID", t.chainID)
	}

	return nil
}

// loadTokensIntoCache copies parsed whitelist tokens into t.cache, lowercasing
// addresses and surfacing malformed entries. Returns counts for caller logging.
// decimals=0 is a heuristic — some legitimate ERC20s (e.g. WBTC variants) use
// non-18 decimals and a handful intentionally use 0; the warning is
// informational and does not skip the entry.
func (t *TokenEnrichmentService) loadTokensIntoCache(tokens []TokenMetadata, whitelistPath string) (loaded, skipped int) {
	t.cacheMux.Lock()
	defer t.cacheMux.Unlock()
	for _, token := range tokens {
		normalizedAddr := strings.ToLower(token.Id)
		if normalizedAddr == "" {
			skipped++
			if t.logger != nil {
				t.logger.Warn("Whitelist entry missing id, skipping",
					"file", whitelistPath, "name", token.Name, "symbol", token.Symbol)
			}
			continue
		}
		if token.Decimals == 0 {
			if t.logger != nil {
				t.logger.Warn("Whitelist entry has decimals=0; balance lookups will use 0-decimal formatting unless populated",
					"file", whitelistPath, "id", normalizedAddr, "symbol", token.Symbol)
			}
		}
		t.cache[normalizedAddr] = &TokenMetadata{
			Id:       normalizedAddr,
			Name:     token.Name,
			Symbol:   token.Symbol,
			Decimals: token.Decimals,
			Source:   "whitelist",
		}
	}
	return len(tokens) - skipped, skipped
}

// GetTokenMetadata retrieves token metadata, checking cache first, then RPC
func (t *TokenEnrichmentService) GetTokenMetadata(contractAddress string) (*TokenMetadata, error) {
	normalizedAddr := strings.ToLower(contractAddress)

	// Check if this is the native token sentinel address
	if isNativeToken(normalizedAddr) {
		metadata := nativeTokenMetadataForChain(t.chainID)
		if t.logger != nil {
			t.logger.Debug("Detected native token sentinel address",
				"address", normalizedAddr, "symbol", metadata.Symbol, "chainID", t.chainID)
		}

		// Cache it for consistency
		t.cacheMux.Lock()
		t.cache[normalizedAddr] = metadata
		t.cacheMux.Unlock()

		return metadata, nil
	}

	// Check cache first (this includes whitelist data)
	t.cacheMux.RLock()
	if cached, exists := t.cache[normalizedAddr]; exists {
		t.cacheMux.RUnlock()
		return cached, nil
	}
	t.cacheMux.RUnlock()

	// Not in cache/whitelist — dispatch to fetcher (worker-routed) or
	// direct RPC depending on how this service was constructed. If
	// neither is set, the service is whitelist-only and we report
	// "not found" to the caller via (nil, nil).
	var metadata *TokenMetadata
	var err error
	switch {
	case t.fetcher != nil:
		metadata, err = t.fetcher(contractAddress)
	case t.rpcClient != nil:
		metadata, err = t.fetchTokenMetadataFromRPC(contractAddress)
	default:
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if metadata == nil {
		// Fetcher signaled "not found" — propagate the whitelist-only
		// nil-result contract upward so callers can fall back to other
		// sources (Moralis, etc.) without seeing a synthetic error.
		return nil, nil
	}

	// Cache the result for future use
	t.cacheMux.Lock()
	t.cache[normalizedAddr] = metadata
	t.cacheMux.Unlock()

	if t.logger != nil {
		// metadata.Source is "rpc" for direct-RPC fetches, or whatever
		// the worker returned (typically "whitelist" or "rpc") for
		// worker-routed fetches — log it so this line stays accurate
		// regardless of which path executed.
		t.logger.Info("Fetched token metadata and cached",
			"address", contractAddress,
			"name", metadata.Name,
			"symbol", metadata.Symbol,
			"decimals", metadata.Decimals,
			"source", metadata.Source)
	}

	return metadata, nil
}

// fetchTokenMetadataFromRPC fetches token metadata directly from the blockchain
func (t *TokenEnrichmentService) fetchTokenMetadataFromRPC(contractAddress string) (*TokenMetadata, error) {
	addr := common.HexToAddress(contractAddress)

	// Create a bound contract instance
	contract := bind.NewBoundContract(addr, t.erc20ABI, t.rpcClient, t.rpcClient, t.rpcClient)

	metadata := &TokenMetadata{
		Id:     strings.ToLower(contractAddress),
		Source: "rpc",
	}

	// Call name() method
	var nameResult []interface{}
	err := contract.Call(&bind.CallOpts{}, &nameResult, "name")
	if err != nil {
		if t.logger != nil {
			t.logger.Warn("Failed to get token name", "address", contractAddress, "error", err)
		}
		metadata.Name = "Unknown Token"
	} else if len(nameResult) > 0 {
		if name, ok := nameResult[0].(string); ok {
			metadata.Name = name
		}
	}

	// Call symbol() method
	var symbolResult []interface{}
	err = contract.Call(&bind.CallOpts{}, &symbolResult, "symbol")
	if err != nil {
		if t.logger != nil {
			t.logger.Warn("Failed to get token symbol", "address", contractAddress, "error", err)
		}
		metadata.Symbol = "UNKNOWN"
	} else if len(symbolResult) > 0 {
		if symbol, ok := symbolResult[0].(string); ok {
			metadata.Symbol = symbol
		}
	}

	// Call decimals() method
	var decimalsResult []interface{}
	err = contract.Call(&bind.CallOpts{}, &decimalsResult, "decimals")
	if err != nil {
		if t.logger != nil {
			t.logger.Warn("Failed to get token decimals", "address", contractAddress, "error", err)
		}
		metadata.Decimals = 18 // Default to 18 decimals
	} else if len(decimalsResult) > 0 {
		if decimals, ok := decimalsResult[0].(uint8); ok {
			metadata.Decimals = uint32(decimals)
		}
	}

	return metadata, nil
}

// FormatTokenValue formats a value string using the specified decimal places
// The input value can be either hex (with 0x prefix) or decimal string
func (t *TokenEnrichmentService) FormatTokenValue(rawValue string, decimals uint32) string {
	// Convert string to big.Int - handle both hex and decimal formats
	value := new(big.Int)
	var ok bool

	// Check if it's a hex string (starts with 0x)
	if strings.HasPrefix(rawValue, "0x") {
		// Remove 0x prefix and parse as hex
		hexValue := rawValue[2:]
		_, ok = value.SetString(hexValue, 16)
	} else {
		// Parse as decimal string
		_, ok = value.SetString(rawValue, 10)
	}

	if !ok {
		if t.logger != nil {
			t.logger.Warn("Failed to parse token value", "rawValue", rawValue)
		}
		return "0"
	}

	// If decimals is 0, return as-is
	if decimals == 0 {
		return value.String()
	}

	// Calculate the divisor (10^decimals)
	divisor := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)

	// Divide value by divisor to get the main part
	quotient := new(big.Int).Div(value, divisor)
	remainder := new(big.Int).Mod(value, divisor)

	// If no fractional part, return just the quotient
	if remainder.Cmp(big.NewInt(0)) == 0 {
		return quotient.String()
	}

	// Format with decimal places
	// Pad remainder with leading zeros if necessary
	remainderStr := remainder.String()
	for len(remainderStr) < int(decimals) {
		remainderStr = "0" + remainderStr
	}

	// Remove trailing zeros from the fractional part
	remainderStr = strings.TrimRight(remainderStr, "0")

	// If no fractional part remains after trimming, return just the quotient
	if remainderStr == "" {
		return quotient.String()
	}

	return fmt.Sprintf("%s.%s", quotient.String(), remainderStr)
}

// IsERC20Contract performs a basic check to see if the contract implements ERC20
func (t *TokenEnrichmentService) IsERC20Contract(contractAddress string) bool {
	// Check cache first
	normalizedAddr := strings.ToLower(contractAddress)
	t.cacheMux.RLock()
	_, exists := t.cache[normalizedAddr]
	t.cacheMux.RUnlock()

	if exists {
		return true // If it's in our cache, we know it's ERC20
	}

	// If not in cache and no RPC client, assume it might be ERC20
	if t.rpcClient == nil {
		return true
	}

	// Try a simple symbol() call to check if it responds like ERC20
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	addr := common.HexToAddress(contractAddress)

	// Use low-level call to avoid errors stopping execution
	symbolData, err := t.erc20ABI.Pack("symbol")
	if err != nil {
		return false
	}

	msg := ethereum.CallMsg{
		To:   &addr,
		Data: symbolData,
	}

	_, err = t.rpcClient.CallContract(ctx, msg, nil)
	return err == nil // If the call succeeds, likely ERC20
}

// GetChainID returns the current chain ID
func (t *TokenEnrichmentService) GetChainID() uint64 {
	return t.chainID
}

// GetCacheSize returns the number of tokens in cache
func (t *TokenEnrichmentService) GetCacheSize() int {
	t.cacheMux.RLock()
	defer t.cacheMux.RUnlock()
	return len(t.cache)
}

// tokenServiceRegistry holds TokenEnrichmentService instances keyed by chain
// ID. Populated at startup by the aggregator/operator from each configured
// chain's RPC. In gateway mode the registry holds one entry per chain in
// chains[]; in single-chain mode it holds exactly one entry. Callers that
// know which chain a workflow targets should use
// GetTokenEnrichmentServiceForChain so token metadata lookups hit the right
// whitelist + RPC — otherwise a Sepolia USDC address routed through a
// mainnet-bound service falls back to symbol="UNKNOWN", decimals=18 (see
// fetchTokenMetadataFromRPC defaults).
var (
	tokenServiceRegistry      = make(map[uint64]*TokenEnrichmentService)
	tokenServiceRegistryMutex sync.RWMutex
)

// RegisterTokenEnrichmentService stores svc under its detected chain ID so
// callers can look it up later via GetTokenEnrichmentServiceForChain.
// Idempotent: re-registering the same chain replaces the prior entry.
// Services with chain ID 0 are rejected (chain ID is required for routing).
func RegisterTokenEnrichmentService(svc *TokenEnrichmentService) {
	if svc == nil || svc.chainID == 0 {
		return
	}
	tokenServiceRegistryMutex.Lock()
	tokenServiceRegistry[svc.chainID] = svc
	tokenServiceRegistryMutex.Unlock()
}

// GetTokenEnrichmentServiceForChain returns the registered service for the
// given chain ID, or nil when none is registered. Returns nil for chainID 0;
// callers wanting a "default" fallback should resolve to the legacy global
// themselves. Avoiding an implicit registry-size-1 shortcut keeps tests
// honest: SetTokenEnrichmentService(nil) for isolation won't silently get
// back a service that some earlier test leaked into the registry.
func GetTokenEnrichmentServiceForChain(chainID uint64) *TokenEnrichmentService {
	if chainID == 0 {
		return nil
	}
	tokenServiceRegistryMutex.RLock()
	defer tokenServiceRegistryMutex.RUnlock()
	return tokenServiceRegistry[chainID]
}
