package email_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"paysplit/internal/email"
	"paysplit/internal/worker"
)

func TestRenderNotices(t *testing.T) {
	r := email.Recipient{Email: "ada@example.com", FirstName: "Ada"}
	tests := []struct {
		name, payload string
		wantSubject   string
		contains      []string
		absent        []string
		wantErr       error
	}{
		{"receipt with names", `{"template":"transfer_receipt","user_id":"u","data":{"amount_kobo":15000000,"destination_name":"Mum GTBank","rule_name":"Family"}}`,
			"Receipt: ₦150000.00 sent", []string{"Amount: ₦150000.00", "To: Mum GTBank", "Rule: Family", "turn emails like this off"}, nil, nil},
		{"receipt without names still says the amount", `{"template":"transfer_receipt","user_id":"u","data":{"amount_kobo":100}}`,
			"Receipt: ₦1.00 sent", []string{"Amount: ₦1.00"}, []string{"To:", "Rule:"}, nil},
		{"receipt names cannot add lines", `{"template":"transfer_receipt","user_id":"u","data":{"amount_kobo":100,"destination_name":"A\nBcc: x@y.z"}}`,
			"Receipt: ₦1.00 sent", []string{"To: A Bcc: x@y.z"}, []string{"\nBcc:"}, nil},
		{"receipt without amount", `{"template":"transfer_receipt","user_id":"u"}`, "", nil, nil, email.ErrBadJob},
		{"split done", `{"template":"split_completed","user_id":"u","data":{"status":"successful","paid":3,"total":3,"credited_kobo":60000000,"moved_kobo":45000000}}`,
			"Your salary split is done", []string{"Transfers paid: 3 of 3", "Salary received: ₦600000.00", "Moved out: ₦450000.00", "turn emails like this off"}, []string{"skipped or failed"}, nil},
		{"split partly done", `{"template":"split_completed","user_id":"u","data":{"status":"partially_completed","paid":1,"total":2}}`,
			"Your salary split is done, with some rules not paid", []string{"Transfers paid: 1 of 2", "stays in your salary account"}, []string{"Salary received"}, nil},
		{"split with an unknown status", `{"template":"split_completed","user_id":"u","data":{"status":"pending"}}`, "", nil, nil, email.ErrBadJob},
		{"kyc approved", `{"template":"kyc_result","user_id":"u","data":{"status":"approved"}}`,
			"Your identity is verified", []string{"approved"}, []string{"turn emails like this off"}, nil},
		{"kyc rejected", `{"template":"kyc_result","user_id":"u","data":{"status":"rejected"}}`,
			"We could not verify your identity", []string{"did not pass"}, nil, nil},
		{"kyc pending is not a notice", `{"template":"kyc_result","user_id":"u","data":{"status":"in_progress"}}`, "", nil, nil, email.ErrBadJob},
		{"new sign-in", `{"template":"new_login","user_id":"u","data":{"at":"2026-12-24T22:30:00Z","network":"203.0.113.7"}}`,
			"New sign-in to your account", []string{"When: 24 Dec 2026, 23:30 WAT", "Network: 203.0.113.7", "reset your password"}, []string{"turn emails like this off"}, nil},
		{"new sign-in without a time", `{"template":"new_login","user_id":"u","data":{"network":"x"}}`, "", nil, nil, email.ErrBadJob},
		{"new sign-in without a network", `{"template":"new_login","user_id":"u","data":{"at":"2026-12-24T22:30:00Z"}}`, "", nil, nil, email.ErrBadJob},
		{"summary", `{"template":"monthly_summary","user_id":"u","data":{"month":"2026-11","received_kobo":60000000,"moved_kobo":45000000,"credits":1}}`,
			"Your PaySplit summary for November 2026", []string{"Salary received: ₦600000.00 (1 payment)", "Moved out by your rules: ₦450000.00", "turn emails like this off"}, nil, nil},
		{"summary plural", `{"template":"monthly_summary","user_id":"u","data":{"month":"2026-11","received_kobo":100,"moved_kobo":0,"credits":2}}`,
			"Your PaySplit summary for November 2026", []string{"(2 payments)"}, nil, nil},
		{"summary with a bad month", `{"template":"monthly_summary","user_id":"u","data":{"month":"nov","received_kobo":1,"moved_kobo":0,"credits":1}}`, "", nil, nil, email.ErrBadJob},
		{"reminder", `{"template":"split_reminder","user_id":"u","data":{"date":"2026-12-25"}}`,
			"Your salary is expected on 25 December 2026", []string{"split rules will run", "turn emails like this off"}, nil, nil},
		{"reminder with a bad date", `{"template":"split_reminder","user_id":"u","data":{"date":"tomorrow"}}`, "", nil, nil, email.ErrBadJob},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			subj, text, err := email.Render(job(t, tc.payload), r, "https://app.example.com")
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil || subj != tc.wantSubject {
				t.Fatalf("subject %q err %v", subj, err)
			}
			for _, c := range tc.contains {
				if !strings.Contains(text, c) {
					t.Errorf("body lacks %q:\n%s", c, text)
				}
			}
			for _, c := range tc.absent {
				if strings.Contains(text, c) {
					t.Errorf("body has %q:\n%s", c, text)
				}
			}
		})
	}
}

