CREATE UNIQUE INDEX IF NOT EXISTS tasks_active_nonce ON tasks(network,sender,length(nonce),nonce)
 WHERE family='evm' AND state<>'CLOSED';
CREATE INDEX IF NOT EXISTS tasks_claim_due ON tasks(due,length(nonce),nonce,created) WHERE state<>'CLOSED';
CREATE INDEX IF NOT EXISTS tasks_queue_open ON tasks(owner_id,network,sender,length(nonce),nonce) WHERE state<>'CLOSED';
CREATE INDEX IF NOT EXISTS tasks_closed_retention ON tasks(coalesce(closed_at,created), id) WHERE state='CLOSED';
CREATE TABLE IF NOT EXISTS versions (
 network text NOT NULL, hash text NOT NULL, task text NOT NULL REFERENCES tasks(id),
 raw text NOT NULL, state text NOT NULL, blockhash text NOT NULL, intent text NOT NULL,
 context_slot integer NOT NULL, last_valid integer NOT NULL, auth blob NOT NULL,
 created integer NOT NULL DEFAULT (CAST(unixepoch('subsec')*1000 AS INTEGER)), PRIMARY KEY(network,hash)
);
CREATE INDEX IF NOT EXISTS versions_task ON versions(task);
CREATE TABLE IF NOT EXISTS providers (
 id text PRIMARY KEY, provider text NOT NULL, network text NOT NULL, secret blob NOT NULL,
 enabled boolean NOT NULL, height integer NOT NULL, progressed integer NOT NULL DEFAULT (CAST(unixepoch('subsec')*1000 AS INTEGER)),
 checked integer NOT NULL DEFAULT (CAST(unixepoch('subsec')*1000 AS INTEGER)), healthy boolean NOT NULL DEFAULT true,
 failures int NOT NULL DEFAULT 0, level int NOT NULL DEFAULT 0, generation integer NOT NULL DEFAULT 0,
 cooldown integer, probe_until integer, last_error text NOT NULL DEFAULT '',
 config_version integer NOT NULL DEFAULT 1
);
CREATE TABLE IF NOT EXISTS deliveries (
 id text PRIMARY KEY, task text NOT NULL REFERENCES tasks(id), hash text NOT NULL,
 round text NOT NULL, provider text NOT NULL, endpoint text NOT NULL, state text NOT NULL,
 detail text NOT NULL DEFAULT '', started integer NOT NULL DEFAULT (CAST(unixepoch('subsec')*1000 AS INTEGER)), latency integer NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS deliveries_task ON deliveries(task,started);
CREATE TABLE IF NOT EXISTS outbox (
 id text PRIMARY KEY, owner_id text NOT NULL, task text NOT NULL REFERENCES tasks(id),
 name text NOT NULL, revision integer NOT NULL, payload blob NOT NULL,
 due integer NOT NULL DEFAULT (CAST(unixepoch('subsec')*1000 AS INTEGER)), sent integer,
 token text, attempts int NOT NULL DEFAULT 0, UNIQUE(task,name,revision)
);
CREATE INDEX IF NOT EXISTS outbox_due ON outbox(due) WHERE sent IS NULL;
CREATE INDEX IF NOT EXISTS outbox_owner_due ON outbox(owner_id,due) WHERE sent IS NULL;
CREATE INDEX IF NOT EXISTS outbox_sent ON outbox(sent) WHERE sent IS NOT NULL;
CREATE TABLE IF NOT EXISTS force_audit (
 task text NOT NULL REFERENCES tasks(id), actor text NOT NULL, reason text NOT NULL, created integer NOT NULL DEFAULT (CAST(unixepoch('subsec')*1000 AS INTEGER))
);
CREATE INDEX IF NOT EXISTS force_audit_task ON force_audit(task);

-- An RPC-observed creation slot can survive a fork which discards the block.
CREATE TABLE IF NOT EXISTS solana_origins (
 task text NOT NULL REFERENCES tasks(id), hash text NOT NULL, slot integer NOT NULL,
 PRIMARY KEY(task,hash)
);

CREATE TABLE IF NOT EXISTS broadcast_events (
 id TEXT PRIMARY KEY, event TEXT NOT NULL, family TEXT NOT NULL, network TEXT NOT NULL,
 hash TEXT NOT NULL, block_key TEXT NOT NULL, tx_hash TEXT NOT NULL,
 due INTEGER NOT NULL DEFAULT 0, attempts INTEGER NOT NULL DEFAULT 0, sent INTEGER, lease TEXT,
 UNIQUE(event,network,hash,block_key)
);
CREATE INDEX IF NOT EXISTS broadcast_events_due ON broadcast_events(due) WHERE sent IS NULL;
CREATE INDEX IF NOT EXISTS broadcast_events_sent ON broadcast_events(sent) WHERE sent IS NOT NULL;
