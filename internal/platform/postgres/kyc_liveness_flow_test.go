package postgres_test

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"paysplit/internal/kyc"
	"paysplit/internal/platform/bytid"
	"paysplit/internal/platform/postgres"
	"paysplit/internal/secret"
)

// fakeBytid is a Bytid sandbox in miniature, with the reply shapes seen from the
// real sandbox. A BVN ending in 98 is a verified record whose face does not match.
type fakeBytid struct {
	mu       sync.Mutex
	sessions map[string]string // id -> pending|passed|failed|used
	n        int
	faceCall []map[string]string
}

func newFakeBytid(t *testing.T) (*fakeBytid, *bytid.Client) {
	f := &fakeBytid{sessions: map[string]string{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	c, err := bytid.NewClient(bytid.Config{BaseURL: srv.URL + "/v1", APIKey: "uvk_test_x"})
	must(t, err)
	return f, c
}

func (f *fakeBytid) set(id, state string) { f.mu.Lock(); f.sessions[id] = state; f.mu.Unlock() }

func (f *fakeBytid) only() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id := range f.sessions {
		return id
	}
	return ""
}

func (f *fakeBytid) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, _ := io.ReadAll(r.Body)
	var in map[string]string
	_ = json.Unmarshal(raw, &in)
	reply := func(code int, body string) { w.WriteHeader(code); _, _ = w.Write([]byte(body)) }
	sess := func(id string) string {
		st := f.sessions[id]
		shown, usable := st, st == "passed"
		if st == "used" {
			shown = "passed"
		}
		return fmt.Sprintf(`{"success":true,"data":{"id":%q,"status":%q,"usable_for_face_match":%v,"url":"https://bytid.example/liveness/%s#tok","expires_at":"2026-12-23T02:09:12.203Z"}}`, id, shown, usable, id)
	}
	switch {
	case r.Method == "POST" && (r.URL.Path == "/v1/identity/bvn" || r.URL.Path == "/v1/identity/nin"):
		reply(200, `{"success":true,"data":{"id":"v1","reference":"ref_id","status":"verified","field_matches":{"first_name":true,"last_name":true}}}`)
	case r.Method == "POST" && r.URL.Path == "/v1/liveness/sessions":
		f.n++
		var rnd [6]byte // real session ids are unique across runs, and the table keeps them
		_, _ = rand.Read(rnd[:])
		id := fmt.Sprintf("vs_%d_%x", f.n, rnd)
		f.sessions[id] = "pending"
		reply(200, sess(id))
	case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/v1/liveness/sessions/"):
		id := strings.TrimPrefix(r.URL.Path, "/v1/liveness/sessions/")
		if _, ok := f.sessions[id]; !ok {
			reply(404, `{"success":false}`)
			return
		}
		reply(200, sess(id))
	case r.Method == "POST" && r.URL.Path == "/v1/identity/bvn/face-match":
		f.faceCall = append(f.faceCall, in)
		if f.sessions[in["liveness_session_id"]] != "passed" {
			reply(422, `{"success":false}`)
			return
		}
		f.sessions[in["liveness_session_id"]] = "used"
		face := "matched"
		if strings.HasSuffix(in["id_number"], "98") {
			face = "not_matched"
		}
		reply(200, `{"success":true,"data":{"id":"fm_1","reference":"`+in["reference"]+`","status":"verified","field_matches":{"first_name":true,"last_name":true},
		"face_match":{"status":"`+face+`","score":92,"liveness":"passed"}}}`)
	default:
		reply(404, `{"success":false}`)
	}
}

type liveFixture struct {
	kycFixture
	vendor *fakeBytid
	flow   *kyc.Flow
}

func newLiveFixture(t *testing.T) liveFixture {
	f := newKYCFixture(t)
	vendor, client := newFakeBytid(t)
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	c, err := secret.New(key)
	must(t, err)
	vault := postgres.NewIdentifierVault(f.pool)
	flow := &kyc.Flow{
		Service: kyc.NewService(client), Tracker: f.tracker, Names: postgres.NewUserDirectory(f.pool), Vault: vault, Cipher: c, Limiter: allowAll{},
		Liveness: client, Sessions: postgres.NewLivenessSessionStore(f.pool), Identifiers: vault, ReturnURL: "https://api.example/kyc/liveness/return",
	}
	return liveFixture{kycFixture: f, vendor: vendor, flow: flow}
}

func (f liveFixture) bvn(t *testing.T, suffix string) string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	n := fmt.Sprintf("%09d", int(b[0])<<24|int(b[1])<<16|int(b[2])<<8|int(b[3]))
	return (n + "00000")[:9] + suffix
}

