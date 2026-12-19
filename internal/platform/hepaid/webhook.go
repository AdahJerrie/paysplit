package hepaid

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"paysplit/internal/money"
	"paysplit/internal/split"
	"paysplit/internal/webhook"
)

// DefaultTolerance is how far a webhook's timestamp may be from our clock.
// HePaid does not enforce a window itself and suggests five minutes; each
// retry is signed again with a new timestamp, so a late retry still passes.
const DefaultTolerance = 5 * time.Minute

// SimulatedPrefix starts the id of every event made by the deposit simulator.
const SimulatedPrefix = "sim_"

// ParserConfig configures webhook verification.
type ParserConfig struct {
	// Secret is the endpoint's signing secret, whsec_…, used exactly as shown.
	Secret string
	// PreviousSecret is accepted too while a secret is being rotated.
	PreviousSecret string
	// Mode is ModeTest or ModeLive (from the API key). Events for the other
	// mode are recorded and ignored.
	Mode string
	// Tolerance defaults to DefaultTolerance. Now is for tests.
	Tolerance time.Duration
	Now       func() time.Time
}

// Parser verifies and reads HePaid webhooks.
type Parser struct {
	secrets   [][]byte
	mode      string
	tolerance time.Duration
	now       func() time.Time
}

var _ webhook.Parser = (*Parser)(nil)

func NewParser(cfg ParserConfig) (*Parser, error) {
	if !strings.HasPrefix(cfg.Secret, "whsec_") || len(cfg.Secret) < 12 {
		return nil, errors.New("hepaid: webhook secret must start with whsec_")
	}
	if cfg.PreviousSecret != "" && !strings.HasPrefix(cfg.PreviousSecret, "whsec_") {
		return nil, errors.New("hepaid: previous webhook secret must start with whsec_")
	}
	if cfg.Mode != ModeTest && cfg.Mode != ModeLive {
		return nil, errors.New("hepaid: webhook mode must be Test or Live")
	}
	p := &Parser{mode: cfg.Mode, tolerance: cfg.Tolerance, now: cfg.Now}
	p.secrets = append(p.secrets, []byte(cfg.Secret))
	if cfg.PreviousSecret != "" {
		p.secrets = append(p.secrets, []byte(cfg.PreviousSecret))
	}
	if p.tolerance <= 0 {
		p.tolerance = DefaultTolerance
	}
	if p.now == nil {
		p.now = time.Now
	}
	return p, nil
}

// Sign returns a valid HePaid-Signature header value for body. The simulator
// and the tests use it; HePaid signs the string "<t>.<body>" with HMAC-SHA256
// and writes the digest in lowercase hex.
func Sign(secret string, t time.Time, body []byte) string {
	ts := strconv.FormatInt(t.Unix(), 10)
	return "t=" + ts + ",v1=" + digest(secret, ts, body)
}

func digest(secret, ts string, body []byte) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(ts))
	m.Write([]byte("."))
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

// Verify checks the signature and the timestamp. Every failure is the same
// error, so a caller learns nothing about which part was wrong.
func (p *Parser) Verify(body []byte, header string) error {
	var ts string
	var sigs []string
	for _, part := range strings.Split(header, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		switch k {
		case "t":
			ts = v
		case "v1":
			sigs = append(sigs, v)
		}
	}
	unix, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || len(sigs) == 0 {
		return webhook.ErrInvalidSignature
	}
	age := p.now().Sub(time.Unix(unix, 0))
	if age > p.tolerance || age < -p.tolerance {
		return webhook.ErrInvalidSignature
	}
	// Compare against every secret and signature without stopping early.
	ok := false
	for _, s := range p.secrets {
		want := []byte(digest(string(s), ts, body))
		for _, got := range sigs {
			if hmac.Equal(want, []byte(got)) {
				ok = true
			}
		}
	}
	if !ok {
		return webhook.ErrInvalidSignature
	}
	return nil
}

type rawEvent struct {
	ID   string          `json:"id"`
	Type string          `json:"type"`
	Mode string          `json:"mode"`
	Data json.RawMessage `json:"data"`
}

type payIn struct {
	Transaction struct {
		Reference  string          `json:"reference"`
		Status     string          `json:"status"`
		AmountPaid json.RawMessage `json:"amountPaid"`
		Fee        json.RawMessage `json:"fee"`
		Source     string          `json:"source"`
	} `json:"transaction"`
	VirtualAccount struct {
		Reference string `json:"reference"`
		Currency  string `json:"currency"`
	} `json:"virtualAccount"`
}

