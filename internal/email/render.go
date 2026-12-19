package email

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"paysplit/internal/money"
	"paysplit/internal/secret"
)

// Render builds the subject and plain-text body for a job. Plain text only:
// there is no markup for a name or a value to break out of.
func Render(j Job, r Recipient, baseURL string) (subject, text string, err error) {
	hello := "Hi " + oneLine(r.FirstName) + ","
	if oneLine(r.FirstName) == "" {
		hello = "Hello,"
	}
	body := func(lines ...string) string {
		return hello + "\n\n" + strings.Join(lines, "\n") + "\n\n- PaySplit\n"
	}
	switch j.Template {
	case "verify_email":
		link, mins, err := tokenLink(j, baseURL, "verify-email")
		if err != nil {
			return "", "", err
		}
		return "Confirm your email address", body(
			"Confirm your email address to finish creating your PaySplit account:", link,
			fmt.Sprintf("This link works for %d minutes. If you did not sign up, ignore this email.", mins)), nil
	case "reset_password":
		link, mins, err := tokenLink(j, baseURL, "reset-password")
		if err != nil {
			return "", "", err
		}
		return "Reset your password", body(
			"Use this link to choose a new password:", link,
			fmt.Sprintf("This link works for %d minutes. If you did not ask for it, ignore this email; your password has not changed.", mins)), nil
	case "password_changed":
		return "Your password was changed", body(
			"The password on your PaySplit account was just changed and you were signed out everywhere.",
			"If this was not you, reset your password now and contact support."), nil
	case "salary_received":
		amt, err := naira(j, "amount_kobo")
		if err != nil {
			return "", "", err
		}
		return "Salary received", body(amt + " arrived in your salary account."), nil
	case "transfer_reversed":
		amt, err := naira(j, "amount_kobo")
		if err != nil {
			return "", "", err
		}
		return "A transfer was reversed", body(
			"A transfer of " + amt + " did not reach its destination and the money is back in your salary account."), nil
	case "transfer_failed":
		amt, err := naira(j, "amount_kobo")
		if err != nil {
			return "", "", err
		}
		return "A transfer failed", body(
			"A transfer of " + amt + " could not be sent. The money has stayed in your salary account."), nil
	case "insufficient_funds":
		want, err := naira(j, "requested_kobo")
		if err != nil {
			return "", "", err
		}
		have, err := naira(j, "available_kobo")
		if err != nil {
			return "", "", err
		}
		if j.Data["reason"] == "transfer_limit" {
			return "A transfer was skipped: limit reached", body(
				"One of your rules would have sent "+want+", but your transfer limit only leaves room for "+have+", so it was skipped.",
				"The money stays in your salary account. Your other rules ran as usual."), nil
		}
		return "A split was skipped", body(
			"One of your rules needed "+want+" but only "+have+" was left, so it was skipped.",
			"Your other rules ran as usual."), nil
	case "beneficiary_changed":
		bank, err := textField(j, "bank")
		if err != nil {
			return "", "", err
		}
		last4, err := textField(j, "account_last4")
		if err != nil {
			return "", "", err
		}
		return "A beneficiary's bank details changed", body(
			"The bank details of one of your beneficiaries were just changed to "+bank+" "+secret.Mask(last4)+".",
			"Any future split to that beneficiary will go to the new account.",
			"If this was not you, sign in and change it back, then reset your password."), nil
	}
	return "", "", ErrUnknownTemplate
}

// textField reads a one-line string from the job's data.
func textField(j Job, key string) (string, error) {
	s, _ := j.Data[key].(string)
	if s = oneLine(s); s == "" {
		return "", ErrBadJob
	}
	return s, nil
}

// tokenLink builds the link for a one-time token. The token goes in the query
// string, escaped; baseURL has no trailing slash (config guarantees it).
func tokenLink(j Job, baseURL, page string) (link string, minutes int64, err error) {
	tok, ok := j.Data["token"].(string)
	if !ok || tok == "" {
		return "", 0, ErrBadJob
	}
	minutes, err = intField(j, "expires_in_minutes")
	if err != nil {
		return "", 0, err
	}
	return strings.TrimRight(baseURL, "/") + "/" + page + "?token=" + url.QueryEscape(tok), minutes, nil
}

func naira(j Job, key string) (string, error) {
	k, err := intField(j, key)
	if err != nil || k < 0 {
		return "", ErrBadJob
	}
	return "₦" + money.FormatNaira(money.Kobo(k)), nil
}

func intField(j Job, key string) (int64, error) {
	n, ok := j.Data[key].(json.Number)
	if !ok {
		return 0, ErrBadJob
	}
	v, err := n.Int64()
	if err != nil {
		return 0, ErrBadJob
	}
	return v, nil
}
