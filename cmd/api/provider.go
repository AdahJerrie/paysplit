package main

import (
	"fmt"

	"paysplit/internal/config"
	"paysplit/internal/httpapi"
	"paysplit/internal/payment"
	"paysplit/internal/platform/hepaid"
	"paysplit/internal/platform/monnify"
	"paysplit/internal/salaryacct"
	"paysplit/internal/webhook"
)

// rail is everything one payment provider supplies. main.go is the only place
// that knows which provider is behind it, and this file is the only place that
// builds one.
type rail struct {
	Name     string
	Payments payment.Provider
	Names    payment.AccountResolver
	// Salary reserves the salary accounts. Nil turns the salary endpoints off.
	Salary salaryacct.Provider
	Parser webhook.Parser
	// WebhookSignatureHeader is the request header the parser reads.
	WebhookSignatureHeader string
	// Mode is "test" or "live", for the start-up log line.
	Mode string
	// SalaryOffReason says why Salary is nil.
	SalaryOffReason string
}

func buildRail(cfg config.Config) (rail, error) {
	switch cfg.PaymentProvider {
	case "hepaid":
		return buildHepaid(cfg)
	case "monnify", "":
		return buildMonnify(cfg)
	}
	return rail{}, fmt.Errorf("unknown payment provider")
}

func buildMonnify(cfg config.Config) (rail, error) {
	// Async on: Monnify answers "pending" at once and the webhook settles the line.
	c, err := monnify.NewClient(monnify.Config{
		BaseURL: cfg.MonnifyBaseURL, APIKey: cfg.MonnifyAPIKey, SecretKey: cfg.MonnifySecretKey,
		SourceAccountNumber: cfg.MonnifySourceAccount, ContractCode: cfg.MonnifyContractCode, Async: true,
	})
	if err != nil {
		return rail{}, err
	}
	parser, err := monnify.NewParser(cfg.MonnifySecretKey)
	if err != nil {
		return rail{}, err
	}
	r := rail{
		Name: "monnify", Payments: c, Names: c, Parser: parser, WebhookSignatureHeader: httpapi.SignatureHeader, Mode: "live",
	}
	if cfg.TestRail() {
		r.Mode = "test"
	}
	if cfg.MonnifyContractCode != "" {
		r.Salary = c
	} else {
		r.SalaryOffReason = "MONNIFY_CONTRACT_CODE is not set: salary account endpoints are off"
	}
	return r, nil
}

func buildHepaid(cfg config.Config) (rail, error) {
	c, err := hepaid.NewClient(hepaid.Config{BaseURL: cfg.HepaidBaseURL, SecretKey: cfg.HepaidSecretKey})
	if err != nil {
		return rail{}, err
	}
	parser, err := hepaid.NewParser(hepaid.ParserConfig{
		Secret: cfg.HepaidWebhookSecret, PreviousSecret: cfg.HepaidWebhookSecretPrevious,
		Mode: c.Mode(), Tolerance: cfg.HepaidWebhookTolerance,
	})
	if err != nil {
		return rail{}, err
	}
	mode := "live"
	if c.Mode() == hepaid.ModeTest {
		mode = "test"
	}
	return rail{
		Name: hepaid.Provider, Payments: c, Names: c, Salary: c, Parser: parser,
		WebhookSignatureHeader: hepaid.SignatureHeader, Mode: mode,
	}, nil
}
