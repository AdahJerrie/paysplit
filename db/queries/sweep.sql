-- name: ListSweepCandidates :many
-- Credits with no execution, settled inside the window, whose owner is
-- approved and has at least one active rule: what the missed-run sweep can
-- split. Filtering here keeps users who can never be split (unverified, no
-- rules) from filling the batch ahead of those who can.
SELECT c.id, c.user_id, c.settled_at
  FROM salary_credits c
  LEFT JOIN split_executions e ON e.salary_credit_id = c.id
 WHERE e.id IS NULL
   AND c.settled_at >= $1 AND c.settled_at <= $2
   AND EXISTS (SELECT 1 FROM kyc_profiles k WHERE k.user_id = c.user_id AND k.status = 'approved')
   AND EXISTS (SELECT 1 FROM split_rules r WHERE r.user_id = c.user_id AND r.status = 'active' AND r.deleted_at IS NULL)
 ORDER BY c.settled_at, c.id
 LIMIT $3;
