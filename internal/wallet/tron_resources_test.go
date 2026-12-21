package wallet

import (
	"errors"
	"math"
	"net/http"
	"testing"
)

func TestBatchEnergyStake(t *testing.T) {
	for _, tc := range []struct {
		name             string
		legacy, v2, want int64
		err              error
	}{
		{"no delegation", 0, 0, 0, nil},
		{"both versions", 80_000_000, 10_000_000, 90_000_000, nil},
		{"invalid legacy", -1, 2, 0, errInvalidDelegation},
		{"invalid stake", 5, -2, 0, errInvalidDelegation},
		{"overflow", 1, math.MaxInt64, 0, errInvalidDelegation},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := node{networks[2], &http.Client{Transport: testAPITransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/wallet/getaccount" {
					t.Fatal(req.URL.Path)
				}
				return apiReply(map[string]any{"address": "payer", "account_resource": map[string]int64{
					"acquired_delegated_frozen_balance_for_energy":   tc.legacy,
					"acquired_delegated_frozenV2_balance_for_energy": tc.v2,
				}}, http.StatusOK), nil
			})}}
			if stake, err := c.batchEnergyStake(t.Context(), "payer"); stake != tc.want || !errors.Is(err, tc.err) {
				t.Fatal("incorrect stake or error", stake, err)
			}
		})
	}
}

func TestTronResourcesQuotaData(t *testing.T) {
	for _, tc := range []struct {
		name string
		data map[string]int64
		want bool
	}{
		{"empty response", map[string]int64{}, false},
		{"network totals only", map[string]int64{"TotalEnergyLimit": 100_000_000_000, "TotalEnergyWeight": 10_000_000_000}, false},
		{"all limits zero", map[string]int64{"freeNetLimit": 0, "NetLimit": 0, "EnergyLimit": 0}, false},
		{"free bandwidth only", map[string]int64{"freeNetLimit": 600}, true},
		{"explicit zero energy", map[string]int64{"EnergyLimit": 0, "freeNetLimit": 600, "freeNetUsed": 600}, true},
		{"staked bandwidth depleted", map[string]int64{"NetLimit": 20, "NetUsed": 25}, true},
		{"energy depleted", map[string]int64{"EnergyLimit": 65_000, "EnergyUsed": 65_000}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: testAPITransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/wallet/getaccountresource" {
					t.Fatalf("unexpected request: %s", req.URL.Path)
				}
				return apiReply(tc.data, http.StatusOK), nil
			})}
			c := node{Network{rpc: "https://node.invalid"}, client}
			res, err := c.tronResources(t.Context(), "account")
			if err != nil {
				t.Fatal(err)
			}
			if res.Energy != 0 || res.hasQuotaData() != tc.want {
				t.Fatalf("expected zero energy and quota evidence %v, got %+v", tc.want, res)
			}
		})
	}
}
