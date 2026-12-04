-- Networks are the accounts. The cloud keeps only what membership entries prove (who
-- admitted whom, which devices are paired), never names, addresses or other KB content.

CREATE TABLE networks (
  id         TEXT PRIMARY KEY,
  founder    TEXT NOT NULL,          -- node ID ("tt1...") whose key and nonce hash to id
  created_at INTEGER NOT NULL        -- unix seconds, when the cloud first heard of it
);

-- One row per verified membership fact. kind: 'member' (author admitted subject, a node
-- ID), 'paired' (author paired subject, a device key in hex), 'revoked' (author unpaired
-- subject). Facts by non-members are kept out by the API.
CREATE TABLE facts (
  network_id TEXT NOT NULL REFERENCES networks(id),
  kind       TEXT NOT NULL,
  author     TEXT NOT NULL,
  subject    TEXT NOT NULL,
  PRIMARY KEY (network_id, kind, author, subject)
);

-- Members using the hosted relay. A seat unused for SEAT_IDLE_DAYS lapses.
CREATE TABLE seats (
  network_id TEXT NOT NULL REFERENCES networks(id),
  node_id    TEXT NOT NULL,
  since      INTEGER NOT NULL,
  last_seen  INTEGER NOT NULL,
  PRIMARY KEY (network_id, node_id)
);

-- What a network has paid for, on top of the free seats. Written by billing (or by hand).
CREATE TABLE entitlements (
  network_id  TEXT PRIMARY KEY REFERENCES networks(id),
  plan        TEXT NOT NULL DEFAULT 'free',
  status      TEXT NOT NULL DEFAULT 'active',
  relay_nodes INTEGER NOT NULL DEFAULT 0,    -- paid seats, on top of FREE_RELAY_NODES
  source      TEXT,                          -- e.g. 'polar', 'manual'
  ref         TEXT,                          -- e.g. the provider's subscription ID
  updated_at  INTEGER NOT NULL
);
