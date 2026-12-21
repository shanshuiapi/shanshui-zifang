package wallet

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/fbsobreira/gotron-sdk/pkg/address"
)

func TestRenewedBatchEnergy(t *testing.T) {
	account := func(b byte) string {
		return address.Address(append([]byte{0x41}, bytes.Repeat([]byte{b}, 20)...)).String()
	}
	payer, vendor, supplier := account(1), account(2), account(3)
	const stake = int64(6_500_000_000)
	row := BatchRow{State: "energy", RentalHash: strings.Repeat("a", 64), RentalAddress: vendor, RentalAmount: "2", RentalBase: stake, RentalPaidAt: nowMS()}
	task := BatchTask{Network: "tron", Mode: "rent", From: payer, Rows: []BatchRow{row}}
	transaction := func(hash, kind, result string, value map[string]any) any {
		contract := map[string]any{"type": kind, "parameter": map[string]any{"value": value}}
		return map[string]any{"txID": hash, "ret": []any{map[string]string{"contractRet": result}}, "raw_data": map[string]any{"contract": []any{contract}}}
	}
	rent := transaction(row.RentalHash, "TransferContract", "SUCCESS", map[string]any{"owner_address": payer, "to_address": vendor, "amount": 2_000_000})
	change := func(id string, balance int64, receiver, kind, resource, result string) any {
		return transaction(strings.Repeat(id, 64), kind, result, map[string]any{"owner_address": supplier, "receiver_address": receiver, "balance": balance, "resource": resource})
	}
	const grant, revoke = "DelegateResourceContract", "UnDelegateResourceContract"
	newGrant := change("b", stake, payer, grant, "ENERGY", "SUCCESS")
	removed := change("c", stake, payer, revoke, "ENERGY", "SUCCESS")
	nextRent := transaction(strings.Repeat("d", 64), "TransferContract", "SUCCESS", map[string]any{"owner_address": payer, "to_address": vendor, "amount": 2_000_000})
	token := transaction(strings.Repeat("e", 64), "TriggerSmartContract", "SUCCESS", map[string]any{"owner_address": payer})
	unrelated := transaction(strings.Repeat("f", 64), "TriggerSmartContract", "SUCCESS", map[string]any{"owner_address": vendor, "amount": json.RawMessage("123456789012345678901234567890"), "balance": map[string]any{"asset": []int{1, 2}}})
	for _, test := range []struct {
		name          string
		first, second []any
		fault         string
		want          bool
	}{
		{"same block replacement", []any{rent, removed, newGrant}, nil, "", true},
		{"newer block replacement", []any{rent, removed}, []any{newGrant}, "", true},
		{"old delegation", []any{newGrant, rent}, nil, "", false},
		{"withdrawn after delivery", []any{rent, newGrant}, []any{removed}, "withdrawn", false},
		{"same block delivery and withdrawal", []any{rent, newGrant, removed}, nil, "withdrawn", false},
		{"old grant withdrawn after rent", []any{newGrant, rent, removed}, nil, "", false},
		{"grant restored after withdrawal", []any{rent, newGrant, removed}, []any{change("1", stake, payer, grant, "ENERGY", "SUCCESS")}, "", true},
		{"failed withdrawal", []any{rent, newGrant}, []any{change("c", stake, payer, revoke, "ENERGY", "FAILED")}, "", false},
		{"withdrawal with missing receipt", []any{rent, newGrant, removed}, nil, "receipt", false},
		{"withdrawal on disconnected blocks", []any{rent, newGrant}, []any{removed}, "parent", false},
		{"partially withdrawn", []any{rent, newGrant}, []any{change("c", 1, payer, revoke, "ENERGY", "SUCCESS")}, "", false},
		{"duplicate delivery", []any{rent, newGrant, newGrant}, nil, "", false},
		{"spent delivery", []any{rent, newGrant}, []any{token}, "", false},
		{"different rental", []any{rent, nextRent}, []any{newGrant}, "", false},
		{"failed delegation", []any{rent, change("b", stake, payer, grant, "ENERGY", "FAILED")}, nil, "", false},
		{"wrong receiver", []any{rent, change("b", stake, vendor, grant, "ENERGY", "SUCCESS")}, nil, "", false},
		{"wrong resource", []any{rent, change("b", stake, payer, grant, "BANDWIDTH", "SUCCESS")}, nil, "", false},
		{"old energy cannot cover small grant", []any{rent, change("b", 1_000_000, payer, grant, "ENERGY", "SUCCESS")}, nil, "", false},
		{"missing rental", []any{newGrant}, nil, "", false},
		{"incomplete legacy receipt", []any{rent, newGrant}, nil, "incomplete", false},
		{"missing receipt", []any{rent, newGrant}, nil, "receipt", false},
		{"disconnected blocks", []any{rent}, []any{newGrant}, "parent", false},
		{"wrong hash", []any{rent, newGrant}, nil, "mismatch", false},
		{"failed rent", []any{rent, newGrant}, nil, "failed", false},
		{"expired receipt", []any{rent, newGrant}, nil, "expired", false},
		{"unrelated nested contract input", []any{rent, unrelated, newGrant}, nil, "", true},
		{"225 seconds resumed", []any{rent, removed}, []any{unrelated, newGrant}, "resume", true},
		{"225 seconds Tatum", []any{rent, removed}, []any{newGrant}, "resume-tatum", true},
		{"old lease awaiting new stake", []any{rent, removed}, nil, "resume-wait", false},
		{"old lease resource views lag", []any{rent, removed}, []any{newGrant}, "resume-lag", false},
		{"old lease wrong provider", []any{rent, removed}, []any{newGrant}, "resume-provider", false},
		{"old lease missing weights", []any{rent, removed}, []any{newGrant}, "resume-weight", false},
		{"used before resume", []any{rent, removed}, []any{newGrant}, "resume-spent", false},
		{"late withdrawal", []any{rent}, []any{newGrant}, "resume-revoke", false},
		{"index incomplete", []any{rent, removed}, []any{newGrant}, "resume-incomplete", false},
		{"index extra transaction", []any{rent, removed}, []any{newGrant}, "resume-extra", false},
		{"indexed grant missing", []any{rent, removed}, []any{newGrant}, "resume-missing", false},
		{"excessive account activity", []any{rent, removed}, []any{newGrant}, "resume-limit", false},
		{"wrong block height", []any{rent}, []any{newGrant}, "height", false},
		{"wrong block time", []any{rent}, []any{newGrant}, "timestamp", false},
		{"grant no longer active", []any{rent, newGrant}, nil, "inactive", false},
		{"old stake masks new withdrawal", []any{rent, newGrant}, nil, "new withdrawal", false},
		{"different provider", []any{rent, newGrant}, nil, "provider", false},
		{"resource depleted", []any{rent, newGrant}, nil, "spent", false},
		{"missing parameters", []any{rent, newGrant}, nil, "weight", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			current := row
			resumed := strings.HasPrefix(test.fault, "resume")
			timestamp := nowMS() - 60_000
			if resumed {
				timestamp = nowMS() - 225_000
				current.RentalPaidAt = timestamp
			}
			block := func(height int, txs []any) any {
				at := timestamp + int64(height-90)*3000
				if test.fault == "timestamp" {
					at++
				}
				parent := fmt.Sprintf("%016x%048x", height-1, 42)
				if test.fault == "parent" {
					parent = strings.Repeat("0", 64)
				}
				header := map[string]any{"number": height, "timestamp": at, "parentHash": parent}
				return map[string]any{"blockID": fmt.Sprintf("%016x%048x", height, 42), "block_header": map[string]any{"raw_data": header}, "transactions": txs}
			}
			count := 0
			transport := testAPITransport(func(r *http.Request) (*http.Response, error) {
				count++
				if r.Method == "GET" {
					if !resumed {
						t.Fatal("unexpected account lookup")
					}
					index := []map[string]any{{"txID": row.RentalHash, "blockNumber": 90}, {"txID": strings.Repeat("b", 64), "blockNumber": 91}}
					if test.fault != "resume-revoke" {
						index = append(index, map[string]any{"txID": strings.Repeat("c", 64), "blockNumber": 90})
					}
					query := r.URL.Query()
					if test.fault == "resume-tatum" {
						if !strings.HasSuffix(r.URL.Path, "/transaction/account/"+payer) || query.Get("onlyConfirmed") != "true" || query.Get("minTimestamp") != fmt.Sprint(timestamp) || query.Get("maxTimestamp") != fmt.Sprint(timestamp+225000) {
							t.Fatal("incorrect Tatum account query")
						}
						return apiReply(map[string]any{"transactions": index}, 200), nil
					}
					if r.URL.Path != "/v1/accounts/"+payer+"/transactions" || query.Get("only_confirmed") != "true" || query.Get("min_timestamp") != fmt.Sprint(timestamp) || query.Get("max_timestamp") != fmt.Sprint(timestamp+225000) {
						t.Fatal("incorrect account query")
					}
					meta := map[string]any{}
					switch test.fault {
					case "resume-wait":
						index = []map[string]any{index[0], index[2]}
					case "resume-incomplete":
						meta["fingerprint"] = "second-page"
					case "resume-extra":
						index = append(index, map[string]any{"txID": strings.Repeat("1", 64), "blockNumber": 91})
					case "resume-missing":
						index = index[1:]
					case "resume-limit":
						for i := 0; i < 12; i++ {
							index = append(index, map[string]any{"txID": fmt.Sprintf("%064x", i), "blockNumber": 92 + i})
						}
					case "resume-spent":
						index = append(index, map[string]any{"txID": strings.Repeat("e", 64), "blockNumber": 165})
					case "resume-revoke":
						index = append(index, map[string]any{"txID": strings.Repeat("c", 64), "blockNumber": 165})
					}
					return apiReply(map[string]any{"success": true, "data": index, "meta": meta}, 200), nil
				}
				var query map[string]any
				if err := json.NewDecoder(r.Body).Decode(&query); err != nil {
					t.Fatal(err)
				}
				switch r.URL.Path {
				case "/walletsolidity/gettransactioninfobyid":
					if query["value"] != row.RentalHash {
						t.Fatal("wrong rental hash")
					}
					info := map[string]any{"id": row.RentalHash, "blockNumber": 90, "blockTimeStamp": timestamp, "receipt": map[string]any{"net_usage": 267}}
					switch test.fault {
					case "incomplete":
						delete(info, "blockTimeStamp")
					case "receipt":
						delete(info, "receipt")
					case "failed":
						info["result"] = "FAILED"
					case "mismatch":
						info["id"] = strings.Repeat("e", 64)
					case "expired":
						info["blockTimeStamp"] = timestamp - 180_000
					}
					return apiReply(info, 200), nil
				case "/walletsolidity/getnowblock":
					if resumed {
						var last []any
						if test.fault == "resume-spent" {
							last = []any{token}
						}
						if test.fault == "resume-revoke" {
							last = []any{removed}
						}
						return apiReply(block(165, last), 200), nil
					}
					if test.second != nil {
						return apiReply(block(91, test.second), 200), nil
					}
					return apiReply(block(90, test.first), 200), nil
				case "/walletsolidity/getblockbynum":
					if resumed && query["num"] == float64(91) {
						return apiReply(block(91, test.second), 200), nil
					}
					if query["num"] != float64(90) || !resumed && test.second == nil {
						t.Fatal("unexpected historical block read")
					}
					if test.fault == "height" {
						return apiReply(block(89, test.first), 200), nil
					}
					return apiReply(block(90, test.first), 200), nil
				case "/walletsolidity/getdelegatedresourcev2", "/wallet/getdelegatedresourcev2":
					if query["fromAddress"] != supplier || query["toAddress"] != payer || query["visible"] != true {
						t.Fatal("wrong grant lookup")
					}
					frozen := stake
					if test.fault == "inactive" {
						frozen = 0
					}
					if test.fault == "new withdrawal" && strings.HasPrefix(r.URL.Path, "/walletsolidity/") {
						frozen *= 2
					}
					from := supplier
					if test.fault == "provider" || test.fault == "resume-provider" {
						from = vendor
					}
					return apiReply(map[string]any{"delegatedResource": []any{map[string]any{"from": from, "to": payer, "frozen_balance_for_energy": frozen}}}, 200), nil
				case "/wallet/getaccountresource":
					resources := map[string]int64{"EnergyLimit": 70_000, "EnergyUsed": 5_000, "TotalEnergyLimit": 100_000_000_000, "TotalEnergyWeight": 10_000_000_000}
					if test.fault == "weight" || test.fault == "resume-weight" {
						delete(resources, "TotalEnergyWeight")
					}
					if test.fault == "spent" || test.fault == "resume-lag" {
						resources["EnergyUsed"]++
					}
					return apiReply(resources, 200), nil
				default:
					t.Fatalf("unexpected RPC %s", r.URL.Path)
					return nil, nil
				}
			})
			n := networks[2]
			if test.fault == "resume-tatum" {
				n.useAPI(apiPresets(n)[2], "synthetic-test")
			}
			c := node{n, &http.Client{Transport: transport}}
			// A provider can grant and reclaim energy before the first successful
			// resource read. Old fixed-price tasks only stored terms on the task.
			legacy, paid := task, current
			legacy.RentalAddress, legacy.RentalAmount = current.RentalAddress, current.RentalAmount
			paid.RentalAddress, paid.RentalAmount, paid.RentalBase = "", "", 0
			legacy.Rows = []BatchRow{paid}
			r := &batchRun{node: c, expires: time.Now().Add(time.Minute)}
			got := r.checkWithdrawal(t.Context(), legacy, 0)
			withdrawn := test.fault == "withdrawn" || test.fault == "resume-revoke"
			if got != withdrawn {
				t.Fatalf("wrong withdrawal classification: want %t, got %v", withdrawn, got)
			}
			reads := count
			if r.checkWithdrawal(t.Context(), legacy, 0) || count != reads {
				t.Fatal("repeated confirmed block scans while waiting for energy")
			}
			if count > 5 {
				t.Fatalf("unexpected reads when checking withdrawal: %d", count)
			}
			count = 0
			ok, err := c.renewedBatchEnergy(t.Context(), task, current, 65_000)
			if resumed && count > 8 {
				t.Fatalf("made %d calls for sparse records", count)
			}
			if resumed && !test.want && test.fault != "resume-wait" && test.fault != "resume-lag" {
				if ok || err == nil || !strings.Contains(err.Error(), "请") {
					t.Fatalf("missing actionable recovery error: renewed=%v err=%v", ok, err)
				}
				return
			}
			if err != nil || ok != test.want {
				t.Fatalf("renewed = %v, error %v", ok, err)
			}
			if (test.fault == "incomplete" || test.fault == "receipt") && count != 1 {
				t.Fatalf("queried blocks for incomplete legacy receipt: %d calls", count)
			}
		})
	}
}