func TestOnlyReceiptsSummariesAndRemindersAreOptional(t *testing.T) {
	optional := map[string]string{
		"salary_received": email.CategoryReceipts, "transfer_receipt": email.CategoryReceipts, "split_completed": email.CategoryReceipts,
		"monthly_summary": email.CategorySummaries, "split_reminder": email.CategoryReminders,
	}
	for tmpl, want := range optional {
		if got := email.CategoryOf(tmpl); got != want {
			t.Errorf("%s: %q, want %q", tmpl, got, want)
		}
	}
	// Security and compliance emails must never be switchable off.
	for _, tmpl := range []string{"verify_email", "reset_password", "password_changed", "new_login", "kyc_result",
		"transfer_failed", "transfer_reversed", "insufficient_funds", "beneficiary_changed"} {
		if got := email.CategoryOf(tmpl); got != "" {
			t.Errorf("%s is optional (%q)", tmpl, got)
		}
	}
}

type prefs struct {
	deny  map[string]bool
	err   error
	asked []string
}

func (p *prefs) Allows(_ context.Context, _, category string) (bool, error) {
	p.asked = append(p.asked, category)
	return !p.deny[category], p.err
}

var ada = email.Recipient{Email: "ada@example.com", FirstName: "Ada"}

const (
	receiptJob = `{"template":"transfer_receipt","user_id":"u1","data":{"amount_kobo":5000,"line_key":"k1","execution_id":"e1"}}`
	summaryJob = `{"template":"monthly_summary","user_id":"u1","data":{"month":"2026-11","received_kobo":1,"moved_kobo":0,"credits":1}}`
	loginJob   = `{"template":"new_login","user_id":"u1","data":{"at":"2026-12-24T22:30:00Z","network":"203.0.113.7"}}`
)

func TestAnOptedOutUserGetsNoOptionalEmailButStillGetsSecurityOnes(t *testing.T) {
	p := &prefs{deny: map[string]bool{email.CategoryReceipts: true, email.CategorySummaries: true, email.CategoryReminders: true}}
	s := &sender{}
	h := &email.Handler{Users: users{r: ada}, Sender: s, BaseURL: "https://a.example", Prefs: p}
	for _, payload := range []string{receiptJob, summaryJob} {
		if err := h.Handle(context.Background(), msg(payload)); err != nil {
			t.Fatalf("%s: %v", payload, err)
		}
	}
	if len(s.sent) != 0 {
		t.Fatalf("an opted-out user was sent %d emails", len(s.sent))
	}
	for _, payload := range []string{loginJob, verifyJob, `{"template":"transfer_failed","user_id":"u1","data":{"amount_kobo":100}}`} {
		if err := h.Handle(context.Background(), msg(payload)); err != nil {
			t.Fatal(err)
		}
	}
	if len(s.sent) != 3 {
		t.Fatalf("security emails sent: %d, want 3", len(s.sent))
	}
	if len(p.asked) != 2 || p.asked[0] != email.CategoryReceipts || p.asked[1] != email.CategorySummaries {
		t.Fatalf("the preferences were asked about %v (only the two optional emails)", p.asked)
	}
}

