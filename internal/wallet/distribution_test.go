package wallet

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestDistributionMatchingConsumesEachTransferExactlyOnce(t *testing.T) {
	n := Network{ID: "bsc", ChainID: 56}
	from := common.Address{1}
	to := common.Address{2}
	spender := common.Address{3}
	const unit = "0.000000000000000001"
	item := BatchItem{To: to.Hex(), Amount: unit}
	dist := &Distribution{Kind: distributionTransfer, Contract: spender.Hex(), Rows: []BatchItem{item, item}}
	entry := Entry{Distribution: dist, Network: n.ID, Activity: Activity{Asset: bscUSDT.key(), From: from.Hex(), To: spender.Hex(), Amount: "0.000000000000000002"}}
	transfer := chainLog{Address: bscUSDT.Contract, Data: common.BigToHash(big.NewInt(1)).Hex(), Topics: []string{"0x" + transferTopic, common.BytesToHash(from.Bytes()).Hex(), common.BytesToHash(to.Bytes()).Hex()}}
	approval := chainLog{Address: bscUSDT.Contract, Data: common.BigToHash(big.NewInt(2)).Hex(), Topics: []string{"0x" + approvalTopic, common.BytesToHash(from.Bytes()).Hex(), common.BytesToHash(spender.Bytes()).Hex()}}
	if got := n.distributionPaid(entry, []chainLog{transfer, approval, transfer}); got != "confirmed" {
		t.Fatalf("duplicate recipients: %s", got)
	}
	wrong := transfer
	wrong.Data = approval.Data
	for _, logs := range [][]chainLog{{transfer}, {transfer, transfer, transfer}, {wrong, transfer}, {approval}} {
		if state := n.distributionPaid(entry, logs); state != "unverified" {
			t.Errorf("unexpected receipt %s", state)
		}
	}
	dist.Kind = distributionApprove
	if n.distributionPaid(entry, []chainLog{approval}) != "confirmed" || n.distributionPaid(entry, []chainLog{transfer}) != "unverified" {
		t.Fatal("approval event validation")
	}
	dist.Kind = distributionRevoke
	dist.Rows = nil
	entry.Amount = "0"
	if n.distributionPaid(entry, []chainLog{approval}) != "unverified" {
		t.Fatal("non-zero approval accepted as revocation")
	}
	approval.Data = common.Hash{}.Hex()
	if n.distributionPaid(entry, []chainLog{approval}) != "confirmed" {
		t.Fatal("zero approval not recognized")
	}
}

func TestDistributionRejectsDuplicatedOrForeignLogIDs(t *testing.T) {
	from, to, spender := common.Address{1}, common.Address{2}, common.Address{3}
	item := BatchItem{To: to.Hex(), Amount: "0.000000000000000001"}
	entry := Entry{
		Network:      "bsc",
		Distribution: &Distribution{Kind: distributionTransfer, Contract: spender.Hex(), Rows: []BatchItem{item, item}},
		Activity:     Activity{Hash: common.Hash{4}.Hex(), From: from.Hex(), To: spender.Hex(), Asset: bscUSDT.key(), Amount: "0.000000000000000002"},
	}
	event := func(index, hash string) map[string]any {
		return map[string]any{
			"logIndex": index, "transactionHash": hash, "address": bscUSDT.Contract,
			"data":   common.BigToHash(big.NewInt(1)).Hex(),
			"topics": []string{"0x" + transferTopic, common.BytesToHash(from.Bytes()).Hex(), common.BytesToHash(to.Bytes()).Hex()},
		}
	}
	for _, test := range []struct {
		second map[string]any
		want   string
	}{
		{event("0x1", entry.Hash), "confirmed"},
		{event("0x0", entry.Hash), "unverified"},
		{event("0x1", common.Hash{5}.Hex()), "unverified"},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var request struct{ Method string }
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
				return
			}
			if request.Method == "eth_getBlockByNumber" {
				emit(w, map[string]any{"result": map[string]any{"number": "0x2"}})
				return
			}
			emit(w, map[string]any{"result": map[string]any{
				"transactionHash": entry.Hash, "blockNumber": "0x1", "status": "0x1",
				"logs": []any{event("0x0", entry.Hash), test.second},
			}})
		}))
		client := node{Network{ID: "bsc", ChainID: 56, rpc: srv.URL}, srv.Client()}
		state, err := client.evmReceipt(t.Context(), entry)
		srv.Close()
		if err != nil || state != test.want {
			t.Fatalf("receipt state %q, want %q, error %v", state, test.want, err)
		}
	}
}

