package mapping

import (
	"encoding/json"
	avsproto "github.com/AvaProtocol/EigenLayer-AVS/protobuf"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"testing"
)

func TestValueFeeDisabledFieldsReachEstimateAndExecutionJSON(t *testing.T) {
	fee := &avsproto.ValueFee{Fee: &avsproto.Fee{Amount: "0", Unit: "PERCENTAGE"}, ChargeAmount: &avsproto.Fee{Amount: "0", Unit: "WEI"}, Enabled: proto.Bool(false), MatchedRule: "default_on_chain_execution", ClassificationMethod: "ruleBased", Tier: avsproto.ExecutionTier_EXECUTION_TIER_1}
	estimate := ProtoToOpenAPIEstimateFees(&avsproto.EstimateFeesResp{ValueFee: fee})
	execution, err := ProtoToOpenAPIExecution(&avsproto.Execution{ValueFee: fee}, "workflow")
	require.NoError(t, err)
	for _, result := range []any{estimate, execution} {
		data, err := json.Marshal(result)
		require.NoError(t, err)
		var response struct {
			ValueFee map[string]any `json:"valueFee"`
		}
		require.NoError(t, json.Unmarshal(data, &response))
		require.Equal(t, false, response.ValueFee["enabled"])
		require.Equal(t, "default_on_chain_execution", response.ValueFee["matchedRule"])
		require.Equal(t, "ruleBased", response.ValueFee["classificationMethod"])
		require.Equal(t, map[string]any{"amount": "0", "unit": "WEI"}, response.ValueFee["chargeAmount"])
	}
}
