package main

import (
	"testing"
	"time"

	"paysplit/internal/config"
	"paysplit/internal/platform/hepaid"
)

func TestBuildHepaidRail(t *testing.T) {
	cfg := config.Config{
		PaymentProvider: "hepaid", HepaidBaseURL: "https://hepaid.example/v1", HepaidSecretKey: "hp_test_sk_abcdef123456",
		HepaidWebhookSecret: "whsec_0123456789abcdef", HepaidWebhookTolerance: time.Minute,
	}
	r, err := buildRail(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if r.Name != "hepaid" || r.Mode != "test" || r.Salary == nil || r.Payments == nil || r.Names == nil || r.Parser == nil {
		t.Fatalf("%+v", r)
	}
	if r.WebhookSignatureHeader != hepaid.SignatureHeader {
		t.Fatalf("header = %q", r.WebhookSignatureHeader)
	}
	// The parser must verify what the simulator and HePaid sign.
	body := []byte(`{"id":"e"}`)
	if err := r.Parser.Verify(body, hepaid.Sign(cfg.HepaidWebhookSecret, time.Now(), body)); err != nil {
		t.Fatalf("parser does not accept a correctly signed body: %v", err)
	}
	if err := r.Parser.Verify(body, hepaid.Sign("whsec_somethingelse1234", time.Now(), body)); err == nil {
		t.Fatal("parser accepted a wrong secret")
	}
}

func TestBuildHepaidRailRefusesBadKeys(t *testing.T) {
	good := config.Config{
		PaymentProvider: "hepaid", HepaidBaseURL: "https://hepaid.example/v1", HepaidSecretKey: "hp_test_sk_abcdef123456",
		HepaidWebhookSecret: "whsec_0123456789abcdef",
	}
	bad := good
	bad.HepaidSecretKey = "hp_test_pk_abcdef123456"
	if _, err := buildRail(bad); err == nil {
		t.Fatal("a public key was accepted")
	}
	bad = good
	bad.HepaidWebhookSecret = "nope"
	if _, err := buildRail(bad); err == nil {
		t.Fatal("a bad webhook secret was accepted")
	}
}

func TestBuildMonnifyRail(t *testing.T) {
	cfg := config.Config{
		PaymentProvider: "monnify", MonnifyBaseURL: "https://sandbox.monnify.com", MonnifyAPIKey: "MK_TEST_X",
		MonnifySecretKey: "sekret", MonnifySourceAccount: "1234567890",
	}
	r, err := buildRail(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if r.Name != "monnify" || r.Mode != "test" || r.Salary != nil || r.SalaryOffReason == "" {
		t.Fatalf("no contract code must turn salary accounts off: %+v", r)
	}
	cfg.MonnifyContractCode = "123"
	if r, err = buildRail(cfg); err != nil || r.Salary == nil {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := buildRail(config.Config{PaymentProvider: "carrier-pigeon"}); err == nil {
		t.Fatal("unknown provider accepted")
	}
}
