package rest

import (
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/golang-jwt/jwt/v5"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"github.com/AvaProtocol/EigenLayer-AVS/aggregator/rest/generated"
	restmw "github.com/AvaProtocol/EigenLayer-AVS/aggregator/rest/middleware"
	"github.com/AvaProtocol/EigenLayer-AVS/core/auth"
	"github.com/AvaProtocol/EigenLayer-AVS/core/chainio/aa"
	"github.com/AvaProtocol/EigenLayer-AVS/core/config"
	"github.com/AvaProtocol/EigenLayer-AVS/core/taskengine"
	"github.com/AvaProtocol/EigenLayer-AVS/core/testutil"
	"github.com/AvaProtocol/EigenLayer-AVS/model"
	"github.com/AvaProtocol/EigenLayer-AVS/storage"
)

// Each simulated network returns its own nonce sequence and counts fee reads.
type routingRPC struct {
	chainID  int64
	nonces   atomic.Int32
	feeReads atomic.Int32
}

func (r *routingRPC) Call(_ map[string]any, _ string) hexutil.Bytes {
	r.nonces.Add(1)
	nonce := new(big.Int).Lsh(big.NewInt(1), 64)
	return common.LeftPadBytes(nonce.Add(nonce, big.NewInt(r.chainID)).Bytes(), 32)
}
func (r *routingRPC) GetCode(_ common.Address, _ string) hexutil.Bytes {
	r.feeReads.Add(1)
	return hexutil.Bytes{1}
}
func (r *routingRPC) GasPrice() hexutil.Uint64 { return 1 }

