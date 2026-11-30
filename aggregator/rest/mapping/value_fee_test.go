package mapping

import (
	"encoding/json"
	"testing"

	avsproto "github.com/AvaProtocol/EigenLayer-AVS/protobuf"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func TestValueFeeDisabledFieldsReachEstimateAndExecutionJSON(t *testing.T) {
	fee := &avsproto.ValueFee{
		Fee:                  &avsproto.Fee{Amount: "0", Unit: "PERCENTAGE"},
		ChargeAmount:         &avsproto.Fee{Amount: "0", Unit: "WEI"},
		Enabled:              proto.Bool(false),
		MatchedRule:          "default_on_chain_execution",
		ClassificationMethod: "ruleBased",
		Tier:                 avsproto.ExecutionTier_EXECUTION_TIER_1,
	}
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

func TestValueFeeHistoricalAndPendingExecutionJSON(t *testing.T) {
	// V1 execution records were stored with proto field names.
	var old avsproto.Execution
	require.NoError(t, protojson.Unmarshal([]byte(`{"value_fee":{"fee":{"amount":"0.03","unit":"PERCENTAGE"},"tier":"EXECUTION_TIER_1","classification_method":"ruleBased"}}`), &old))
	historical, err := ProtoToOpenAPIExecution(&old, "workflow")
	require.NoError(t, err)
	require.NotNil(t, historical.ValueFee)
	require.Equal(t, "0.03", historical.ValueFee.Fee.Amount)
	require.Nil(t, historical.ValueFee.Enabled)
	require.Nil(t, historical.ValueFee.ChargeAmount)

	pending, err := ProtoToOpenAPIExecution(&avsproto.Execution{Status: avsproto.ExecutionStatus_EXECUTION_STATUS_PENDING}, "workflow")
	require.NoError(t, err)
	require.Nil(t, pending.ValueFee)
}
