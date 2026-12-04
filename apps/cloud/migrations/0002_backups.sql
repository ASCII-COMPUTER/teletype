-- Encrypted backups. Nodes encrypt snapshots of the knowledge base with a key only they
-- (and the network's recovery code) hold; the cloud stores ciphertext in R2 and indexes
-- it here.

-- A network's vault: where its backups go. vault_id and auth_hash are derived from the
-- recovery code's key on the node, so the code alone finds and opens the backups (a
-- restore needs no member node). auth_hash is SHA-256 of the restore token.
CREATE TABLE vaults (
  network_id TEXT PRIMARY KEY REFERENCES networks(id),
  vault_id   TEXT NOT NULL UNIQUE,
  auth_hash  TEXT NOT NULL,
  created_at INTEGER NOT NULL
);

-- One row per stored snapshot; the object is vaults/<vault_id>/<name> in R2.
CREATE TABLE backups (
  vault_id   TEXT NOT NULL,
  name       TEXT NOT NULL,
  size       INTEGER NOT NULL,           -- bytes of ciphertext
  created_at INTEGER NOT NULL,           -- unix seconds
  node_id    TEXT NOT NULL,              -- the member that uploaded it
  entries    INTEGER NOT NULL,           -- as the node said; for display
  digest     TEXT NOT NULL,              -- the node's digest of what it backed up, to skip unchanged ones
  PRIMARY KEY (vault_id, name)
);
