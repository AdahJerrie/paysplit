package hibp_test

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"paysplit/internal/platform/hibp"
)

const password = "correct horse 9 battery"

func hashOf(p string) (prefix, suffix string) {
	sum := sha1.Sum([]byte(p))
	full := strings.ToUpper(hex.EncodeToString(sum[:]))
	return full[:5], full[5:]
}

type capture struct {
	path    string
	padding string
	agent   string
	body    string
	status  int
}

func serve(t *testing.T, c *capture) *hibp.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.path, c.padding, c.agent = r.URL.Path, r.Header.Get("Add-Padding"), r.Header.Get("User-Agent")
		if c.status != 0 {
			w.WriteHeader(c.status)
			return
		}
		w.Write([]byte(c.body))
	}))
	t.Cleanup(srv.Close)
	client, err := hibp.New(srv.URL, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// Only five hex characters of the hash may leave this process: not the
// password, and not the rest of the hash.
func TestOnlyTheHashPrefixIsSent(t *testing.T) {
	prefix, suffix := hashOf(password)
	c := &capture{body: suffix + ":42\r\n"}
	client := serve(t, c)
	got, err := client.Breached(context.Background(), password)
	if err != nil || !got {
		t.Fatalf("breached = %v, %v", got, err)
	}
	if c.path != "/range/"+prefix {
		t.Fatalf("asked for %q, want /range/%s", c.path, prefix)
	}
	if strings.Contains(c.path, suffix) || strings.Contains(c.path, password) {
		t.Fatalf("the request carried the password or the whole hash: %q", c.path)
	}
	if len(strings.TrimPrefix(c.path, "/range/")) != 5 {
		t.Fatalf("more than five characters were sent: %q", c.path)
	}
	if c.padding != "true" {
		t.Errorf("Add-Padding = %q: every answer should be the same size", c.padding)
	}
	if c.agent == "" {
		t.Error("the API asks every caller to name itself")
	}
}

func TestMatchingIsCaseInsensitiveAndIgnoresPadding(t *testing.T) {
	_, suffix := hashOf(password)
	cases := []struct {
		name, body string
		want       bool
	}{
		{"found", suffix + ":3", true},
		{"found in lower case", strings.ToLower(suffix) + ":3", true},
		{"found among others", "0000000000000000000000000000000000000:9\n" + suffix + ":1\nFFFF:2", true},
		{"not found", "0000000000000000000000000000000000000:9", false},
		{"padding is not a hit", suffix + ":0", false},
		{"padding with spaces is not a hit", suffix + ":0   ", false},
		{"empty answer", "", false},
		{"a line without a count", suffix, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := serve(t, &capture{body: tc.body})
			got, err := client.Breached(context.Background(), password)
			if err != nil || got != tc.want {
				t.Fatalf("breached = %v (want %v), err = %v", got, tc.want, err)
			}
		})
	}
}

// An error must say what went wrong without repeating the password or any part
// of its hash: these strings reach the log.
func TestErrorsCarryNothingAboutThePassword(t *testing.T) {
	prefix, suffix := hashOf(password)
	client := serve(t, &capture{status: 429})
	_, err := client.Breached(context.Background(), password)
	if err == nil {
		t.Fatal("a 429 was accepted as an answer")
	}
	for _, leak := range []string{password, prefix, suffix} {
		if strings.Contains(err.Error(), leak) {
			t.Fatalf("the error holds %q: %v", leak, err)
		}
	}
}

func TestASlowAnswerIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
	}))
	defer srv.Close()
	client, err := hibp.New(srv.URL, &http.Client{Timeout: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Breached(context.Background(), password); err == nil {
		t.Fatal("a timeout was accepted as an answer")
	}
}

func TestNewChecksTheBaseURL(t *testing.T) {
	if _, err := hibp.New("api.pwnedpasswords.com", nil); err == nil {
		t.Error("a base url without a scheme was accepted")
	}
	c, err := hibp.New("", nil)
	if err != nil || c == nil {
		t.Fatalf("the default base url was refused: %v", err)
	}
}

// An empty password is never asked about; there is nothing to ask.
func TestAnEmptyPasswordAsksNothing(t *testing.T) {
	c := &capture{body: "whatever"}
	client := serve(t, c)
	got, err := client.Breached(context.Background(), "")
	if got || err != nil {
		t.Fatalf("%v %v", got, err)
	}
	if c.path != "" {
		t.Fatalf("a request was made: %q", c.path)
	}
}