// Only used in an isolated local chain. Slot 2 deliberately rejects a recipient
// after a successful gas estimate to exercise whole-group rollback and recovery.
const distributionTestToken = `
// SPDX-License-Identifier: MIT
pragma solidity 0.8.30;
contract Token {
    mapping(address => uint256) public balanceOf;
    mapping(address => mapping(address => uint256)) public allowance;
    address private rejected;
    event Approval(address indexed owner, address indexed spender, uint256 value);
    event Transfer(address indexed owner, address indexed recipient, uint256 value);
    function approve(address spender, uint256 value) external returns (bool) {
        allowance[msg.sender][spender] = value;
        emit Approval(msg.sender, spender, value);
        return true;
    }
    function transferFrom(address from, address to, uint256 value) external returns (bool) {
        if (to == rejected) return false;
        allowance[from][msg.sender] -= value;
        balanceOf[from] -= value;
        balanceOf[to] += value;
        emit Transfer(from, to, value);
        emit Approval(from, msg.sender, allowance[from][msg.sender]);
        return true;
    }
}`

func compileDistributionContracts(t *testing.T, solc string) (string, string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), solc, "--optimize", "--optimize-runs", "200", "--evm-version", "paris", "--metadata-hash", "none", "--combined-json", "bin,bin-runtime", "contracts/ShanshuiDistribution.sol", "-")
	cmd.Stdin = strings.NewReader(distributionTestToken)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Contracts map[string]struct {
			Creation string `json:"bin"`
			Runtime  string `json:"bin-runtime"`
		}
	}
	if err = json.Unmarshal(out, &result); err != nil {
		t.Fatal(err)
	}
	runtime := "0x" + result.Contracts["contracts/ShanshuiDistribution.sol:ShanshuiDistribution"].Runtime
	token := "0x" + result.Contracts["<stdin>:Token"].Runtime
	if len(token) < 10 || fmt.Sprintf("%x", sha256.Sum256(common.FromHex(runtime))) != distributionRuntimeSHA256 {
		t.Fatal("compiled runtime differs from pinned distributor or missing token fixture")
	}
	return result.Contracts["contracts/ShanshuiDistribution.sol:ShanshuiDistribution"].Creation, token
}

