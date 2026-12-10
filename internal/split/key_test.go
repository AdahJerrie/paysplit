package split_test

import (
	"errors"
	"testing"

	"paysplit/internal/split"
)

func TestLineIdempotencyKey(t *testing.T) {
	const credit, rule = "6f1c2f0e-0000-4000-8000-000000000001", "9a7d1b44-0000-4000-8000-000000000002"

	a, err := split.LineIdempotencyKey(credit, rule)
	if err != nil {
		t.Fatal(err)
	}
	b, err := split.LineIdempotencyKey(credit, rule)
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatalf("not deterministic: %q vs %q", a, b)
	}

	other, _ := split.LineIdempotencyKey(credit, "another-rule")
	otherCredit, _ := split.LineIdempotencyKey("another-credit", rule)
	swapped, _ := split.LineIdempotencyKey(rule, credit)
	for name, k := range map[string]string{"other rule": other, "other credit": otherCredit, "swapped": swapped} {
		if k == a {
			t.Errorf("%s produced the same key %q", name, k)
		}
	}
}

func TestLineIdempotencyKeyRejectsEmptyParts(t *testing.T) {
	tests := []struct{ name, credit, rule string }{
		{"no credit", "", "r"},
		{"no rule", "c", ""},
		{"blank credit", "  ", "r"},
		{"neither", "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if k, err := split.LineIdempotencyKey(tc.credit, tc.rule); !errors.Is(err, split.ErrEmptyKeyPart) || k != "" {
				t.Fatalf("got %q, %v; want ErrEmptyKeyPart", k, err)
			}
		})
	}
}

func TestTransferReference(t *testing.T) {
	key, _ := split.LineIdempotencyKey("6f1c2f0e-0000-4000-8000-000000000001", "9a7d1b44-0000-4000-8000-000000000002")
	ref := split.TransferReference(key)
	if len(ref) != 35 || ref[:3] != "ps_" {
		t.Fatalf("reference %q", ref)
	}
	if again := split.TransferReference(key); again != ref {
		t.Fatalf("not deterministic: %q vs %q", again, ref)
	}
	other, _ := split.LineIdempotencyKey("6f1c2f0e-0000-4000-8000-000000000001", "another-rule")
	if split.TransferReference(other) == ref {
		t.Fatal("different lines share a reference")
	}
	// Fixed vector (sha256sum of "split:a:b"), so the Go function and the SQL
	// index expression 'ps_' || left(encode(sha256(convert_to(key,'UTF8')),'hex'),32)
	// stay in step.
	if got := split.TransferReference("split:a:b"); got != "ps_00bd2cdfa320a59f32cedb825249f6d0" {
		t.Fatalf("got %q", got)
	}
}
