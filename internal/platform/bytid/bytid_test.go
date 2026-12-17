package bytid_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"paysplit/internal/kyc"
	"paysplit/internal/platform/bytid"
)

const (
	key = "uvk_test_SECRETKEY"
	bvn = "22212345678"
)

func request() kyc.Request {
	return kyc.Request{UserID: "u1", IDType: kyc.BVN, IDNumber: bvn, FirstName: "Adaeze", LastName: "Okafor"}
}

func reply(status, first, last string) string {
	m := func(s string) string {
		if s == "" {
			return "null"
		}
		return s
	}
	return `{"success":true,"data":{"id":"95d2caae","reference":"ref_ABC","status":"` + status + `","message":"x",
	"field_matches":{"first_name":` + m(first) + `,"last_name":` + m(last) + `,"date_of_birth":null},
	"data":{"id_number":"` + bvn + `","first_name":"ADAEZE","last_name":"OKAFOR","date_of_birth":"15-Jan-1990","phone_number":"08000000000"}}}`
}

func server(t *testing.T, status int, body string) (*bytid.Client, *http.Request, *[]byte) {
	t.Helper()
	var got http.Request
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = *r.Clone(context.Background())
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	c, err := bytid.NewClient(bytid.Config{BaseURL: srv.URL + "/v1/", APIKey: key})
	if err != nil {
		t.Fatal(err)
	}
	return c, &got, &gotBody
}

func TestStartKYCSendsTheLookupAndMapsTheAnswer(t *testing.T) {
	c, got, body := server(t, 200, reply("verified", "true", "true"))
	res, err := c.StartKYC(context.Background(), request())
	if err != nil || res.Check != kyc.CheckPassed || res.ProviderRef != "ref_ABC" {
		t.Fatalf("res %+v err %v", res, err)
	}
	var sent map[string]string
	_ = json.Unmarshal(*body, &sent)
	if got.Method != "POST" || got.URL.Path != "/v1/identity/bvn" || got.Header.Get("Authorization") != "Bearer "+key ||
		got.Header.Get("Content-Type") != "application/json" ||
		sent["id_number"] != bvn || sent["first_name"] != "Adaeze" || sent["last_name"] != "Okafor" || len(sent) != 3 {
		t.Fatalf("%s %s auth %q body %v", got.Method, got.URL.Path, got.Header.Get("Authorization"), sent)
	}
}

func TestOnlyAFullNameMatchPasses(t *testing.T) {
	tests := []struct {
		name, status, first, last string
		want                      kyc.Check
	}{
		{"both match", "verified", "true", "true", kyc.CheckPassed},
		{"last name differs", "verified", "true", "false", kyc.CheckFailed},
		{"first name differs", "verified", "false", "true", kyc.CheckFailed},
		{"match not reported", "verified", "", "", kyc.CheckFailed},
		{"one not reported", "verified", "true", "", kyc.CheckFailed},
		{"uppercase status", "VERIFIED", "true", "true", kyc.CheckPassed},
		{"not found", "not_found", "", "", kyc.CheckNotFound},
		{"unverified", "unverified", "false", "false", kyc.CheckFailed},
		{"pending", "pending", "", "", kyc.CheckPending},
		{"unknown status never approves", "something_new", "true", "true", kyc.CheckPending},
		{"empty status never approves", "", "true", "true", kyc.CheckPending},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, _, _ := server(t, 200, reply(tc.status, tc.first, tc.last))
			res, err := c.StartKYC(context.Background(), request())
			if err != nil || res.Check != tc.want {
				t.Fatalf("check %q err %v, want %q", res.Check, err, tc.want)
			}
		})
	}
}

func TestHTTPFailuresNeverRejectOrApproveTheUser(t *testing.T) {
	tests := []struct {
		status  int
		wantErr error
		check   kyc.Check
	}{
		{404, nil, kyc.CheckNotFound},
		{400, kyc.ErrInvalidInput, ""},
		{422, kyc.ErrInvalidInput, ""},
		{401, kyc.ErrUnavailable, ""}, {402, kyc.ErrUnavailable, ""}, {403, kyc.ErrUnavailable, ""},
		{429, kyc.ErrUnavailable, ""}, {500, kyc.ErrUnavailable, ""}, {503, kyc.ErrUnavailable, ""},
	}
	for _, tc := range tests {
		c, _, _ := server(t, tc.status, `{"success":false,"message":"nope"}`)
		res, err := c.StartKYC(context.Background(), request())
		if tc.wantErr == nil {
			if err != nil || res.Check != tc.check {
				t.Errorf("%d: %+v %v", tc.status, res, err)
			}
			continue
		}
		if !errors.Is(err, tc.wantErr) || res.Check != "" {
			t.Errorf("%d: res %+v err %v, want %v", tc.status, res, err, tc.wantErr)
		}
	}
}

