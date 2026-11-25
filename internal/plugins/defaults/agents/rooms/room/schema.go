package room

// Id the file of the rooms carries in its header, ROOM, which tells it from the files of other programs
const application = 1380929357

// Tables and indexes of the file of the rooms, each made where it is missing; the shape sqlitex keeps the file in is read from them.
// Every time is whole milliseconds since 1970. The rooms, their logs, who runs their replies and what the policy and the files keep
// of them are one file, so one write changes them together and a room that goes takes everything of it along
const schema = `
CREATE TABLE IF NOT EXISTS meta (
  name TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS rooms (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  members TEXT NOT NULL,
  authority TEXT NOT NULL,
  epoch INTEGER NOT NULL DEFAULT 1 CHECK (epoch >= 1),
  next_seq INTEGER NOT NULL DEFAULT 1 CHECK (next_seq >= 1),
  event_bytes INTEGER NOT NULL DEFAULT 0 CHECK (event_bytes >= 0),
  revision INTEGER NOT NULL DEFAULT 1 CHECK (revision >= 1),
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  disbanded_at INTEGER
);
CREATE TABLE IF NOT EXISTS retired (
  room_id TEXT PRIMARY KEY,
  retired_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS events (
  room_id TEXT NOT NULL REFERENCES rooms(id),
  seq INTEGER NOT NULL CHECK (seq >= 1),
  id TEXT NOT NULL,
  kind TEXT NOT NULL,
  actor TEXT NOT NULL,
  epoch INTEGER NOT NULL CHECK (epoch >= 1),
  payload TEXT NOT NULL,
  thread TEXT NOT NULL DEFAULT '',
  discussion TEXT NOT NULL DEFAULT '',
  task TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  PRIMARY KEY (room_id, seq),
  UNIQUE (room_id, id)
);
CREATE TABLE IF NOT EXISTS leases (
  room_id TEXT PRIMARY KEY REFERENCES rooms(id),
  authority TEXT NOT NULL,
  epoch INTEGER NOT NULL CHECK (epoch >= 1),
  process TEXT NOT NULL,
  generation INTEGER NOT NULL CHECK (generation >= 1),
  expires_at INTEGER NOT NULL,
  acquired_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  released_at INTEGER
);
CREATE TABLE IF NOT EXISTS tasks (
  room_id TEXT NOT NULL REFERENCES rooms(id),
  id TEXT NOT NULL,
  thread_id TEXT NOT NULL,
  turn_id TEXT NOT NULL,
  source_seq INTEGER NOT NULL CHECK (source_seq >= 1),
  work TEXT NOT NULL,
  digest TEXT NOT NULL,
  status TEXT NOT NULL CHECK (status IN ('queued', 'running', 'stopping', 'indeterminate', 'deferred', 'settled', 'failed', 'cancelled')),
  generation INTEGER NOT NULL DEFAULT 0 CHECK (generation >= 0),
  cancels INTEGER NOT NULL DEFAULT 0 CHECK (cancels >= 0),
  run_authority TEXT,
  run_process TEXT,
  run_lease INTEGER,
  cancel_id TEXT,
  settlement_id TEXT,
  settlement TEXT,
  result TEXT,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  started_at INTEGER,
  ended_at INTEGER,
  lost_at INTEGER,
  PRIMARY KEY (room_id, id),
  UNIQUE (room_id, thread_id, turn_id)
);
CREATE TABLE IF NOT EXISTS asks (
  room_id TEXT NOT NULL REFERENCES rooms(id),
  member_id TEXT NOT NULL,
  task_id TEXT NOT NULL,
  generation INTEGER NOT NULL CHECK (generation >= 1),
  session TEXT NOT NULL,
  request TEXT NOT NULL,
  command TEXT NOT NULL DEFAULT '',
  reason TEXT NOT NULL DEFAULT '',
  title TEXT NOT NULL DEFAULT '',
  choices TEXT NOT NULL DEFAULT '[]',
  asked_at INTEGER NOT NULL,
  deadline INTEGER,
  choice TEXT NOT NULL DEFAULT '',
  answered_at INTEGER,
  PRIMARY KEY (room_id, member_id)
);
CREATE TABLE IF NOT EXISTS sessions (
  session TEXT PRIMARY KEY,
  room_id TEXT NOT NULL REFERENCES rooms(id),
  member_id TEXT NOT NULL,
  seated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS stalls (
  room_id TEXT PRIMARY KEY REFERENCES rooms(id),
  failures INTEGER NOT NULL DEFAULT 0 CHECK (failures >= 0),
  stalled INTEGER NOT NULL DEFAULT 0 CHECK (stalled IN (0, 1)),
  error TEXT NOT NULL DEFAULT '',
  updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS capacity (
  one INTEGER PRIMARY KEY CHECK (one = 1),
  events INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS cursors (
  room_id TEXT PRIMARY KEY,
  through_seq INTEGER NOT NULL DEFAULT 0,
  stopped_seq INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS threads (
  room_id TEXT NOT NULL,
  thread TEXT NOT NULL,
  discussion TEXT NOT NULL,
  user_seq INTEGER NOT NULL,
  PRIMARY KEY (room_id, thread)
);
CREATE TABLE IF NOT EXISTS active (
  room_id TEXT NOT NULL,
  seq INTEGER NOT NULL,
  thread TEXT NOT NULL,
  discussion TEXT NOT NULL,
  kind TEXT NOT NULL,
  PRIMARY KEY (room_id, seq)
);
CREATE TABLE IF NOT EXISTS watermarks (
  room_id TEXT NOT NULL,
  thread TEXT NOT NULL,
  member_id TEXT NOT NULL,
  seen_seq INTEGER NOT NULL,
  PRIMARY KEY (room_id, thread, member_id)
);
CREATE TABLE IF NOT EXISTS publications (
  room_id TEXT NOT NULL,
  task_id TEXT NOT NULL,
  kind TEXT NOT NULL,
  generation INTEGER NOT NULL DEFAULT 0,
  seq INTEGER NOT NULL,
  PRIMARY KEY (room_id, task_id, kind, generation)
);
CREATE TABLE IF NOT EXISTS transcript (
  room_id TEXT NOT NULL,
  thread TEXT NOT NULL,
  seq INTEGER NOT NULL,
  kind TEXT NOT NULL,
  settled_seq INTEGER,
  PRIMARY KEY (room_id, thread, seq)
);
CREATE TABLE IF NOT EXISTS blobs (
  id TEXT PRIMARY KEY,
  sha256 TEXT NOT NULL UNIQUE,
  size INTEGER NOT NULL CHECK (size > 0),
  refs INTEGER NOT NULL CHECK (refs > 0),
  created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS attachments (
  id TEXT PRIMARY KEY,
  upload_id TEXT NOT NULL,
  room_id TEXT NOT NULL,
  event_id TEXT,
  kind TEXT NOT NULL,
  name TEXT NOT NULL,
  size INTEGER NOT NULL CHECK (size > 0),
  mime TEXT NOT NULL,
  sha256 TEXT NOT NULL,
  blob_id TEXT NOT NULL REFERENCES blobs(id),
  recipients TEXT NOT NULL DEFAULT '[]',
  shown INTEGER NOT NULL DEFAULT 0 CHECK (shown IN (0, 1)),
  state TEXT NOT NULL CHECK (state IN ('uploaded', 'committed', 'disbanded')),
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  expires_at INTEGER,
  UNIQUE (room_id, upload_id)
);
CREATE TABLE IF NOT EXISTS links (
  room_id TEXT NOT NULL REFERENCES rooms(id),
  member_id TEXT NOT NULL,
  url TEXT NOT NULL,
  grant_token TEXT NOT NULL,
  catalog TEXT NOT NULL,
  status TEXT NOT NULL CHECK (status IN ('ready', 'unavailable', 'reauthorize')),
  error TEXT NOT NULL DEFAULT '',
  updated_at INTEGER NOT NULL,
  PRIMARY KEY (room_id, member_id)
);
CREATE TABLE IF NOT EXISTS receipts (
  room_id TEXT NOT NULL REFERENCES rooms(id),
  task_id TEXT NOT NULL,
  generation INTEGER NOT NULL CHECK (generation >= 1),
  member_id TEXT NOT NULL,
  authority TEXT NOT NULL,
  epoch INTEGER NOT NULL CHECK (epoch >= 1),
  installation TEXT NOT NULL,
  profile TEXT NOT NULL,
  run_id TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  PRIMARY KEY (room_id, task_id, generation)
);
CREATE TABLE IF NOT EXISTS guests (
  room_id TEXT NOT NULL,
  member_id TEXT NOT NULL,
  profile TEXT NOT NULL,
  home TEXT NOT NULL,
  authority TEXT NOT NULL,
  epoch INTEGER NOT NULL CHECK (epoch >= 1),
  expires_at INTEGER NOT NULL,
  revoked_at INTEGER,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  PRIMARY KEY (room_id, member_id, profile)
);
CREATE TABLE IF NOT EXISTS revoked (
  scope TEXT PRIMARY KEY,
  before_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS guest_runs (
  scope TEXT NOT NULL,
  task_id TEXT NOT NULL,
  generation INTEGER NOT NULL CHECK (generation >= 1),
  run_id TEXT NOT NULL UNIQUE,
  origin TEXT NOT NULL,
  profile TEXT NOT NULL,
  room_id TEXT NOT NULL,
  member_id TEXT NOT NULL,
  epoch INTEGER NOT NULL,
  digest TEXT NOT NULL,
  status TEXT NOT NULL,
  session TEXT NOT NULL DEFAULT '',
  output TEXT NOT NULL DEFAULT '',
  error TEXT NOT NULL DEFAULT '',
  cause TEXT NOT NULL DEFAULT '',
  halt TEXT NOT NULL DEFAULT '',
  files TEXT NOT NULL DEFAULT '[]',
  approvals TEXT NOT NULL DEFAULT '[]',
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL,
  PRIMARY KEY (scope, task_id, generation)
);
CREATE TABLE IF NOT EXISTS guest_files (
  id TEXT PRIMARY KEY,
  scope TEXT NOT NULL,
  direction TEXT NOT NULL CHECK (direction IN ('in', 'out')),
  run_id TEXT NOT NULL DEFAULT '',
  ordinal INTEGER NOT NULL DEFAULT 0,
  name TEXT NOT NULL,
  kind TEXT NOT NULL,
  mime TEXT NOT NULL,
  size INTEGER NOT NULL CHECK (size > 0),
  sha256 TEXT NOT NULL,
  received INTEGER NOT NULL DEFAULT 0,
  complete INTEGER NOT NULL DEFAULT 0 CHECK (complete IN (0, 1)),
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS shares (
  room_id TEXT NOT NULL REFERENCES rooms(id),
  profile TEXT NOT NULL,
  peer TEXT NOT NULL,
  pushed_seq INTEGER NOT NULL DEFAULT 0 CHECK (pushed_seq >= 0),
  removing INTEGER NOT NULL DEFAULT 0 CHECK (removing IN (0, 1)),
  error TEXT NOT NULL DEFAULT '',
  synced_at INTEGER,
  created_at INTEGER NOT NULL,
  PRIMARY KEY (room_id, profile, peer)
);
CREATE TABLE IF NOT EXISTS replicas (
  room_id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  members TEXT NOT NULL,
  authority TEXT NOT NULL,
  epoch INTEGER NOT NULL CHECK (epoch >= 1),
  last_seq INTEGER NOT NULL DEFAULT 0 CHECK (last_seq >= 0),
  latest_seq INTEGER NOT NULL DEFAULT 0,
  event_bytes INTEGER NOT NULL DEFAULT 0,
  home TEXT NOT NULL,
  label TEXT NOT NULL,
  url TEXT NOT NULL DEFAULT '',
  profile TEXT NOT NULL,
  status TEXT NOT NULL DEFAULT '',
  work TEXT NOT NULL DEFAULT '',
  disbanded_at INTEGER,
  synced_at INTEGER NOT NULL,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS replica_events (
  room_id TEXT NOT NULL,
  seq INTEGER NOT NULL CHECK (seq >= 1),
  id TEXT NOT NULL,
  kind TEXT NOT NULL,
  actor TEXT NOT NULL,
  epoch INTEGER NOT NULL CHECK (epoch >= 1),
  payload TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  PRIMARY KEY (room_id, seq)
);
CREATE TABLE IF NOT EXISTS outbox (
  id TEXT PRIMARY KEY,
  ordinal INTEGER NOT NULL,
  room_id TEXT NOT NULL,
  op TEXT NOT NULL,
  params TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  acked INTEGER NOT NULL DEFAULT 0 CHECK (acked IN (0, 1)),
  error TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS replica_files (
  room_id TEXT NOT NULL,
  event_id TEXT NOT NULL,
  file_id TEXT NOT NULL,
  kind TEXT NOT NULL,
  name TEXT NOT NULL,
  mime TEXT NOT NULL,
  size INTEGER NOT NULL CHECK (size > 0),
  sha256 TEXT NOT NULL,
  data BLOB NOT NULL,
  created_at INTEGER NOT NULL,
  PRIMARY KEY (room_id, event_id, file_id)
);
CREATE TABLE IF NOT EXISTS replica_uploads (
  room_id TEXT NOT NULL,
  file_id TEXT NOT NULL,
  upload_id TEXT NOT NULL,
  kind TEXT NOT NULL,
  name TEXT NOT NULL,
  mime TEXT NOT NULL,
  size INTEGER NOT NULL CHECK (size > 0),
  sha256 TEXT NOT NULL,
  data BLOB NOT NULL,
  created_at INTEGER NOT NULL,
  PRIMARY KEY (room_id, file_id)
);
CREATE TABLE IF NOT EXISTS work (
  room_id TEXT NOT NULL,
  authority TEXT NOT NULL,
  epoch INTEGER NOT NULL CHECK (epoch >= 1),
  revision INTEGER NOT NULL CHECK (revision >= 1),
  digest TEXT NOT NULL,
  record TEXT NOT NULL,
  captured_at INTEGER NOT NULL,
  PRIMARY KEY (room_id, authority, epoch)
);
CREATE INDEX IF NOT EXISTS rooms_listed ON rooms(updated_at DESC, id);
CREATE UNIQUE INDEX IF NOT EXISTS guest_files_in ON guest_files(scope, sha256) WHERE direction = 'in';
CREATE UNIQUE INDEX IF NOT EXISTS guest_files_out ON guest_files(scope, run_id, ordinal) WHERE direction = 'out';
CREATE INDEX IF NOT EXISTS guest_files_expiry ON guest_files(expires_at);
CREATE INDEX IF NOT EXISTS outbox_room ON outbox(room_id, acked, ordinal);
CREATE INDEX IF NOT EXISTS events_thread ON events(room_id, thread, seq) WHERE kind = 'message.user';
CREATE INDEX IF NOT EXISTS events_discussion ON events(room_id, discussion, seq) WHERE discussion != '';
CREATE INDEX IF NOT EXISTS events_task ON events(room_id, task, seq) WHERE task != '';
CREATE INDEX IF NOT EXISTS tasks_status ON tasks(room_id, status, source_seq, created_at, id);
CREATE INDEX IF NOT EXISTS sessions_member ON sessions(room_id, member_id, seated_at);
CREATE INDEX IF NOT EXISTS threads_pending ON threads(room_id, user_seq, thread);
CREATE INDEX IF NOT EXISTS active_discussion ON active(room_id, discussion, seq);
CREATE INDEX IF NOT EXISTS attachments_room ON attachments(room_id, state, created_at);
CREATE INDEX IF NOT EXISTS attachments_expiry ON attachments(expires_at);
CREATE INDEX IF NOT EXISTS attachments_event ON attachments(room_id, event_id);
`
