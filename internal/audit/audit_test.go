package audit_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"paysplit/internal/audit"
	"paysplit/internal/identity"
)

type sink struct {
	events []identity.AuditEvent
	err    error
}

func (s *sink) Audit(_ context.Context, e identity.AuditEvent) error {
	if s.err != nil {
		return s.err
	}
	s.events = append(s.events, e)
	return nil
}

func TestRecordWritesTheEvent(t *testing.T) {
	s := &sink{}
	err := audit.Recorder{Sink: s}.Record(context.Background(), "u1", audit.RuleActivated,
		audit.Meta{"rule_id": "r1", "amount_kobo": int64(500000), "manual": true, "status": "active"})
	if err != nil || len(s.events) != 1 {
		t.Fatalf("%v %d", err, len(s.events))
	}
	e := s.events[0]
	if e.ActorID != "u1" || e.Action != "rule_activated" || e.Metadata["rule_id"] != "r1" || e.Metadata["amount_kobo"] != int64(500000) {
		t.Fatalf("%+v", e)
	}
}

func TestEventWithoutMetadataOrActorIsFine(t *testing.T) {
	s := &sink{}
	if err := (audit.Recorder{Sink: s}).Record(context.Background(), "", audit.AdminSignedIn, nil); err != nil || len(s.events) != 1 {
		t.Fatalf("%v", err)
	}
}

func TestRecordRefusesAnythingThatCouldLeakPersonalData(t *testing.T) {
	tests := []struct {
		name string
		a    audit.Action
		meta audit.Meta
	}{
		{"unknown action", audit.Action("made_up"), nil},
		{"empty action", audit.Action(""), nil},
		{"password key", audit.RuleCreated, audit.Meta{"password": "x"}},
		{"token key, mixed case", audit.RuleCreated, audit.Meta{"ResetToken": "x"}},
		{"email key", audit.RuleCreated, audit.Meta{"user_email": "x"}},
		{"bvn key", audit.KYCResultRecorded, audit.Meta{"bvn": "22222222222"}},
		{"nin as a word", audit.KYCResultRecorded, audit.Meta{"user_nin": "1"}},
		{"card word", audit.RuleCreated, audit.Meta{"card-last": "1"}},
		{"nin key", audit.KYCResultRecorded, audit.Meta{"NIN": "1"}},
		{"account number key", audit.BeneficiaryAdded, audit.Meta{"account_number": "0123456789"}},
		{"name key", audit.BeneficiaryAdded, audit.Meta{"beneficiary_name": "Ada"}},
		{"phone key", audit.RuleCreated, audit.Meta{"phone": "080"}},
		{"email in a value", audit.RuleCreated, audit.Meta{"note": "sent to a@b.co"}},
		{"nested map", audit.RuleCreated, audit.Meta{"detail": map[string]any{"a": 1}}},
		{"slice", audit.RuleCreated, audit.Meta{"ids": []string{"a"}}},
		{"nil value", audit.RuleCreated, audit.Meta{"x": nil}},
		{"huge string", audit.RuleCreated, audit.Meta{"note": strings.Repeat("a", 201)}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := &sink{}
			err := audit.Recorder{Sink: s}.Record(context.Background(), "u1", tc.a, tc.meta)
			if !errors.Is(err, audit.ErrRejected) || len(s.events) != 0 {
				t.Fatalf("err %v, %d events written", err, len(s.events))
			}
		})
	}
}

func TestOrdinaryKeysAreNotMistakenForPersonalData(t *testing.T) {
	s := &sink{}
	meta := audit.Meta{"running_total_kobo": 5, "mapping_version": 2, "idempotency_key": "ps_abc", "line_count": 3, "pinned": true, "beginning_status": "x"}
	if err := (audit.Recorder{Sink: s}).Record(context.Background(), "u1", audit.RunNowConfirmed, meta); err != nil {
		t.Fatal(err)
	}
}

func TestEveryNamedActionIsAccepted(t *testing.T) {
	for _, a := range []audit.Action{audit.RuleCreated, audit.RuleUpdated, audit.RuleActivated, audit.RulePaused, audit.RuleDeleted,
		audit.BeneficiaryAdded, audit.BeneficiaryChanged, audit.BeneficiaryRemoved, audit.RunNowConfirmed, audit.DisbursementQueued,
		audit.WalletToSalary, audit.KYCResultRecorded, audit.AdminSignedIn, audit.AdminAction, audit.AdminPayInTriggered, audit.DataExported} {
		if err := (audit.Recorder{Sink: &sink{}}).Record(context.Background(), "u", a, nil); err != nil {
			t.Errorf("%s: %v", a, err)
		}
	}
}

func TestWriteFailureIsNotARejection(t *testing.T) {
	boom := errors.New("db down")
	err := audit.Recorder{Sink: &sink{err: boom}}.Record(context.Background(), "u1", audit.RuleCreated, nil)
	if !errors.Is(err, boom) || errors.Is(err, audit.ErrRejected) {
		t.Fatalf("%v", err)
	}
}

func TestCallerMapIsNotRetained(t *testing.T) {
	s := &sink{}
	m := audit.Meta{"rule_id": "r1"}
	_ = audit.Recorder{Sink: s}.Record(context.Background(), "u1", audit.RuleCreated, m)
	m["rule_id"] = "changed"
	if s.events[0].Metadata["rule_id"] != "r1" {
		t.Fatal("the recorded event must not change when the caller reuses its map")
	}
}
