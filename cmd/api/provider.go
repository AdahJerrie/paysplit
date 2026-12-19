package main

import (
	"paysplit/internal/config"
	"paysplit/internal/payment"
	"paysplit/internal/platform/hepaid"
	"paysplit/internal/salaryacct"
	"paysplit/internal/webhook"
)

// rail is everything the payment provider supplies. main.go is the only place
// that knows which provider is behind it, and this file is the only place that
// builds one.
type rail struct {
	Name     string
	Payments payment.Provider
	Names    payment.AccountResolver
	Salary   salaryacct.Provider
	Parser   webhook.Parser
	// WebhookSignatureHeader is the request header the parser reads.
	WebhookSignatureHeader string
	// Mode is "test" or "live", for the start-up log line.
	Mode string
}

func buildRail(cfg config.Config) (rail, error) {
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