func TestAnOptedInUserGetsTheOptionalEmail(t *testing.T) {
	s := &sender{}
	h := &email.Handler{Users: users{r: ada}, Sender: s, BaseURL: "https://a.example", Prefs: &prefs{}}
	if err := h.Handle(context.Background(), msg(receiptJob)); err != nil || len(s.sent) != 1 {
		t.Fatalf("%v sent %d", err, len(s.sent))
	}
}

func TestAPreferencesFailureIsRetriedAndSendsNothing(t *testing.T) {
	s := &sender{}
	h := &email.Handler{Users: users{r: ada}, Sender: s, BaseURL: "https://a.example", Prefs: &prefs{err: errors.New("db down")}}
	err := h.Handle(context.Background(), msg(receiptJob))
	if err == nil || errors.Is(err, worker.ErrPermanent) || len(s.sent) != 0 {
		t.Fatalf("err %v sent %d", err, len(s.sent))
	}
	// A security email does not depend on the preferences at all.
	if err := h.Handle(context.Background(), msg(loginJob)); err != nil || len(s.sent) != 1 {
		t.Fatalf("%v sent %d", err, len(s.sent))
	}
}

type details struct {
	line    email.LineInfo
	lineErr error
	exec    email.ExecutionInfo
	execErr error
	gotUser string
	gotKey  string
}

func (d *details) Line(_ context.Context, userID, key string) (email.LineInfo, error) {
	d.gotUser, d.gotKey = userID, key
	return d.line, d.lineErr
}

func (d *details) Execution(_ context.Context, userID, id string) (email.ExecutionInfo, error) {
	d.gotUser, d.gotKey = userID, id
	return d.exec, d.execErr
}

func TestAReceiptGetsItsNamesFromTheLookupForTheJobsOwnUser(t *testing.T) {
	d := &details{line: email.LineInfo{Rule: "Rent", Destination: "Landlord GTB"}}
	s := &sender{}
	h := &email.Handler{Users: users{r: ada}, Sender: s, BaseURL: "https://a.example", Details: d}
	if err := h.Handle(context.Background(), msg(receiptJob)); err != nil {
		t.Fatal(err)
	}
	if d.gotUser != "u1" || d.gotKey != "k1" || len(s.sent) != 1 ||
		!strings.Contains(s.sent[0].Text, "To: Landlord GTB") || !strings.Contains(s.sent[0].Text, "Rule: Rent") {
		t.Fatalf("%+v %+v", d, s.sent)
	}
}

func TestASplitEmailUsesTheCountsFromTheLookup(t *testing.T) {
	d := &details{exec: email.ExecutionInfo{Status: "partially_completed", CreditedKobo: 1000000, MovedKobo: 250000, Paid: 1, Total: 3}}
	s := &sender{}
	h := &email.Handler{Users: users{r: ada}, Sender: s, BaseURL: "https://a.example", Details: d}
	payload := `{"template":"split_completed","user_id":"u1","data":{"status":"successful","execution_id":"e1"}}`
	if err := h.Handle(context.Background(), msg(payload)); err != nil {
		t.Fatal(err)
	}
	// The status read now wins over the one queued earlier.
	text := s.sent[0].Text
	if !strings.Contains(text, "some rules not paid") || !strings.Contains(text, "Transfers paid: 1 of 3") || !strings.Contains(text, "Moved out: ₦2500.00") {
		t.Fatalf("%s", text)
	}
}

func TestMissingDetailsStillSendTheEmailAndAFailingLookupRetries(t *testing.T) {
	s := &sender{}
	h := &email.Handler{Users: users{r: ada}, Sender: s, BaseURL: "https://a.example", Details: &details{lineErr: email.ErrNoDetails}}
	if err := h.Handle(context.Background(), msg(receiptJob)); err != nil || len(s.sent) != 1 || strings.Contains(s.sent[0].Text, "To:") {
		t.Fatalf("%v %+v", err, s.sent)
	}
	s2 := &sender{}
	h = &email.Handler{Users: users{r: ada}, Sender: s2, BaseURL: "https://a.example", Details: &details{lineErr: errors.New("db down")}}
	if err := h.Handle(context.Background(), msg(receiptJob)); err == nil || errors.Is(err, worker.ErrPermanent) || len(s2.sent) != 0 {
		t.Fatalf("err %v sent %d", err, len(s2.sent))
	}
}
