-- name: log_not_negative
-- The clamp trigger runs before the copy to the log.
SELECT id FROM log WHERE n < 0;
-- name: no_thirteen
-- Broken by every service that inserts 13, if its store really is the one production wires.
SELECT id FROM item WHERE qty = 13;
