// Package split holds the rules of an execution: which statuses exist, which
// moves between them are legal, and how the expected salary date is shown.
// It is pure: no SQL, no provider, no clock of its own.
package split

import (
	"errors"
	"fmt"
)

var (
	// ErrInvalidStatus means the value is not one of the known statuses.
	ErrInvalidStatus = errors.New("unknown status")
	// ErrFinalState means a final status was asked to change. Final states never regress.
	ErrFinalState = errors.New("final status cannot change")
	// ErrIllegalTransition means the move is not allowed even though nothing is final yet.
	ErrIllegalTransition = errors.New("illegal status transition")
)

// Status is the outcome of a whole execution (one salary credit).
type Status string

const (
	// StatusPending means at least one line is waiting on the provider.
	// Pending is not success.
	StatusPending            Status = "pending"
	StatusSuccessful         Status = "successful"
	StatusPartiallyCompleted Status = "partially_completed"
	StatusFailed             Status = "failed"
)

// LineStatus is the outcome of one rule inside an execution.
type LineStatus string

const (
	LinePending    LineStatus = "pending"
	LineSuccessful LineStatus = "successful"
	LineFailed     LineStatus = "failed"
	// LineReversed: the provider paid the transfer and then took it back. It is
	// reached only from successful, and the money is returned to the salary
	// account by a new journal (FR-27).
	LineReversed                 LineStatus = "reversed"
	LineSkippedInsufficientFunds LineStatus = "skipped_insufficient_funds"
)

func (s Status) Valid() bool {
	switch s {
	case StatusPending, StatusSuccessful, StatusPartiallyCompleted, StatusFailed:
		return true
	}
	return false
}

// IsFinal reports whether the status can never change again.
func (s Status) IsFinal() bool { return s.Valid() && s != StatusPending }

func (s LineStatus) Valid() bool {
	switch s {
	case LinePending, LineSuccessful, LineFailed, LineSkippedInsufficientFunds, LineReversed:
		return true
	}
	return false
}

// IsFinal reports whether the status can never change again.
func (s LineStatus) IsFinal() bool { return s.Valid() && s != LinePending }

// CanTransition says whether an execution may move from one status to another.
//
//   - Staying put is always allowed (a replayed event is a no-op, not an error).
//   - Pending may move to any final status.
//   - A final status never changes: ErrFinalState.
func CanTransition(from, to Status) error {
	if !from.Valid() || !to.Valid() {
		return fmt.Errorf("%w: %q -> %q", ErrInvalidStatus, from, to)
	}
	if from == to {
		return nil
	}
	if from.IsFinal() {
		return fmt.Errorf("%w: %s -> %s", ErrFinalState, from, to)
	}
	return nil
}

// CanTransitionLine is CanTransition for one line. A pending line can only end
// as successful or failed. Skipped is decided when the line is created, so it
// is never a later outcome.
//
// Failed is final: a retry keeps the line pending until the provider gives a
// final answer, so it is recorded as an attempt, not as a status change.
//
// The one move out of a final status is successful -> reversed: a provider can
// take back money it paid, and that is a new fact with its own ledger entries,
// not a regression. Reversed itself is final.
func CanTransitionLine(from, to LineStatus) error {
	if !from.Valid() || !to.Valid() {
		return fmt.Errorf("%w: %q -> %q", ErrInvalidStatus, from, to)
	}
	if from == to {
		return nil
	}
	if from == LineSuccessful && to == LineReversed {
		return nil
	}
	if from.IsFinal() {
		return fmt.Errorf("%w: %s -> %s", ErrFinalState, from, to)
	}
	if to == LineSkippedInsufficientFunds || to == LineReversed { // reversed needs a successful line first
		return fmt.Errorf("%w: %s -> %s", ErrIllegalTransition, from, to)
	}
	return nil
}

// DeriveStatus is the execution status that follows from its lines.
//
//   - Any line still pending: Pending.
//   - Every line successful: Successful. No lines at all also counts, as in
//     allocation.Execute (PRD behaviour for "no rules" is still to be confirmed).
//   - No line successful: Failed.
//   - Otherwise: Partially Completed.
//
// A skipped, failed or reversed line is simply "not successful".
func DeriveStatus(lines []LineStatus) (Status, error) {
	pending, successful := 0, 0
	for _, l := range lines {
		switch l {
		case LinePending:
			pending++
		case LineSuccessful:
			successful++
		case LineFailed, LineSkippedInsufficientFunds, LineReversed:
		default:
			return "", fmt.Errorf("%w: line %q", ErrInvalidStatus, l)
		}
	}
	switch {
	case pending > 0:
		return StatusPending, nil
	case successful == len(lines):
		return StatusSuccessful, nil
	case successful == 0:
		return StatusFailed, nil
	default:
		return StatusPartiallyCompleted, nil
	}
}
