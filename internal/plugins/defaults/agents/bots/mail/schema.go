package mail

// Id the file of the bots carries in its header, BOTS, which tells it from the files of other programs
const application = 1112493139

// Tables and indexes of the file of the bots, each made where it is missing. The shape sqlitex keeps the file in is read from them. Every
// time is whole milliseconds since 1970. The deliveries between the bots of every profile, the pauses of their loop guards, the exchanges
// their bots are in and the ids the peers of each profile told are one file, as a delivery goes from one profile to another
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
  ended_at INTEGER
);
CREATE INDEX IF NOT EXISTS deliveries_lane ON deliveries (lane, status, created_at);
CREATE INDEX IF NOT EXISTS deliveries_target ON deliveries (target, created_at);
CREATE INDEX IF NOT EXISTS deliveries_author ON deliveries (author, created_at);
CREATE INDEX IF NOT EXISTS deliveries_status ON deliveries (status, expires_at);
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
`
