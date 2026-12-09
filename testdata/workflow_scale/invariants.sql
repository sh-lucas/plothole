-- name: paid_requires_completed_assignment
-- A paid ticket must always have at least one completed assignment.
SELECT t.id FROM ticket t
WHERE t.status = 'paid'
  AND NOT EXISTS (
    SELECT 1 FROM assignment a
    WHERE a.ticket_id = t.id AND a.status = 'completed'
  );

-- name: paid_is_final
-- Once a ticket is paid, it never leaves paid status.
SELECT t.id FROM ticket t
JOIN pre.ticket o ON o.id = t.id
WHERE o.status = 'paid' AND t.status <> 'paid';
