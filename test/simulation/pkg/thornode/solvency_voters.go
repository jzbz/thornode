package thornode

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"

	"gitlab.com/thorchain/thornode/v3/common"
	thortypes "gitlab.com/thorchain/thornode/v3/x/thorchain/types"
)

// solvencyVoterStorePrefix is the x/thorchain KV key of a solvency voter up to the
// chain: prefixSolvencyVoter ("solvency_voter/") + "/" + upper("<chain>-<id>"),
// see keeperv1.SetSolvencyVoter. There is no query endpoint for solvency voters,
// so the simulation reads them from the store.
func solvencyVoterStorePrefix(chain common.Chain) []byte {
	return []byte("solvency_voter//" + strings.ToUpper(chain.String()) + "-")
}

// thornodeRPCURL is the CometBFT RPC endpoint. InitConfig sets
// BIFROST_THORCHAIN_CHAIN_RPC for the simulation users after this package's init
// ran, so it is read at call time.
func thornodeRPCURL() string {
	host := os.Getenv("BIFROST_THORCHAIN_CHAIN_RPC")
	if host == "" {
		host = "127.0.0.1:26657"
	}
	if !strings.HasPrefix(host, "http") {
		host = "http://" + host
	}
	return host
}

// GetSolvencyVoters returns every solvency voter for the chain held in the latest
// committed x/thorchain store, including voters that never reached consensus.
func GetSolvencyVoters(chain common.Chain) ([]thortypes.SolvencyVoter, error) {
	query := url.Values{}
	query.Set("path", `"/store/thorchain/subspace"`)
	query.Set("data", "0x"+hex.EncodeToString(solvencyVoterStorePrefix(chain)))
	var raw []byte
	if err := Get(thornodeRPCURL()+"/abci_query?"+query.Encode(), &raw); err != nil {
		return nil, fmt.Errorf("abci_query solvency voters for %s: %w", chain, err)
	}
	return decodeSolvencyVoterQuery(raw)
}

// decodeSolvencyVoterQuery decodes an abci_query /subspace response whose value is
// a KV-pairs protobuf of SolvencyVoter records.
func decodeSolvencyVoterQuery(raw []byte) ([]thortypes.SolvencyVoter, error) {
	var res struct {
		Result struct {
			Response struct {
				Code  uint32 `json:"code"`
				Log   string `json:"log"`
				Value string `json:"value"`
			} `json:"response"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
			Data    string `json:"data"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("decode abci_query response: %w", err)
	}
	if res.Error != nil {
		return nil, fmt.Errorf("abci_query error: %s %s", res.Error.Message, res.Error.Data)
	}
	if res.Result.Response.Code != 0 {
		return nil, fmt.Errorf("abci_query code %d: %s", res.Result.Response.Code, res.Result.Response.Log)
	}
	value, err := base64.StdEncoding.DecodeString(res.Result.Response.Value)
	if err != nil {
		return nil, fmt.Errorf("decode abci_query value: %w", err)
	}
	values, err := decodeKVPairValues(value)
	if err != nil {
		return nil, err
	}
	voters := make([]thortypes.SolvencyVoter, 0, len(values))
	for i, v := range values {
		var voter thortypes.SolvencyVoter
		if err = voter.Unmarshal(v); err != nil {
			return nil, fmt.Errorf("decode solvency voter %d: %w", i, err)
		}
		voters = append(voters, voter)
	}
	return voters, nil
}

// decodeKVPairValues returns the values of a cosmos-sdk kv.Pairs message
// (repeated Pair pairs = 1; Pair{bytes key = 1; bytes value = 2}). The SDK keeps
// that type internal to its store module, and the wire format is small enough to
// read with the standard library.
func decodeKVPairValues(buf []byte) ([][]byte, error) {
	var values [][]byte
	err := forEachBytesField(buf, func(field uint64, pair []byte) error {
		if field != 1 {
			return nil
		}
		var value []byte
		if err := forEachBytesField(pair, func(field uint64, b []byte) error {
			if field == 2 {
				value = b
			}
			return nil
		}); err != nil {
			return fmt.Errorf("decode kv pair: %w", err)
		}
		values = append(values, value)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("decode kv pairs: %w", err)
	}
	return values, nil
}

// forEachBytesField calls fn for every length-delimited field of a protobuf
// message and skips varint fields. Other wire types do not occur in kv.Pairs.
func forEachBytesField(buf []byte, fn func(field uint64, b []byte) error) error {
	for len(buf) > 0 {
		tag, n := binary.Uvarint(buf)
		if n <= 0 {
			return errors.New("malformed tag")
		}
		buf = buf[n:]
		field, wireType := tag>>3, tag&7
		switch wireType {
		case 0:
			if _, n = binary.Uvarint(buf); n <= 0 {
				return errors.New("malformed varint")
			}
			buf = buf[n:]
		case 2:
			size, n := binary.Uvarint(buf)
			if n <= 0 || size > uint64(len(buf)-n) {
				return errors.New("malformed length")
			}
			b := buf[n : n+int(size)]
			buf = buf[n+int(size):]
			if err := fn(field, b); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unexpected wire type %d for field %d", wireType, field)
		}
	}
	return nil
}
