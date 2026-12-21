package runnow

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"

	"paysplit/internal/allocation"
	"paysplit/internal/money"
)

// PlanID names the plan a preview showed: the money being split and the
// active rules that would split it. Confirming with the same id means "do what
// I reviewed". Nothing the id covers can change without the id changing, so a
// rule edited, switched off, re-ordered or pointed elsewhere between preview
// and confirm is caught before any money moves.
//
// The id is a fingerprint, not a secret and not a signature: it protects the
// user from a plan that moved under them, not from anyone else.
func PlanID(source, creditID string, amount money.Kobo, rules []allocation.Rule) string {
	type ruleView struct {
		ID, Label, DestType, DestID, Method string
		Amount                              int64
		BPS, Priority                       int
	}
	views := make([]ruleView, 0, len(rules))
	for _, r := range rules {
		views = append(views, ruleView{r.ID, r.DestinationLabel, string(r.DestinationType), r.DestinationID, string(r.Method),
			int64(r.Amount), r.BPS, r.Priority})
	}
	// The order rules were read in is not part of the plan; priority is.
	sort.Slice(views, func(i, j int) bool { return views[i].ID < views[j].ID })
	b, _ := json.Marshal(struct {
		Source, Credit string
		Amount         int64
		Rules          []ruleView
	}{source, creditID, int64(amount), views}) // plain strings and numbers: Marshal cannot fail
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
