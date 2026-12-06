CREATE TABLE tag (
  id   TEXT PRIMARY KEY,
  name TEXT NOT NULL
);

CREATE TABLE item (
  id     UUID PRIMARY KEY,
  status TEXT NOT NULL,
  stock  INTEGER NOT NULL
);

CREATE TABLE item_tag (
  item_id UUID NOT NULL REFERENCES item(id),
  tag_id  TEXT NOT NULL REFERENCES tag(id),
  active  INTEGER NOT NULL CHECK (active IN (0, 1)),
  PRIMARY KEY (item_id, tag_id)
);
