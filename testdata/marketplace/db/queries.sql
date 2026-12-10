-- name: CreateListing :one
INSERT INTO listing (status) VALUES ('draft') RETURNING id;

-- name: GetListing :one
SELECT * FROM listing WHERE id = ?;

-- name: SetListingStatus :exec
UPDATE listing SET status = ? WHERE id = ?;

-- name: MarkListingSold :exec
UPDATE listing SET status = 'sold' WHERE id = ? AND status = 'reserved';

-- name: CreateOffer :one
INSERT INTO offer (listing_id, status) VALUES (?, 'pending') RETURNING id;

-- name: GetOffer :one
SELECT * FROM offer WHERE id = ?;

-- name: SetOfferStatus :exec
UPDATE offer SET status = ? WHERE id = ?;

-- name: RejectPendingOffers :exec
UPDATE offer SET status = 'rejected' WHERE listing_id = ? AND status = 'pending';

-- name: CreateEscrow :one
INSERT INTO escrow (offer_id, status) VALUES (?, 'held') RETURNING id;

-- name: GetEscrow :one
SELECT * FROM escrow WHERE id = ?;

-- name: GetEscrowByOffer :one
SELECT * FROM escrow WHERE offer_id = ?;

-- name: SetEscrowStatus :exec
UPDATE escrow SET status = ? WHERE id = ?;

-- name: CloseAcceptedOffers :exec
UPDATE offer SET status = 'withdrawn' WHERE listing_id = ? AND status = 'accepted';
