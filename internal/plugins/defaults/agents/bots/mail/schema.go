package mail

// SQLite application_id ('BOTS') identifying the bot message database.
const application = 1112493139

// SQLite schema for shared bot deliveries, fan-out groups, relayed rosters, loop guard pauses, exchange chains, peer IDs, and bots taken
// off the roster (timestamps in Unix ms).
const schema = `
CREATE TABLE IF NOT EXISTS meta (
  name TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS deliveries (
  id TEXT PRIMARY KEY,
  lane TEXT NOT NULL DEFAULT '',
  target TEXT NOT NULL DEFAULT '',
  peer TEXT NOT NULL DEFAULT '',
  bot TEXT NOT NULL DEFAULT '',
  session TEXT NOT NULL DEFAULT '',
  kind TEXT NOT NULL,
  author TEXT NOT NULL DEFAULT '',
  handle TEXT NOT NULL DEFAULT '',
  name TEXT NOT NULL DEFAULT '',
  origin TEXT NOT NULL DEFAULT '',
  reply_to TEXT NOT NULL DEFAULT '',
  hops INTEGER NOT NULL DEFAULT 0 CHECK (hops >= 0),
  category TEXT NOT NULL,
  message TEXT NOT NULL,
  text TEXT NOT NULL,
  digest TEXT NOT NULL,
  status TEXT NOT NULL,
  reason TEXT NOT NULL DEFAULT '',
  error TEXT NOT NULL DEFAULT '',
  reply TEXT NOT NULL DEFAULT '',
  silent INTEGER NOT NULL DEFAULT 0,
  tries INTEGER NOT NULL DEFAULT 0 CHECK (tries >= 0),
  cuts INTEGER NOT NULL DEFAULT 0 CHECK (cuts >= 0),
  run TEXT NOT NULL DEFAULT '',
  process TEXT NOT NULL DEFAULT '',
  expires_at INTEGER NOT NULL DEFAULT 0,
  stop TEXT NOT NULL DEFAULT '',
  wait_until INTEGER NOT NULL DEFAULT 0,
  answered TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  started_at INTEGER,
  ended_at INTEGER,
  fan TEXT NOT NULL DEFAULT '',
  link TEXT NOT NULL DEFAULT '',
  via TEXT NOT NULL DEFAULT '',
  bearer TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS deliveries_lane ON deliveries (lane, status, created_at);
CREATE INDEX IF NOT EXISTS deliveries_target ON deliveries (target, created_at);
CREATE INDEX IF NOT EXISTS deliveries_author ON deliveries (author, created_at);
CREATE INDEX IF NOT EXISTS deliveries_status ON deliveries (status, expires_at);
CREATE INDEX IF NOT EXISTS deliveries_fan ON deliveries (fan, status);
CREATE INDEX IF NOT EXISTS deliveries_link ON deliveries (link, status, created_at);
CREATE INDEX IF NOT EXISTS deliveries_bearer ON deliveries (bearer, created_at);
CREATE TABLE IF NOT EXISTS fans (
  id TEXT PRIMARY KEY,
  bot TEXT NOT NULL,
  session TEXT NOT NULL DEFAULT '',
  sealed INTEGER NOT NULL DEFAULT 0,
  joined TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS links (
  connection TEXT NOT NULL,
  profile TEXT NOT NULL,
  handle TEXT NOT NULL,
  label TEXT NOT NULL DEFAULT '',
  title TEXT NOT NULL DEFAULT '',
  description TEXT NOT NULL DEFAULT '',
  online INTEGER NOT NULL DEFAULT -1,
  PRIMARY KEY (connection, profile)
);
CREATE TABLE IF NOT EXISTS pauses (
  target TEXT PRIMARY KEY,
  until INTEGER NOT NULL,
  at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS chains (
  bot TEXT PRIMARY KEY,
  hops INTEGER NOT NULL DEFAULT 0 CHECK (hops >= 0),
  sent INTEGER NOT NULL DEFAULT 0 CHECK (sent >= 0),
  quiet TEXT NOT NULL DEFAULT '',
  turn TEXT NOT NULL DEFAULT '',
  author TEXT NOT NULL DEFAULT '',
  waiting TEXT NOT NULL DEFAULT '',
  handed_at INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS chain_asks (
  bot TEXT NOT NULL,
  recipient TEXT NOT NULL,
  digest TEXT NOT NULL,
  PRIMARY KEY (bot, recipient, digest)
);
CREATE TABLE IF NOT EXISTS icebaths (
  profile TEXT NOT NULL,
  peer TEXT NOT NULL,
  icebath TEXT NOT NULL,
  at INTEGER NOT NULL,
  PRIMARY KEY (profile, peer)
);
CREATE TABLE IF NOT EXISTS unlisted (
  profile TEXT PRIMARY KEY,
  handle TEXT NOT NULL,
  removed_at INTEGER NOT NULL
);
`
