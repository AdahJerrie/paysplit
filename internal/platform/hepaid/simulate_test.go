package hepaid_test

import (
	"strings"
	"testing"

	"paysplit/internal/platform/hepaid"
	"paysplit/internal/webhook"
)

func TestSimulatedDepositIsSignedAndParsesAsAPayIn(t *testing.T) {
	d := hepaid.SimulatedDeposit{Account: "user-1", Amount: 60_000_000, Fee: 100_000, At: epoch}
	body, sig, err := d.Build(whSecret)
	if err != nil {
		t.Fatal(err)
	}
	p := newParser(t, nil)
	if err := p.Verify(body, sig); err != nil {
		t.Fatal(err)
	}
	ev, err := p.Parse(body)
	if err != nil || ev.Kind != webhook.KindPayIn || ev.Amount != 60_000_000 || ev.Fee != 100_000 || ev.AccountRef != "user-1" ||
		!strings.HasPrefix(ev.EventID, hepaid.SimulatedPrefix) || !strings.HasPrefix(ev.TransactionRef, "SIM-") {
		t.Fatalf("%+v %v", ev, err)
	}
	// Signed with another secret, it is not accepted.
	_, other, _ := d.Build("whsec_somethingelse1234")
	if err := p.Verify(body, other); err == nil {
		t.Fatal("verified with the wrong secret")
	}
}

func TestSimulatedDepositRefusesNonsense(t *testing.T) {
	for name, d := range map[string]hepaid.SimulatedDeposit{
		"no account":   {Amount: 100, At: epoch},
		"zero amount":  {Account: "u", At: epoch},
		"negative fee": {Account: "u", Amount: 100, Fee: -1, At: epoch},
		"fee = amount": {Account: "u", Amount: 100, Fee: 100, At: epoch},
	} {
		if _, _, err := d.Build(whSecret); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestSimulatedDepositIsRefusedByALiveServer(t *testing.T) {
	body, _, _ := hepaid.SimulatedDeposit{Account: "u", Amount: 100, At: epoch}.Build(whSecret)
	// The simulator always writes mode Test, so a live server ignores it twice over.
	live := newParser(t, func(c *hepaid.ParserConfig) { c.Mode = hepaid.ModeLive })
	ev, err := live.Parse(body)
	if err != nil || ev.Kind != webhook.KindIgnored {
		t.Fatalf("%+v %v", ev, err)
	}
}
