package wallet

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestAppLifetimeAndPaymentPIN(t *testing.T) {
	dir := t.TempDir()
	p := NewService(dir, nil, nil)
	defer p.Close()
	cmd := func(q Command) View {
		t.Helper()
		v, e := p.Execute(t.Context(), q)
		if e != nil {
			t.Fatal(q.Action, e)
		}
		return v.(View)
	}
	q := Command{Action: "import", Name: "A", Words: publicWords, Password: testPassword}
	v := cmd(q)
	id := v.Open.ID
	addr := v.Addresses
	if v.PINSet {
		t.Fatal("old wallet unexpectedly has PIN")
	}
	if _, e := p.active.vault.paymentSeed(testPIN); e == nil {
		t.Fatal("signing without setup")
	}
	bad := Command{Action: "set-pin", PIN: testPIN, Password: "wrong"}
	if _, e := p.Execute(t.Context(), bad); e == nil {
		t.Fatal("reset without password")
	}
	v = cmd(Command{Action: "set-pin", PIN: testPIN, Password: testPassword})
	if !v.PINSet {
		t.Fatal("setup failed")
	}
	revision := v.PaymentRevision
	if _, e := p.Execute(t.Context(), Command{Action: "backup", Password: testPIN}); e == nil {
		t.Fatal("PIN revealed mnemonic")
	}
	seed, e := p.active.vault.paymentSeed(testPIN)
	if e != nil {
		t.Fatal(e)
	}
	clear(seed)
	q.Words = "legal winner thank year wave sausage worth useful legal winner thank yellow"
	q.Name = "B"
	second := cmd(q)
	if second.Open.ID == id || len(second.Unlocked) != 2 || second.PINSet {
		t.Fatal("independent wallet unlock or PIN lost")
	}
	v = cmd(Command{Action: "select-wallet", ID: id})
	if revision == "" || v.PaymentRevision == revision {
		t.Fatal("switching wallets and back retained the previous payment revision")
	}
	if v.Addresses != addr || !v.PINSet {
		t.Fatal("wallet was not resumed")
	}
	for i := 0; i < pinLimit; i++ {
		if _, e := p.active.vault.paymentSeed("000000"); e == nil {
			t.Fatal("wrong PIN accepted")
		}
	}
	if _, e := p.active.vault.paymentSeed(testPIN); e == nil {
		t.Fatal("PIN limit bypassed")
	}
	cmd(Command{Action: "add-account"})
	v = cmd(Command{Action: "view"})
	if v.Number != 2 {
		t.Fatal("PIN failures blocked read-only operations")
	}
	cmd(Command{Action: "lock"})
	if _, e := p.Execute(t.Context(), Command{Action: "select-wallet", ID: second.Open.ID}); e == nil {
		t.Fatal("explicit lock retained other wallet")
	}
	p.Close()
	fresh := NewService(dir, nil, nil)
	defer fresh.Close()
	x, _ := fresh.Execute(t.Context(), Command{Action: "view"})
	if x.(View).Open.ID != "" {
		t.Fatal("new process unlocked")
	}
	_, e = fresh.Execute(t.Context(), Command{Action: "unlock", ID: id, Password: testPassword})
	if e != nil {
		t.Fatal(e)
	}
	if _, e = fresh.active.vault.paymentSeed(testPIN); e == nil {
		t.Fatal("lockout did not survive reopen")
	}
	_, e = fresh.Execute(t.Context(), Command{Action: "set-pin", Password: testPassword, PIN: "621078"})
	if e != nil {
		t.Fatal(e)
	}
	seed, e = fresh.active.vault.paymentSeed("621078")
	if e != nil {
		t.Fatal(e)
	}
	clear(seed)
	raw, e := os.ReadFile(filepath.Join(dir, id+".wallet"))
	if e != nil || bytes.Contains(raw, []byte("abandon")) || bytes.Contains(raw, []byte("621078")) {
		t.Fatal("plaintext in wallet file")
	}
}