func TestAnUnreadableAnswerIsUnavailableNotAFailure(t *testing.T) {
	for _, body := range []string{`not json`, ``, `{"success":false}`, `{"success":true,"data":`} {
		c, _, _ := server(t, 200, body)
		if res, err := c.StartKYC(context.Background(), request()); !errors.Is(err, kyc.ErrUnavailable) || res.Check != "" {
			t.Errorf("%q: %+v %v", body, res, err)
		}
	}
}

func TestAnUnreachableVendorIsUnavailable(t *testing.T) {
	c, _, _ := server(t, 200, "")
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	c2, _ := bytid.NewClient(bytid.Config{BaseURL: srv.URL, APIKey: key})
	if _, err := c2.StartKYC(context.Background(), request()); !errors.Is(err, kyc.ErrUnavailable) {
		t.Fatalf("err = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.StartKYC(ctx, request()); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
}

func TestNothingPersonalOrSecretAppearsInErrorsOrResults(t *testing.T) {
	for _, status := range []int{400, 401, 500} {
		c, _, _ := server(t, status, reply("verified", "true", "true"))
		res, err := c.StartKYC(context.Background(), request())
		text := ""
		if err != nil {
			text = err.Error()
		}
		text += res.ProviderRef
		for _, secret := range []string{bvn, key, "Adaeze", "Okafor", "ADAEZE", "08000000000", "1990"} {
			if strings.Contains(text, secret) {
				t.Errorf("status %d leaks %q: %s", status, secret, text)
			}
		}
	}
}

func TestBadInputNeverReachesTheVendor(t *testing.T) {
	c, got, _ := server(t, 200, reply("verified", "true", "true"))
	bad := []kyc.Request{
		{IDType: kyc.IDType("passport"), IDNumber: bvn, FirstName: "A", LastName: "B"},
		{IDType: kyc.BVN, IDNumber: "", FirstName: "A", LastName: "B"},
		{IDType: kyc.BVN, IDNumber: bvn, FirstName: " ", LastName: "B"},
		{IDType: kyc.BVN, IDNumber: bvn, FirstName: "A", LastName: ""},
	}
	for _, r := range bad {
		if _, err := c.StartKYC(context.Background(), r); !errors.Is(err, kyc.ErrInvalidInput) {
			t.Errorf("%+v: %v", r, err)
		}
	}
	if got.Method != "" {
		t.Fatal("a refused request reached the vendor")
	}
}

func TestStatusAndWebhookAreRefused(t *testing.T) {
	c, _, _ := server(t, 200, "")
	if _, err := c.GetStatus(context.Background(), "ref", kyc.StepIdentity); !errors.Is(err, kyc.ErrInvalidInput) {
		t.Fatalf("status: %v", err)
	}
	if _, err := c.HandleWebhook(context.Background(), http.Header{}, []byte(`{}`)); !errors.Is(err, kyc.ErrInvalidInput) {
		t.Fatalf("webhook: %v", err)
	}
}

func TestNewClientNeedsAKeyAndAGoodURL(t *testing.T) {
	for _, cfg := range []bytid.Config{{}, {APIKey: " "}, {APIKey: "k", BaseURL: "api.bytid.com"}} {
		if _, err := bytid.NewClient(cfg); err == nil {
			t.Errorf("%+v accepted", cfg)
		}
	}
	if c, err := bytid.NewClient(bytid.Config{APIKey: " k\r\n"}); err != nil || c == nil {
		t.Fatal(err)
	}
}

func TestStatusFailedMeansTheRegistryWasDownNotThatTheUserFailed(t *testing.T) {
	// Bytid documents "failed" as "registry unreachable, not charged". Treating
	// it as a rejection would turn a vendor outage into a refused user.
	c, _, _ := server(t, 200, reply("failed", "", ""))
	res, err := c.StartKYC(context.Background(), request())
	if !errors.Is(err, kyc.ErrUnavailable) || res.Check != "" {
		t.Fatalf("res %+v err %v", res, err)
	}
}

func TestANINIsLookedUpOnTheNINEndpoint(t *testing.T) {
	c, got, body := server(t, 200, reply("verified", "true", "true"))
	req := request()
	req.IDType = kyc.NIN
	res, err := c.StartKYC(context.Background(), req)
	if err != nil || res.Check != kyc.CheckPassed {
		t.Fatalf("res %+v err %v", res, err)
	}
	var sent map[string]string
	_ = json.Unmarshal(*body, &sent)
	if got.URL.Path != "/v1/identity/nin" || sent["id_number"] != bvn || sent["first_name"] != "Adaeze" || len(sent) != 3 {
		t.Fatalf("%s body %v", got.URL.Path, sent)
	}
}

func TestAnUnknownIDTypeNeverReachesTheVendor(t *testing.T) {
	c, got, _ := server(t, 200, reply("verified", "true", "true"))
	req := request()
	req.IDType = kyc.IDType("passport")
	if _, err := c.StartKYC(context.Background(), req); !errors.Is(err, kyc.ErrInvalidInput) {
		t.Fatalf("err = %v", err)
	}
	if got.URL != nil && got.URL.Path != "" {
		t.Fatalf("the vendor was called: %s", got.URL.Path)
	}
}