func TestWalletSignInAcrossChains(t *testing.T) {
	const primary, base, unichain = 1, 8453, 130
	pub, priv, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	s := newPartnerServerAud(t, pub, []string{scopeAuthExchange}, partnerStatusActive, "test-gateway")
	cfg := testutil.GetAggregatorConfig()
	cfg.Partners, cfg.PartnerAssertionAudience = s.config.Partners, s.config.PartnerAssertionAudience
	cfg.JwtSecret, cfg.IsGateway, cfg.SmartWallet.ChainID = testJwtSecret, true, primary
	readers := map[int64]*routingRPC{}
	s.smartWalletRpcByChain = map[int64]*ethclient.Client{}
	for _, id := range []int64{primary, base, unichain} {
		sw := *cfg.SmartWallet
		sw.ChainID = id
		// Give the eligibility check a valid pin even on the ineligible chain.
		sw.SMA7702Delegate, sw.SMA7702ImplHash = config.SMA7702Delegate(), config.SMA7702ImplHash()
		cfg.Chains = append(cfg.Chains, &config.ChainConfig{ChainID: id, SmartWallet: &sw})
		readers[id] = &routingRPC{chainID: id}
		server := rpc.NewServer()
		require.NoError(t, server.RegisterName("eth", readers[id]))
		client := ethclient.NewClient(rpc.DialInProc(server))
		t.Cleanup(server.Stop)
		t.Cleanup(client.Close)
		s.smartWalletRpcByChain[id] = client
	}
	s.smartWalletRpc = s.smartWalletRpcByChain[primary]
	db := testutil.TestMustDB()
	t.Cleanup(func() { storage.Destroy(db.(*storage.BadgerStorage)) })
	s.config = cfg
	s.engine = taskengine.New(db, cfg, nil, testutil.GetLogger())
	t.Cleanup(s.engine.Stop)
	router := echo.New()
	s.Mount(router)

	exchange, owner := signedWalletAuthRequest(t, base, time.Now().Add(time.Hour))
	claims := validClaims()
	claims["sub"], claims["scope"], claims["aud"] = owner.Hex(), scopeAuthExchange, cfg.PartnerAssertionAudience
	exchange.Header.Set(partnerAssertionHeader, signAssertion(t, priv, claims))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, exchange)
	require.Equal(t, http.StatusOK, rec.Code)
	var credential generated.AuthExchangeResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &credential))
	require.NotEmpty(t, credential.Token)

	wallet := common.HexToAddress("0x1000000000000000000000000000000000000001")
	factory := aa.MAv2FactoryAddress()
	require.NoError(t, storeWalletFixture(db, base, owner, &model.SmartWallet{
		Address: &wallet, Owner: &owner, Factory: &factory, Salt: big.NewInt(0),
	}))
	call := func(t *testing.T, token, method, path, body string, status int) []byte {
		t.Helper()
		req := httptest.NewRequest(method, "/api/v1"+path, strings.NewReader(body))
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		req.Header.Set(echo.HeaderAuthorization, "Bearer "+token)
		out := httptest.NewRecorder()
		router.ServeHTTP(out, req)
		require.Equal(t, status, out.Code, out.Body.String())
		return out.Body.Bytes()
	}

	t.Run("nonce and fee reads reach only the selected network", func(t *testing.T) {
		// A verified JWT without a chain hint uses the primary chain.
		legacy, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.RegisteredClaims{
			Subject: owner.Hex(), Issuer: auth.Issuer, ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		}).SignedString(testJwtSecret)
		require.NoError(t, err)
		for _, tc := range []struct {
			name, token    string
			explicit, want int64
		}{
			{"Unichain override", credential.Token, unichain, unichain},
			{"Base override", credential.Token, base, base},
			{"Base sign-in default", credential.Token, 0, base},
			{"gateway default", legacy, 0, primary},
		} {
			t.Run(tc.name, func(t *testing.T) {
				query, field := "", ""
				if tc.explicit != 0 {
					query = "?chainId=" + strconv.FormatInt(tc.explicit, 10)
					field = fmt.Sprintf(`"chainId":%d,`, tc.explicit)
				}
				for _, r := range readers {
					r.nonces.Store(0)
					r.feeReads.Store(0)
				}
				var nonce generated.NonceResponse
				raw := call(t, tc.token, http.MethodGet, "/wallets/"+wallet.Hex()+":getNonce"+query, "", http.StatusOK)
				require.NoError(t, json.Unmarshal(raw, &nonce))
				want := new(big.Int).Add(new(big.Int).Lsh(big.NewInt(1), 64), big.NewInt(tc.want))
				require.Equal(t, want.String(), nonce.Nonce)

				var fees generated.EstimateFeesResponse
				body := fmt.Sprintf(`{%s"runner":"%s","trigger":{"id":"start","name":"start","type":"manual","config":{"lang":"json"}},"nodes":[],"createdAt":1,"expireAt":2,"maxExecution":1}`, field, wallet.Hex())
				raw = call(t, tc.token, http.MethodPost, "/workflows:estimateFees", body, http.StatusOK)
				require.NoError(t, json.Unmarshal(raw, &fees))
				require.Equal(t, tc.want, fees.ChainId)
				for chain, r := range readers {
					var calls int32
					if chain == tc.want {
						calls = 1
					}
					require.Equal(t, calls, r.nonces.Load(), "nonce reads on %d", chain)
					require.Equal(t, calls, r.feeReads.Load(), "fee reads on %d", chain)
				}
			})
		}
	})
	t.Run("wallet visibility", func(t *testing.T) {
		for _, id := range []int64{base, unichain} {
			require.NoError(t, taskengine.StoreEOA7702Wallet(db, id, owner, config.SMA7702Delegate()))
		}
		// Exercise the archive/restore sequence and check both records after every request.
		for _, step := range []struct {
			name                  string
			addr                  common.Address
			body                  string
			status                int
			baseHidden, uniHidden bool
		}{
			{"hide EOA on Unichain", owner, `{"isHidden":true,"chainId":130}`, 200, false, true},
			{"unsupported chain", owner, `{"isHidden":false,"chainId":999999}`, 400, false, true},
			{"omit chain to hide EOA on Base", owner, `{"isHidden":true}`, 200, true, true},
			{"restore EOA on Unichain", owner, `{"isHidden":false,"chainId":130}`, 200, true, false},
			{"hide derived identity on Unichain", wallet, `{"isHidden":true,"chainId":130}`, 200, true, true},
			{"restore derived identity on Base", wallet, `{"isHidden":false,"chainId":8453}`, 200, false, false},
		} {
			t.Log(step.name)
			call(t, credential.Token, http.MethodPatch, "/wallets/"+step.addr.Hex(), step.body, step.status)
			for chain, want := range map[int64]bool{base: step.baseHidden, unichain: step.uniHidden} {
				stored, err := s.engine.StoredWallet(chain, owner, step.addr.Hex())
				require.NoError(t, err)
				require.Equal(t, want, stored.IsHidden, "%s: visibility on %d", step.name, chain)
			}
		}
	})
	t.Run("stored workflow keeps each node's network", func(t *testing.T) {
		body := fmt.Sprintf(`{
			"name":"Cross-chain reads","chainId":1,"smartWalletAddress":"%[1]s",
			"inputVariables":{"settings":{"runner":"%[1]s"}},
			"trigger":{"id":"start","name":"manualTrigger","type":"manual","config":{"lang":"json"}},
			"nodes":[
				{"id":"b","name":"baseRead","type":"contractRead","config":{"chainId":8453,"contractAddress":"%[1]s"}},
				{"id":"u","name":"unichainRead","type":"contractRead","config":{"chainId":130,"contractAddress":"%[1]s"}}],
			"edges":[{"id":"e1","source":"start","target":"b"},{"id":"e2","source":"b","target":"u"}]
		}`, wallet.Hex())
		raw := call(t, credential.Token, http.MethodPost, "/workflows", body, http.StatusCreated)
		var created generated.Workflow
		require.NoError(t, json.Unmarshal(raw, &created))
		raw = call(t, credential.Token, http.MethodGet, "/workflows/"+created.Id, "", http.StatusOK)
		var saved generated.Workflow
		require.NoError(t, json.Unmarshal(raw, &saved))
		require.Len(t, saved.Nodes, 2)
		for i, chain := range []int64{base, unichain} {
			node, err := saved.Nodes[i].AsContractReadNode()
			require.NoError(t, err)
			require.NotNil(t, node.Config)
			require.Equal(t, chain, node.Config.ChainId)
		}
	})
	t.Run("missing fee reader returns unavailable", func(t *testing.T) {
		client := s.smartWalletRpcByChain[unichain]
		delete(s.smartWalletRpcByChain, unichain)
		t.Cleanup(func() { s.smartWalletRpcByChain[unichain] = client })
		raw := call(t, credential.Token, http.MethodPost, "/workflows:estimateFees", `{"chainId":130}`, http.StatusServiceUnavailable)
		var problem restmw.Problem
		require.NoError(t, json.Unmarshal(raw, &problem))
		require.Equal(t, "FEES_UNAVAILABLE", problem.Code)
	})
	t.Run("operation restrictions", func(t *testing.T) {
		for _, tc := range []struct{ name, path, body, code string }{
			{"unknown fee network", "/workflows:estimateFees", `{"chainId":999999}`, "FEES_BAD_CHAIN_ID"},
			{"delegation unavailable on Unichain", "/wallets/" + owner.Hex() + "/delegation:prepare", `{"chainId":130}`, "DELEGATION_CHAIN_NOT_FIRST"},
			{"execution requires its own signature", "/executions/" + model.GenerateID() + ":submit", `{}`, "OWNER_EXECUTION_INVALID"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				raw := call(t, credential.Token, http.MethodPost, tc.path, tc.body, http.StatusBadRequest)
				var problem restmw.Problem
				require.NoError(t, json.Unmarshal(raw, &problem))
				require.Equal(t, tc.code, problem.Code)
			})
		}
	})
}
