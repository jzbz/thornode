package utxo

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/rs/zerolog"
	. "gopkg.in/check.v1"

	sharedutxo "gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/shared/utxo"
	"gitlab.com/thorchain/thornode/v3/bifrost/pkg/chainclients/utxo/rpc"
	"gitlab.com/thorchain/thornode/v3/common"
	"gitlab.com/thorchain/thornode/v3/common/cosmos"
)

// unconfirmedSenderRPC serves a vault holding one confirmed output of 1 DOGE
// and one unconfirmed output of 2 DOGE in fakeTxID(1), whose input 0 spends
// output 0 of fakeTxID(2), paid to senderAddr. failing lists the txids whose
// getrawtransaction lookup fails. The caller closes the server.
func (s *DogecoinSignerSuite) unconfirmedSenderRPC(c *C, senderAddr string, failing ...string) *httptest.Server {
	_, addr, script := s.vaultScript(c)
	failed := map[string]bool{}
	for _, txid := range failing {
		failed[txid] = true
	}
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		var r struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params []any           `json:"params"`
		}
		c.Assert(json.NewDecoder(req.Body).Decode(&r), IsNil)
		var result, rpcErr any
		switch r.Method {
		case "listunspent":
			result = []map[string]any{
				{"txid": fakeTxID(3), "vout": 0, "address": addr.String(), "scriptPubKey": script, "amount": 1, "confirmations": 6, "spendable": true},
				{"txid": fakeTxID(1), "vout": 1, "address": addr.String(), "scriptPubKey": script, "amount": 2, "confirmations": 0, "spendable": true},
			}
		case "getrawtransaction":
			txid, _ := r.Params[0].(string)
			switch {
			case failed[txid]:
				rpcErr = map[string]any{"code": -1, "message": "lookup unavailable"}
			case txid == fakeTxID(1):
				result = map[string]any{"txid": txid, "vin": []map[string]any{{"txid": fakeTxID(2), "vout": 0}}, "vout": []map[string]any{}}
			case txid == fakeTxID(2):
				result = map[string]any{"txid": txid, "vin": []map[string]any{}, "vout": []map[string]any{
					{"value": 3, "n": 0, "scriptPubKey": map[string]any{"hex": script, "addresses": []string{senderAddr}}},
				}}
			default:
				rpcErr = map[string]any{"code": -5, "message": "No such mempool or blockchain transaction"}
			}
		default:
			rpcErr = map[string]any{"code": -32601, "message": "Method not found"}
		}
		c.Assert(json.NewEncoder(rw).Encode(map[string]any{"id": r.ID, "result": result, "error": rpcErr}), IsNil)
	}))
	client, err := rpc.NewClient(server.URL, bob, password, 0, 0, common.DOGEChain, zerolog.Nop())
	c.Assert(err, IsNil)
	s.client.rpc = client
	return server
}

// useAsgardAddresses makes addrs the client's cached asgard addresses.
func (s *DogecoinSignerSuite) useAsgardAddresses(addrs ...common.Address) {
	s.client.asgardCache.Store(&sharedutxo.AsgardCache{Addresses: addrs, FetchedAt: time.Now()})
}

func (s *DogecoinSignerSuite) checkDOGEBalance(c *C, units uint64) {
	vault, _, _ := s.vaultScript(c)
	acct, err := s.client.GetAccount(vault, nil)
	c.Assert(err, IsNil)
	c.Check(acct.Coins.GetCoin(common.DOGEAsset).Amount.Equal(cosmos.NewUint(units*common.One)), Equals, true, Commentf("%s", acct.Coins))
}

func (s *DogecoinSignerSuite) TestGetAccountCountsUnconfirmedOutputFromAsgard(c *C) {
	_, addr, _ := s.vaultScript(c)
	defer s.unconfirmedSenderRPC(c, addr.String()).Close()
	s.useAsgardAddresses(addr)

	s.checkDOGEBalance(c, 3)
}

func (s *DogecoinSignerSuite) TestGetAccountSkipsUnconfirmedOutputFromElsewhere(c *C) {
	_, addr, _ := s.vaultScript(c)
	defer s.unconfirmedSenderRPC(c, "nonAsgardSender").Close()
	s.useAsgardAddresses(addr)

	s.checkDOGEBalance(c, 1)
}

// A sender that can't be looked up fails the read: leaving the output out
// would report the vault short of what it holds.
func (s *DogecoinSignerSuite) TestGetAccountFailsWhenAnUnconfirmedSenderCantBeLookedUp(c *C) {
	vault, addr, script := s.vaultScript(c)
	for _, failing := range []string{fakeTxID(1), fakeTxID(2)} {
		server := s.unconfirmedSenderRPC(c, addr.String(), failing)
		s.useAsgardAddresses(addr)
		_, err := s.client.GetAccount(vault, nil)
		c.Check(err, ErrorMatches, ".*lookup unavailable.*", Commentf("lookup of %s fails", failing))
		server.Close()
	}

	// A truncated parent transaction missing the referenced Vout must also fail the read
	// rather than being treated as a non-Asgard sender and understating the vault balance.
	truncServer := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		var r struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params []any           `json:"params"`
		}
		c.Assert(json.NewDecoder(req.Body).Decode(&r), IsNil)
		var result, rpcErr any
		switch r.Method {
		case "listunspent":
			result = []map[string]any{
				{"txid": fakeTxID(3), "vout": 0, "address": addr.String(), "scriptPubKey": script, "amount": 1, "confirmations": 6, "spendable": true},
				{"txid": fakeTxID(1), "vout": 1, "address": addr.String(), "scriptPubKey": script, "amount": 2, "confirmations": 0, "spendable": true},
			}
		case "getrawtransaction":
			txid, _ := r.Params[0].(string)
			switch txid {
			case fakeTxID(1):
				result = map[string]any{"txid": txid, "vin": []map[string]any{{"txid": fakeTxID(2), "vout": 0}}, "vout": []map[string]any{}}
			case fakeTxID(2):
				// Empty Vout array: referenced vin[0].Vout=0 is out of range.
				result = map[string]any{"txid": txid, "vin": []map[string]any{}, "vout": []map[string]any{}}
			default:
				rpcErr = map[string]any{"code": -5, "message": "No such mempool or blockchain transaction"}
			}
		default:
			rpcErr = map[string]any{"code": -32601, "message": "Method not found"}
		}
		c.Assert(json.NewEncoder(rw).Encode(map[string]any{"id": r.ID, "result": result, "error": rpcErr}), IsNil)
	}))
	defer truncServer.Close()
	truncRPC, err := rpc.NewClient(truncServer.URL, bob, password, 0, 0, common.DOGEChain, zerolog.Nop())
	c.Assert(err, IsNil)
	s.client.rpc = truncRPC
	s.useAsgardAddresses(addr)
	_, err = s.client.GetAccount(vault, nil)
	c.Check(err, ErrorMatches, ".*vin vout index out of range.*")
}

func (s *DogecoinSignerSuite) TestGetAccountFailsWithoutAsgardAddresses(c *C) {
	vault, addr, _ := s.vaultScript(c)
	defer s.unconfirmedSenderRPC(c, addr.String()).Close()
	// Nothing cached, and this suite's THORChain endpoint has no vaults.
	s.client.asgardCache.Store(nil)

	_, err := s.client.GetAccount(vault, nil)
	c.Check(err, ErrorMatches, ".*asgard addresses.*")
}
