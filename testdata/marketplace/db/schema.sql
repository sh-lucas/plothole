CREATE TABLE listing (
  id     INTEGER PRIMARY KEY,
  status TEXT NOT NULL DEFAULT 'draft'
         CHECK (status IN ('draft', 'active', 'reserved', 'sold', 'withdrawn'))
);

CREATE TABLE offer (
  id         INTEGER PRIMARY KEY,
  listing_id INTEGER NOT NULL REFERENCES listing (id),
  status     TEXT NOT NULL DEFAULT 'pending'
             CHECK (status IN ('pending', 'accepted', 'rejected', 'withdrawn'))
);

CREATE TABLE escrow (
  id       INTEGER PRIMARY KEY,
  offer_id INTEGER NOT NULL UNIQUE REFERENCES offer (id),
  status   TEXT NOT NULL DEFAULT 'held'
           CHECK (status IN ('held', 'disputed', 'released', 'refunded'))
);
