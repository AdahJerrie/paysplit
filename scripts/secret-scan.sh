#!/usr/bin/env bash
# Refuses to pass if a secret looks committed. It is deliberately narrow: it
# looks for the shapes that would be a real leak in this repository, not for
# anything that resembles a key. The tests and .env.example hold obviously fake
# values on purpose, and a scanner that cries about those gets switched off.
#
# Run it with `make secret-scan`; CI runs it on every push.
set -uo pipefail

fail=0
say() {
	echo "secret-scan: $1"
	fail=1
}

tracked() { git ls-files -z "$@"; }

# 1. An environment file must never be committed. This is the likeliest
#    accident by far, and the one that leaks everything at once.
while IFS= read -r -d '' f; do
	case "$f" in
	.env.example) ;;
	*) say "$f is committed; environment files belong only on the machine that runs the app" ;;
	esac
done < <(tracked '.env' '.env.*' '*/.env' '*/.env.*')

# 2. Live keys and private keys. scan <pattern> [pathspec...] searches the
#    tracked files the pathspecs select.
scan() {
	local p=$1
	shift
	# The status of xargs is the last grep's, which says nothing about earlier
	# batches, so go by the output.
	local hits
	# -e marks the pattern, which may itself begin with a dash.
	hits=$(tracked -- "$@" | xargs -0 grep -InE -e "$p" -- 2>/dev/null || true)
	if [ -n "$hits" ]; then
		say "a secret of the shape /$p/ is committed:"
		echo "$hits" | sed 's/^/  /'
	fi
}

# hp_live_sk_ is HePaid's live secret key. A test key (hp_test_sk_) moves no
# money and the live checks need one, so it is not searched for. The tests name
# the live shape on purpose, to prove the guards that refuse it, so they are
# left out of this one pattern; everything below still covers them.
scan 'hp_live_sk_[A-Za-z0-9]' . ':(exclude)*_test.go'
scan '-----BEGIN [A-Z ]*PRIVATE KEY-----' .
scan 'AKIA[0-9A-Z]{16}' .
scan 'xox[baprs]-[A-Za-z0-9-]{10}' .
scan 'gh[pousr]_[A-Za-z0-9]{36}' .

# 3. A real value assigned to one of the variables that must stay out of the
#    repository. An empty value (.env.example) and a placeholder are fine.
while IFS= read -r line; do
	# A file with CRLF endings would otherwise make every empty value look set.
	line=${line%$'\r'}
	value=${line#*=}
	case "$value" in
	'' | '...' | '<'*'>' | 'your-'* | 'changeme'*) continue ;;
	esac
	say "a value is assigned to a secret variable: $line"
done < <(tracked | xargs -0 grep -hIE '^[[:space:]]*(export[[:space:]]+)?(FIELD_ENCRYPTION_KEY|RESEND_API_KEY|HEPAID_SECRET_KEY|HEPAID_WEBHOOK_SECRET|BYTID_API_KEY|DATABASE_URL)=' -- 2>/dev/null |
	grep -vE '=[[:space:]]*(\$|\{\{)' || true)

if [ "$fail" -eq 0 ]; then
	echo "secret-scan: clean"
fi
exit "$fail"