func TestRealLivenessGetsAUserFromBVNToApprovedOnPostgres(t *testing.T) {
	f := newLiveFixture(t)
	uid := f.newUser(t)
	_, err := f.flow.SubmitIdentity(f.ctx, uid, kyc.BVN, f.bvn(t, "12"))
	must(t, err)

	st, err := f.flow.StartLiveness(f.ctx, uid)
	must(t, err)
	if !strings.HasPrefix(st.URL, "https://bytid.example/liveness/vs_") && strings.HasSuffix(st.URL, "#tok") {
		t.Fatalf("%+v", st)
	}
	// Not taken yet: nothing changes and the session stays open.
	sub, err := f.flow.CompleteLiveness(f.ctx, uid)
	must(t, err)
	if sub.Status != kyc.InProgress || len(f.vendor.faceCall) != 0 {
		t.Fatalf("%+v face matches %d", sub, len(f.vendor.faceCall))
	}
	f.vendor.set(f.vendor.only(), "passed")
	sub, err = f.flow.CompleteLiveness(f.ctx, uid)
	must(t, err)
	if sub.Status != kyc.Approved || sub.Check != kyc.CheckPassed {
		t.Fatalf("%+v", sub)
	}
	p, err := f.profiles.Get(f.ctx, uid)
	must(t, err)
	if p.Identity != kyc.CheckPassed || p.Liveness != kyc.CheckPassed || p.Status != kyc.Approved || p.LivenessRef == "" {
		t.Fatalf("%+v", p)
	}
	// The face match used the user's stored BVN and a reference tied to the session row.
	got := f.vendor.faceCall[0]
	if len(got["id_number"]) != 11 || !strings.HasPrefix(got["reference"], "ps-fm-") || got["liveness_session_id"] == "" || got["selfie_image"] != "" {
		t.Fatalf("face match request %v", got)
	}
	if _, err := f.flow.Sessions.Current(f.ctx, uid); !errors.Is(err, kyc.ErrNoLivenessSession) {
		t.Fatalf("the used session is still open: %v", err)
	}
	if _, err := f.flow.CompleteLiveness(f.ctx, uid); !errors.Is(err, kyc.ErrAlreadyVerified) {
		t.Fatalf("finished twice: %v", err)
	}
}

func TestAFaceThatDoesNotMatchIsRejectedAndAnotherUserCannotUseTheSession(t *testing.T) {
	f := newLiveFixture(t)
	a, b := f.newUser(t), f.newUser(t)
	_, err := f.flow.SubmitIdentity(f.ctx, a, kyc.BVN, f.bvn(t, "98"))
	must(t, err)
	_, err = f.flow.SubmitIdentity(f.ctx, b, kyc.BVN, f.bvn(t, "12"))
	must(t, err)
	_, err = f.flow.StartLiveness(f.ctx, a)
	must(t, err)
	f.vendor.set(f.vendor.only(), "passed")

	// b has no session of their own and cannot finish a's, however a request is shaped.
	if _, err := f.flow.CompleteLiveness(f.ctx, b); !errors.Is(err, kyc.ErrNoLivenessSession) {
		t.Fatalf("b finished a's session: %v", err)
	}
	if len(f.vendor.faceCall) != 0 {
		t.Fatal("the vendor was asked to match a face for the wrong user")
	}
	sub, err := f.flow.CompleteLiveness(f.ctx, a)
	must(t, err)
	if sub.Status != kyc.Rejected || sub.Check != kyc.CheckFailed {
		t.Fatalf("%+v", sub)
	}
	if p, _ := f.profiles.Get(f.ctx, a); p.Liveness != kyc.CheckFailed || p.Status != kyc.Rejected {
		t.Fatalf("%+v", p)
	}
	if p, _ := f.profiles.Get(f.ctx, b); p.Liveness == kyc.CheckPassed || p.Liveness == kyc.CheckFailed {
		t.Fatalf("b's profile changed: %+v", p)
	}
	// a can try again with a new session: the old one is spent.
	_, err = f.flow.StartLiveness(f.ctx, a)
	must(t, err)
}

func TestANINUserSwitchesToABVNForLivenessOnPostgres(t *testing.T) {
	f := newLiveFixture(t)
	uid := f.newUser(t)
	_, err := f.flow.SubmitIdentity(f.ctx, uid, kyc.NIN, f.bvn(t, "12"))
	must(t, err)
	if _, err := f.flow.StartLiveness(f.ctx, uid); !errors.Is(err, kyc.ErrBVNRequired) {
		t.Fatalf("nin: %v", err)
	}
	_, err = f.flow.SubmitIdentity(f.ctx, uid, kyc.BVN, f.bvn(t, "12"))
	must(t, err)
	if typ, _, err := postgres.NewIdentifierVault(f.pool).Load(f.ctx, uid); err != nil || typ != kyc.BVN {
		t.Fatalf("stored type %v %v", typ, err)
	}
	if _, err := f.flow.StartLiveness(f.ctx, uid); err != nil {
		t.Fatalf("after switching to a BVN: %v", err)
	}
}
