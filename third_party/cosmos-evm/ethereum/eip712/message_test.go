package eip712

import (
	"testing"

	"github.com/ethereum/go-ethereum/signer/core/apitypes"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestCreateEIP712MessagePayloadStringifiesOpaqueJSONMsg(t *testing.T) {
	t.Parallel()

	data := []byte(`{
		"account_number":"0",
		"chain_id":"evm-1",
		"fee":{"amount":[],"gas":"200000"},
		"memo":"",
		"msgs":[{
			"type":"wasm/MsgExecuteContract",
			"value":{
				"contract":"cosmos1contract",
				"funds":[],
				"msg":{"transfer":{"amount":"10","recipient":"cosmos1recipient"}},
				"sender":"cosmos1sender"
			}
		}],
		"sequence":"0"
	}`)

	payload, err := createEIP712MessagePayload(data)
	require.NoError(t, err)

	msg := payload.payload.Get("msg0.value.msg")
	require.Equal(t, gjson.String, msg.Type)
	require.JSONEq(t, `{"transfer":{"amount":"10","recipient":"cosmos1recipient"}}`, msg.Str)

	types, err := createEIP712Types(payload)
	require.NoError(t, err)
	require.Contains(t, types["TypeValue0"], apitypes.Type{Name: "msg", Type: ethString})
	require.NotContains(t, types, "TypeValueMsg0")
}

func TestCreateEIP712MessagePayloadHandlesNestedAndArrayJSONMsg(t *testing.T) {
	t.Parallel()

	data := []byte(`{
		"account_number":"0",
		"chain_id":"evm-1",
		"fee":{"amount":[],"gas":"200000"},
		"memo":"",
		"msgs":[{
			"type":"cosmos.authz.v1beta1/MsgExec",
			"value":{"msgs":[{"type":"wasm/MsgExecuteContract","value":{"msg":[{"mint":{}},2]}}]}
		}],
		"sequence":"0"
	}`)

	payload, err := createEIP712MessagePayload(data)
	require.NoError(t, err)

	msg := payload.payload.Get("msg0.value.msgs.0.value.msg")
	require.Equal(t, gjson.String, msg.Type)
	require.JSONEq(t, `[{"mint":{}},2]`, msg.Str)
}

func TestCreateEIP712MessagePayloadStringifiesStringMsg(t *testing.T) {
	t.Parallel()

	for _, value := range []string{
		`"ordinary text"`,
		`"{\"already\":\"stringified\"}"`,
		`7`,
		`null`,
	} {
		data := []byte(`{
			"account_number":"0",
			"chain_id":"evm-1",
			"fee":{"amount":[],"gas":"200000"},
			"memo":"",
			"msgs":[{"type":"example/Msg","value":{"msg":` + value + `}}],
			"sequence":"0"
		}`)

		payload, err := createEIP712MessagePayload(data)
		require.NoError(t, err)
		msg := payload.payload.Get("msg0.value.msg")
		require.Equal(t, gjson.String, msg.Type)
		require.Equal(t, value, msg.Str)
	}
}

// An object msg and a string msg holding the same text are different
// contract inputs, so they must not share a typed-data digest (signature).
func TestWrapTxToTypedDataDistinguishesObjectAndStringMsg(t *testing.T) {
	t.Parallel()

	signDoc := func(msg string) []byte {
		return []byte(`{"account_number":"0","chain_id":"evm-1","fee":{"amount":[],"gas":"200000"},"memo":"",` +
			`"msgs":[{"type":"wasm/MsgExecuteContract","value":{"msg":` + msg + `}}],"sequence":"0"}`)
	}
	digest := func(msg string) []byte {
		typedData, err := WrapTxToTypedData(1, signDoc(msg))
		require.NoError(t, err)
		hash, _, err := apitypes.TypedDataAndHash(typedData)
		require.NoError(t, err)
		return hash
	}

	require.NotEqual(t, digest(`{"a":1}`), digest(`"{\"a\":1}"`))
}

func TestStringifyJSONMsgFieldsKeepsSpecialKeysLiteral(t *testing.T) {
	t.Parallel()

	raw := `{"a":"x","a*":[],"b":"y","b?":{},"c":"z","c|d":{},"e#":[],"@f":{},"g!":{},":h":{},"i.j":{},"k\\":{"msg":{"n":1}}}`
	result, err := stringifyJSONMsgFields(gjson.Parse(raw))
	require.NoError(t, err)

	expected := `{"a":"x","a*":[],"b":"y","b?":{},"c":"z","c|d":{},"e#":[],"@f":{},"g!":{},":h":{},"i.j":{},"k\\":{"msg":"{\"n\":1}"}}`
	require.JSONEq(t, expected, result.Raw)
}

func TestCreateEIP712MessagePayloadPreservesTypedObjects(t *testing.T) {
	t.Parallel()

	data := []byte(`{
		"account_number":"0",
		"chain_id":"evm-1",
		"fee":{"amount":[],"gas":"200000"},
		"memo":"",
		"msgs":[{"type":"example/Msg","value":{"details":{"enabled":true},"msg":"text"}}],
		"sequence":"0"
	}`)

	payload, err := createEIP712MessagePayload(data)
	require.NoError(t, err)
	require.True(t, payload.payload.Get("msg0.value.details").IsObject())
}