// Parse reads a body Verify accepted. It uses the body's own id as the event
// id (HePaid says to deduplicate on it). Events it does not act on are
// returned as KindIgnored with a Note, so they are recorded once and left alone.
func (p *Parser) Parse(body []byte) (webhook.Event, error) {
	var e rawEvent
	if err := json.Unmarshal(body, &e); err != nil {
		return webhook.Event{}, fmt.Errorf("%w: not JSON", webhook.ErrMalformed)
	}
	if e.ID == "" || e.Type == "" || e.Mode == "" {
		return webhook.Event{}, fmt.Errorf("%w: id, type and mode are required", webhook.ErrMalformed)
	}
	ev := webhook.Event{Provider: Provider, EventID: e.ID, Type: e.Type}
	// Events made by `make simulate-deposit` carry this prefix, so they are
	// recognisable in the inbox. A live server never accepts one.
	if strings.HasPrefix(e.ID, SimulatedPrefix) && p.mode == ModeLive {
		ev.Note = "simulated event refused on a live server"
		return ev, nil
	}
	if e.Mode != p.mode {
		ev.Note = "event is for " + strings.ToLower(e.Mode) + " mode, this server runs " + strings.ToLower(p.mode)
		return ev, nil
	}
	switch e.Type {
	case "virtual_account.credited":
		return p.parsePayIn(ev, e.Data)
	case "transfer.succeeded", "transfer.failed", "transfer.reversed":
		return p.parseTransfer(ev, e.Data)
	}
	ev.Note = "event type is not handled"
	return ev, nil
}

func (p *Parser) parsePayIn(ev webhook.Event, data json.RawMessage) (webhook.Event, error) {
	var d payIn
	if err := json.Unmarshal(data, &d); err != nil {
		return webhook.Event{}, fmt.Errorf("%w: unreadable pay-in", webhook.ErrMalformed)
	}
	t := d.Transaction
	if !strings.EqualFold(t.Status, "Succeeded") {
		ev.Note = "pay-in is not succeeded"
		return ev, nil
	}
	if t.Source != "" && !strings.EqualFold(t.Source, "VirtualAccount") {
		ev.Note = "pay-in did not come through a virtual account"
		return ev, nil
	}
	if c := d.VirtualAccount.Currency; c != "" && !strings.EqualFold(c, "NGN") {
		ev.Note = "pay-in is not in naira"
		return ev, nil
	}
	if t.Reference == "" || d.VirtualAccount.Reference == "" {
		return webhook.Event{}, fmt.Errorf("%w: pay-in has no reference", webhook.ErrMalformed)
	}
	amount, err := money.ParseKobo(strings.Trim(string(t.AmountPaid), `"`))
	if err != nil || amount <= 0 {
		return webhook.Event{}, fmt.Errorf("%w: pay-in amount is not a whole number of kobo", webhook.ErrMalformed)
	}
	var fee money.Kobo
	if f := strings.Trim(string(t.Fee), `"`); f != "" && f != "null" {
		fee, err = money.ParseKobo(f)
		if err != nil || fee >= amount {
			return webhook.Event{}, fmt.Errorf("%w: pay-in fee is not a whole number of kobo below the amount", webhook.ErrMalformed)
		}
	}
	ev.Kind = webhook.KindPayIn
	ev.Fee = fee
	ev.AccountRef = d.VirtualAccount.Reference
	ev.TransactionRef = t.Reference
	ev.Amount = amount
	return ev, nil
}

func (p *Parser) parseTransfer(ev webhook.Event, data json.RawMessage) (webhook.Event, error) {
	var t transferData
	if err := json.Unmarshal(data, &t); err != nil || t.Reference == "" {
		return webhook.Event{}, fmt.Errorf("%w: unreadable transfer", webhook.ErrMalformed)
	}
	if !strings.HasPrefix(t.Reference, "ps_") {
		ev.Note = "transfer reference is not ours"
		return ev, nil
	}
	var want string
	switch ev.Type {
	case "transfer.succeeded":
		ev.Outcome, want = split.OutcomeConfirmed, "succeeded"
	case "transfer.failed":
		ev.Outcome, want = split.OutcomeFailed, "failed"
	default:
		ev.Outcome, want = split.OutcomeReversed, "reversed"
	}
	if t.Status != "" && !strings.EqualFold(t.Status, want) {
		return webhook.Event{}, fmt.Errorf("%w: status does not match the event type", webhook.ErrMalformed)
	}
	ev.Kind = webhook.KindTransferSettled
	ev.TransferRef = t.Reference
	return ev, nil
}
