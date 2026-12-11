// Package audit is the one way application code writes sensitive-operation
// events (FR-26): a closed list of event names and a recorder that refuses
// metadata that could leak personal data. It is a thin layer over the
// append-only audit_log table; handlers in Phase 8 call it.
package audit

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"paysplit/internal/identity"
)

// Action is an audit event name. The list is closed: an unknown name is a bug.
type Action string

const (
	RuleCreated          Action = "rule_created"
	RuleUpdated          Action = "rule_updated"
	RuleActivated        Action = "rule_activated"
	RulePaused           Action = "rule_paused"
	RuleDeleted          Action = "rule_deleted"
	BeneficiaryAdded     Action = "beneficiary_added"
	BeneficiaryChanged   Action = "beneficiary_changed"
	BeneficiaryRemoved   Action = "beneficiary_removed"
	RunNowConfirmed      Action = "run_now_confirmed"
	DisbursementQueued   Action = "disbursement_queued"
	WalletToSalary       Action = "wallet_to_salary"
	KYCResultRecorded    Action = "kyc_result_recorded"
	KYCSandboxApproved   Action = "kyc_sandbox_approved"
	SalaryAccountCreated Action = "salary_account_created"
	AdminSignedIn        Action = "admin_signed_in"
	AdminAction          Action = "admin_action"
	AdminPayInTriggered  Action = "admin_pay_in_triggered"
	DataExported         Action = "data_exported"
)

var known = map[Action]bool{
	RuleCreated: true, RuleUpdated: true, RuleActivated: true, RulePaused: true, RuleDeleted: true,
	BeneficiaryAdded: true, BeneficiaryChanged: true, BeneficiaryRemoved: true,
	RunNowConfirmed: true, DisbursementQueued: true, WalletToSalary: true,
	KYCResultRecorded: true, KYCSandboxApproved: true, SalaryAccountCreated: true, AdminSignedIn: true, AdminAction: true, AdminPayInTriggered: true, DataExported: true,
}

// Meta is the detail of an event: ids, statuses, counts and amounts in kobo.
type Meta map[string]any

// ErrRejected wraps every refusal, so a caller can tell "bad event" from
// "could not write".
var ErrRejected = errors.New("audit: event rejected")

// A metadata key that contains one of these words (case-insensitive) is refused:
// the log holds ids and action names, never identifiers, secrets or contact
// details. Long words match anywhere in the key; short ones only as a whole
// word between underscores, so "nin" stops "user_nin" but not "running_total".
var (
	forbiddenSubstrings = []string{"password", "token", "secret", "email", "phone", "account_number",
		"accountnumber", "account_no", "name", "address", "authorization"}
	forbiddenWords = map[string]bool{"bvn": true, "nin": true, "pin": true, "otp": true, "card": true, "cvv": true}
)

// Sink writes one event in its own transaction. access.StoreAuditor does.
type Sink interface {
	Audit(ctx context.Context, e identity.AuditEvent) error
}

// Recorder validates and writes events.
type Recorder struct{ Sink Sink }

// Record writes one event. actorID is the user or admin who acted ("" for the
// system). Metadata values must be strings, booleans or numbers, strings may
// not look like an email address, and no key may look like personal data.
func (r Recorder) Record(ctx context.Context, actorID string, a Action, meta Meta) error {
	if !known[a] {
		return fmt.Errorf("%w: unknown action %q", ErrRejected, a)
	}
	if err := check(meta); err != nil {
		return fmt.Errorf("%w: %s: %v", ErrRejected, a, err)
	}
	var m map[string]any
	if len(meta) > 0 {
		m = make(map[string]any, len(meta))
		for k, v := range meta {
			m[k] = v
		}
	}
	return r.Sink.Audit(ctx, identity.AuditEvent{ActorID: actorID, Action: string(a), Metadata: m})
}

func check(meta Meta) error {
	for k, v := range meta {
		lk := strings.ToLower(k)
		for _, bad := range forbiddenSubstrings {
			if strings.Contains(lk, bad) {
				return fmt.Errorf("key %q looks like personal data", k)
			}
		}
		for _, w := range strings.FieldsFunc(lk, func(r rune) bool { return r == '_' || r == '-' || r == '.' || r == ' ' }) {
			if forbiddenWords[w] {
				return fmt.Errorf("key %q looks like personal data", k)
			}
		}
		switch x := v.(type) {
		case bool, int, int32, int64, uint, uint32, uint64, float32, float64:
		case string:
			if strings.Contains(x, "@") {
				return fmt.Errorf("value of %q looks like an email address", k)
			}
			if len(x) > 200 {
				return fmt.Errorf("value of %q is too long for an audit note", k)
			}
		default:
			return fmt.Errorf("value of %q must be a string, number or boolean", k)
		}
	}
	return nil
}
