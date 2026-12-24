package email

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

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
		if CategoryOf(j.Template) != "" {
			lines = append(lines, "", "You can turn emails like this off in your notification settings (PATCH /me/notification-preferences).")
		}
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
	case "transfer_receipt":
		amt, err := naira(j, "amount_kobo")
		if err != nil {
			return "", "", err
		}
		lines := []string{"Receipt for a transfer from your salary split:", "Amount: " + amt}
		if to := optText(j, "destination_name"); to != "" {
			lines = append(lines, "To: "+to)
		}
		if rule := optText(j, "rule_name"); rule != "" {
			lines = append(lines, "Rule: "+rule)
		}
		return "Receipt: " + amt + " sent", body(lines...), nil
	case "split_completed":
		return splitCompleted(j, body)
	case "kyc_result":
		switch j.Data["status"] {
		case "approved":
			return "Your identity is verified", body(
				"Your identity check is complete and your account is approved.",
				"You can now set up your salary account and split rules."), nil
		case "rejected":
			return "We could not verify your identity", body(
				"Your identity check did not pass, so your account stays locked.",
				"Sign in to see what happened and what you can do next."), nil
		}
		return "", "", ErrBadJob
	case "new_login":
		when, err := whenField(j, "at")
		if err != nil {
			return "", "", err
		}
		net, err := textField(j, "network")
		if err != nil {
			return "", "", err
		}
		return "New sign-in to your account", body(
			"Your PaySplit account was just signed in to from a network we had not seen before.",
			"When: "+when, "Network: "+net,
			"If this was you, you can ignore this email.",
			"If it was not you, reset your password now: that signs out every device."), nil
	case "monthly_summary":
		month, err := monthField(j, "month")
		if err != nil {
			return "", "", err
		}
		got, err := naira(j, "received_kobo")
		if err != nil {
			return "", "", err
		}
		moved, err := naira(j, "moved_kobo")
		if err != nil {
			return "", "", err
		}
		n, err := intField(j, "credits")
		if err != nil || n < 0 {
			return "", "", ErrBadJob
		}
		pay := "payment"
		if n != 1 {
			pay = "payments"
		}
		return "Your PaySplit summary for " + month, body(
			fmt.Sprintf("Here is your month, %s:", month),
			fmt.Sprintf("Salary received: %s (%d %s)", got, n, pay),
			"Moved out by your rules: "+moved), nil
	case "split_reminder":
		date, err := dateField(j, "date")
		if err != nil {
			return "", "", err
		}
		return "Your salary is expected on " + date, body(
			"Your salary is expected on "+date+".",
			"Your active split rules will run when it arrives. Check them now if anything has changed."), nil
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

// splitCompleted words the email for a finished split. The counts come from
// the lookup made when the email is sent; without them the email is still true.
func splitCompleted(j Job, body func(...string) string) (string, string, error) {
	status, _ := j.Data["status"].(string)
	head := "Your salary split is done"
	switch status {
	case "successful":
	case "partially_completed":
		head = "Your salary split is done, with some rules not paid"
	case "failed":
		head = "Your salary split did not pay anything"
	default:
		return "", "", ErrBadJob
	}
	lines := []string{head + "."}
	paid, e1 := intField(j, "paid")
	total, e2 := intField(j, "total")
	if e1 == nil && e2 == nil {
		lines = append(lines, fmt.Sprintf("Transfers paid: %d of %d", paid, total))
	}
	if got, err := naira(j, "credited_kobo"); err == nil {
		lines = append(lines, "Salary received: "+got)
	}
	if moved, err := naira(j, "moved_kobo"); err == nil {
		lines = append(lines, "Moved out: "+moved)
	}
	if status != "successful" {
		lines = append(lines, "Sign in to see which rules were skipped or failed. Money that was not sent stays in your salary account.")
	}
	return head, body(lines...), nil
}

// optText is textField for a value that may be missing.
func optText(j Job, key string) string {
	s, _ := j.Data[key].(string)
	return oneLine(s)
}

var wat = time.FixedZone("WAT", 3600)

// whenField reads an RFC 3339 time and shows it in West Africa Time.
func whenField(j Job, key string) (string, error) {
	s, _ := j.Data[key].(string)
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return "", ErrBadJob
	}
	return t.In(wat).Format("2 Jan 2006, 15:04") + " WAT", nil
}

// dateField reads a YYYY-MM-DD date.
func dateField(j Job, key string) (string, error) {
	s, _ := j.Data[key].(string)
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return "", ErrBadJob
	}
	return t.Format("2 January 2006"), nil
}

// monthField reads YYYY-MM.
func monthField(j Job, key string) (string, error) {
	s, _ := j.Data[key].(string)
	t, err := time.Parse("2006-01", s)
	if err != nil {
		return "", ErrBadJob
	}
	return t.Format("January 2006"), nil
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
