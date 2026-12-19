package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"paysplit/internal/platform/hepaid"
	"paysplit/internal/webhook"
)

const secret = "whsec_0123456789abcdef"

var at = time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)

type fakeServer struct {
	status int
	got    *http.Request
	body   []byte
}

func (f *fakeServer) Do(r *http.Request) (*http.Response, error) {
	f.got = r
	f.body, _ = io.ReadAll(r.Body)
	return &http.Response{StatusCode: f.status, Body: io.NopCloser(strings.NewReader(`{"received":true}`))}, nil
}

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestSendsASignedEventTheRealParserAccepts(t *testing.T) {
	srv := &fakeServer{status: 200}
	var out bytes.Buffer
	err := run(context.Background(), []string{"-user", "user-1", "-amount", "23000", "-fee", "460", "-target", "http://localhost:8080/"},
		env(map[string]string{"HEPAID_WEBHOOK_SECRET": secret, "HEPAID_SECRET_KEY": "hp_test_sk_abcdef123456"}), &out, srv, func() time.Time { return at })
	if err != nil {
		t.Fatal(err)
	}
	if srv.got.URL.String() != "http://localhost:8080/webhooks/hepaid" || srv.got.Method != "POST" {
		t.Fatalf("request = %s %s", srv.got.Method, srv.got.URL)
	}
	// The parser the server uses must verify and read exactly what was sent.
	p, err := hepaid.NewParser(hepaid.ParserConfig{Secret: secret, Mode: hepaid.ModeTest, Now: func() time.Time { return at }})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Verify(srv.body, srv.got.Header.Get(hepaid.SignatureHeader)); err != nil {
		t.Fatalf("verify: %v", err)
	}
	ev, err := p.Parse(srv.body)
	if err != nil {
		t.Fatal(err)
	}
	if ev.Kind != webhook.KindPayIn || ev.AccountRef != "user-1" || ev.Amount != 2_300_000 || ev.Fee != 46_000 ||
		!strings.HasPrefix(ev.EventID, hepaid.SimulatedPrefix) || ev.Provider != "hepaid" {
		t.Fatalf("event = %+v", ev)
	}
	if !strings.Contains(out.String(), "HTTP 200") {
		t.Fatalf("output = %q", out.String())
	}
}

func TestEveryRunMakesANewEventAndTransaction(t *testing.T) {
	a, b := &fakeServer{status: 200}, &fakeServer{status: 200}
	args := []string{"-user", "u", "-amount", "100", "-target", "http://x"}
	e := env(map[string]string{"HEPAID_WEBHOOK_SECRET": secret})
	for _, s := range []*fakeServer{a, b} {
		if err := run(context.Background(), args, e, io.Discard, s, func() time.Time { return at }); err != nil {
			t.Fatal(err)
		}
	}
	if bytes.Equal(a.body, b.body) {
		t.Fatal("two runs produced the same event")
	}
}

// With -key the same deposit can be sent twice: the same event id, so the server
// sees a replay. A bad key is refused before anything is sent.
func TestAKeyMakesTheEventRepeatable(t *testing.T) {
	a, b := &fakeServer{status: 200}, &fakeServer{status: 200}
	args := []string{"-user", "u", "-amount", "100", "-target", "http://x", "-key", "demo1"}
	e := env(map[string]string{"HEPAID_WEBHOOK_SECRET": secret})
	for _, s := range []*fakeServer{a, b} {
		if err := run(context.Background(), args, e, io.Discard, s, func() time.Time { return at }); err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(a.body, b.body) || !strings.Contains(string(a.body), `"id":"sim_demo1"`) {
		t.Fatalf("not repeatable: %s", a.body)
	}
	bad := &fakeServer{status: 200}
	for _, k := range []string{"has space", "a/b", strings.Repeat("x", 33)} {
		err := run(context.Background(), []string{"-user", "u", "-amount", "100", "-target", "http://x", "-key", k}, e, io.Discard, bad, func() time.Time { return at })
		if err == nil || bad.got != nil {
			t.Errorf("key %q accepted: %v", k, err)
		}
	}
}

func TestRefusesWhatItShould(t *testing.T) {
	good := map[string]string{"HEPAID_WEBHOOK_SECRET": secret}
	with := func(k, v string) map[string]string {
		m := map[string]string{}
		for a, b := range good {
			m[a] = b
		}
		m[k] = v
		return m
	}
	base := []string{"-user", "u", "-amount", "100", "-target", "http://x"}
	for name, tc := range map[string]struct {
		args []string
		env  map[string]string
	}{
		"live key":           {base, with("HEPAID_SECRET_KEY", "hp_live_sk_abcdef123456")},
		"public key":         {base, with("HEPAID_SECRET_KEY", "hp_test_pk_abcdef123456")},
		"no secret":          {base, map[string]string{}},
		"no user":            {[]string{"-amount", "100", "-target", "http://x"}, good},
		"no amount":          {[]string{"-user", "u", "-target", "http://x"}, good},
		"no target":          {[]string{"-user", "u", "-amount", "100"}, good},
		"bad target":         {[]string{"-user", "u", "-amount", "100", "-target", "ftp://x"}, good},
		"fractional kobo":    {[]string{"-user", "u", "-amount", "1.234", "-target", "http://x"}, good},
		"negative amount":    {[]string{"-user", "u", "-amount", "-5", "-target", "http://x"}, good},
		"fee not below":      {[]string{"-user", "u", "-amount", "100", "-fee", "100", "-target", "http://x"}, good},
		"exponent":           {[]string{"-user", "u", "-amount", "1e6", "-target", "http://x"}, good},
		"credentials in url": {[]string{"-user", "u", "-amount", "100", "-target", "http://a:b@x"}, good},
	} {
		t.Run(name, func(t *testing.T) {
			srv := &fakeServer{status: 200}
			if err := run(context.Background(), tc.args, env(tc.env), io.Discard, srv, func() time.Time { return at }); err == nil {
				t.Fatal("want an error")
			}
			if srv.got != nil {
				t.Fatal("a request was sent")
			}
		})
	}
}

func TestAServerRefusalIsAnError(t *testing.T) {
	srv := &fakeServer{status: 401}
	err := run(context.Background(), []string{"-user", "u", "-amount", "100", "-target", "http://x"},
		env(map[string]string{"HEPAID_WEBHOOK_SECRET": secret}), io.Discard, srv, func() time.Time { return at })
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("err = %v", err)
	}
}