func TestAnvilBSCDistribution(t *testing.T) {
	anvil, solc := os.Getenv("SHANSHUI_TEST_ANVIL"), os.Getenv("SHANSHUI_TEST_SOLC")
	if anvil == "" || solc == "" {
		t.Skip("requires Anvil and solc 0.8.30")
	}
	creation, token := compileDistributionContracts(t, solc)
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	endpoint := ln.Addr().String()
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	ctx := t.Context()
	cmd := exec.CommandContext(ctx, anvil, "--host", "127.0.0.1", "--port", fmt.Sprint(port), "--chain-id", "56", "--silent")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()
	n := Network{ID: "bsc", Native: "BNB", ChainID: 56, Assets: []Asset{nativeAsset("BNB", 18), bscUSDT}, rpc: "http://" + endpoint}
	c := node{n, &http.Client{Timeout: 3 * time.Second}}
	deadline := time.Now().Add(15 * time.Second)
	for err = c.verify(ctx); err != nil; err = c.verify(ctx) {
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	rpc := func(method string, params ...any) {
		t.Helper()
		if err := c.rpcCall(ctx, method, params, new(any)); err != nil {
			t.Fatal(err)
		}
	}
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	defer wipeKey(key)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	from := sender.Hex()
	spender := crypto.CreateAddress(sender, 0).Hex()
	alice, bob := common.Address{5}.Hex(), common.Address{6}.Hex()
	rows := []BatchItem{{To: alice, Amount: "1"}, {To: alice, Amount: "1"}, {To: bob, Amount: "3"}}
	rpc("anvil_setCode", bscUSDT.Contract, token)
	rpc("anvil_setBalance", from, "0x3635c9adc5dea00000")
	slot := crypto.Keccak256Hash(common.LeftPadBytes(sender.Bytes(), 32), make([]byte, 32))
	rpc("anvil_setStorageAt", bscUSDT.Contract, slot.Hex(), common.HexToHash("0x3635c9adc5dea00000").Hex())
	quote := func(items []BatchItem, revoke bool) (*draft, *Distribution, error) {
		t.Helper()
		if err := c.verify(ctx); err != nil {
			t.Fatal(err)
		}
		limit, err := c.distributionGasLimit(ctx)
		if err != nil || distributionGroupSize(limit) != maxDistributionRows {
			t.Fatal("unexpected group capacity", limit, err)
		}
		return c.distributionDraft(ctx, from, spender, items, revoke, limit)
	}
	if _, _, err := quote(rows, false); err == nil {
		t.Fatal("accepted unverified runtime")
	}
	creationTx := types.NewContractCreation(0, new(big.Int), 500_000, big.NewInt(5_000_000_000), common.FromHex(creation))
	deployment, err := types.SignTx(creationTx, types.LatestSignerForChainID(big.NewInt(n.ChainID)), key)
	if err != nil {
		t.Fatal(err)
	}
	wire, err := deployment.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.broadcast(ctx, wire, deployment.Hash().Hex()); err != nil {
		t.Fatal(err)
	}
	// Anvil may acknowledge a broadcast while the deployment is still in its
	// transaction pool. Wait for the exact creation receipt before inspecting code.
	var deployed *struct {
		TransactionHash, ContractAddress, Status string
	}
	deadline = time.Now().Add(5 * time.Second)
	for deployed == nil {
		if err = c.rpcCall(ctx, "eth_getTransactionReceipt", []any{deployment.Hash().Hex()}, &deployed); err != nil {
			t.Fatal(err)
		}
		if deployed == nil {
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for distributor deployment")
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	if deployed.Status != "0x1" || !strings.EqualFold(deployed.ContractAddress, spender) || !strings.EqualFold(deployed.TransactionHash, deployment.Hash().Hex()) {
		t.Fatal("unexpected distributor deployment receipt")
	}
	if err := c.verifyDistributor(ctx, spender); err != nil {
		t.Fatal(err)
	}
	send := func(kind, expected string, reject bool) {
		t.Helper()
		d, dist, err := quote(rows, kind == distributionRevoke)
		if err != nil {
			t.Fatal(err)
		}
		if dist.Kind != kind {
			t.Fatalf("expected %s, got %s", kind, dist.Kind)
		}
		if kind == distributionTransfer {
			dist.Rows[0].To = bob
			if _, _, err := c.signDistribution(d, dist, key); err == nil {
				t.Fatal("signed modified recipient")
			}
			dist.Rows[0].To = alice
		}
		raw, hash, err := c.signDistribution(d, dist, key)
		if err != nil {
			t.Fatal(err)
		}
		if reject {
			rpc("anvil_setStorageAt", bscUSDT.Contract, common.BigToHash(big.NewInt(2)).Hex(), common.HexToHash(bob).Hex())
		}
		if err = c.broadcast(ctx, raw, hash); err != nil {
			t.Fatal(err)
		}
		rpc("anvil_mine", "0x50")
		p := Entry{Network: n.ID, Distribution: dist, Nonce: d.nonce, Activity: Activity{Hash: hash, From: from, To: spender, Amount: d.Amount, Asset: d.Asset}}
		state, err := c.evmReceipt(ctx, p)
		if err != nil || state != expected {
			t.Fatalf("%s receipt: %s %v", kind, state, err)
		}
		var receipt struct{ GasUsed string }
		if err = c.rpcCall(ctx, "eth_getTransactionReceipt", []any{hash}, &receipt); err != nil {
			t.Fatal(err)
		}
		used, err := hexutil.DecodeUint64(receipt.GasUsed)
		if err != nil || used == 0 {
			t.Fatal(err)
		}
		t.Logf("local BSC fixture %s %s, gas used %d", kind, state, used)
	}
	verifyBalance := func(to, amount string) {
		t.Helper()
		balance, err := c.evmBalance(ctx, to, bscUSDT)
		if err != nil || display(balance, 18) != amount {
			t.Fatal("wrong recipient balance", err)
		}
	}
	verifyAllowance := func(amount string) {
		t.Helper()
		allowance, err := c.distributionAllowance(ctx, from, spender)
		if err != nil || display(allowance, 18) != amount {
			t.Fatal("unexpected allowance", err)
		}
	}
	send(distributionApprove, "confirmed", false)
	verifyAllowance("5")
	if _, _, err := quote(rows[:1], false); err == nil {
		t.Fatal("accepted excess allowance")
	}
	send(distributionTransfer, "confirmed", false)
	verifyAllowance("0")
	verifyBalance(alice, "2")
	verifyBalance(bob, "3")
	send(distributionApprove, "confirmed", false)
	send(distributionTransfer, "failed", true)
	verifyBalance(alice, "2")
	verifyBalance(bob, "3")
	verifyAllowance("5")
	send(distributionRevoke, "confirmed", false)
	verifyAllowance("0")

	// Exercise the normal task entry points through a test-only SOCKS route.
	rpc("anvil_setStorageAt", bscUSDT.Contract, common.BigToHash(big.NewInt(2)).Hex(), common.Hash{}.Hex())
	m, stop := testRoute(t, func(addr string) (net.Conn, error) {
		if addr != "rpc.wallet.invalid:80" {
			return nil, fmt.Errorf("unexpected route")
		}
		return net.DialTimeout("tcp", endpoint, time.Second)
	})
	defer stop()
	n.rpc = "http://rpc.wallet.invalid"
	s := NewSession(t.TempDir(), bridge(m))
	defer s.Close()
	s.catalog = []Network{n}
	populate(t, s)
	owner := s.vault.addresses.EVM
	slot = crypto.Keccak256Hash(common.LeftPadBytes(common.HexToAddress(owner).Bytes(), 32), make([]byte, 32))
	rpc("anvil_setBalance", owner, "0x3635c9adc5dea00000")
	rpc("anvil_setStorageAt", bscUSDT.Contract, slot.Hex(), common.HexToHash("0x3635c9adc5dea00000").Hex())
	query := Command{Action: "batch-create", ID: s.vault.account.ID, Network: n.ID, Number: 1, Name: "本地分发验证", Batch: &BatchInput{Mode: "contract", Contract: spender, FeeLimit: "1", Rows: rows}}
	task := run(t, s, query).(BatchTask)
	// One quote uses one verified chain and one block gas limit throughout.
	client := s.client.Transport
	checks := map[string]int{}
	s.client.Transport = testAPITransport(func(req *http.Request) (*http.Response, error) {
		checks[batchRPCMethod(t, req)]++
		return client.RoundTrip(req)
	})
	query.Action, query.TaskID = "batch-estimate", task.ID
	run(t, s, query)
	s.client.Transport = client
	want := map[string]int{
		"eth_chainId": 1, "eth_getBlockByNumber": 1, "eth_getCode": 1, "eth_call": 2,
		"eth_getTransactionCount": 1, "eth_estimateGas": 1, "eth_gasPrice": 1, "eth_getBalance": 1,
	}
	if !maps.Equal(checks, want) {
		t.Fatal("incorrect verification or repeated distribution checks", checks)
	}
	query = Command{Action: "batch-start", ID: query.ID, Network: n.ID, Number: 1, PIN: testPIN, TaskID: task.ID, Revision: task.Revision}
	run(t, s, query)
	query.Action, query.PIN = "batch-list", ""
	deadline = time.Now().Add(30 * time.Second)
	for {
		task = run(t, s, query).([]BatchTask)[0]
		if task.State == "completed" {
			break
		}
		if time.Now().After(deadline) || task.State != "running" {
			t.Fatalf("unexpected distribution task state %s %s", task.State, task.Message)
		}
		rpc("anvil_mine", "0x50")
		time.Sleep(300 * time.Millisecond)
	}
	for _, row := range task.Rows {
		if row.State != "confirmed" || row.ApprovalHash == "" || row.Hash == "" || row.Hash != task.Rows[0].Hash || row.ApprovalHash != task.Rows[0].ApprovalHash {
			t.Fatal("incomplete transfer grouping")
		}
	}
	verifyBalance(alice, "4")
	verifyBalance(bob, "6")
}
