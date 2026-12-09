package room

// application is the id in the rooms file header, the ASCII letters ROOM. It sets the rooms file apart from files that other programs
// write
const application = 1380929357

// schema declares every table, index and trigger in the rooms file, and the store makes each missing object when it opens the file.
// sqlitex reads the file shape from these statements. Every time is in milliseconds since 1970. Rooms, room logs, room owners, the
// replies that members owe, the lease holders, the policy records, the work records and the room files all live in one file, so one
// write changes them together and a room that goes takes every row it has with it. The work tables follow the room row through their
// cascading links, and their triggers keep the work records bounded and keep a record that is no longer current unchanged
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
  profile TEXT NOT NULL DEFAULT '',
  scope TEXT NOT NULL DEFAULT '',
  trace TEXT NOT NULL DEFAULT '',
  security TEXT NOT NULL DEFAULT '',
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
  session TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL,
  PRIMARY KEY (room_id, task_id, generation)
);
CREATE TABLE IF NOT EXISTS owed (
  room_id TEXT NOT NULL,
  member_id TEXT NOT NULL,
  digest TEXT NOT NULL,
  url TEXT NOT NULL,
  grant_token TEXT NOT NULL,
  expires_at INTEGER NOT NULL,
  attempts INTEGER NOT NULL DEFAULT 0,
  next_at INTEGER NOT NULL,
  created_at INTEGER NOT NULL,
  held INTEGER NOT NULL DEFAULT 0 CHECK (held IN (0, 1)),
  PRIMARY KEY (room_id, member_id, digest)
);
CREATE TABLE IF NOT EXISTS owners (
  room_id TEXT PRIMARY KEY,
  owner TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS transports (
  session TEXT PRIMARY KEY,
  binding TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS homes (
  room_id TEXT NOT NULL,
  member_id TEXT NOT NULL,
  home TEXT NOT NULL,
  ordinal INTEGER NOT NULL,
  PRIMARY KEY (room_id, member_id, home)
);
CREATE TABLE IF NOT EXISTS attempt_homes (
  room_id TEXT NOT NULL,
  member_id TEXT NOT NULL,
  task_id TEXT NOT NULL,
  generation INTEGER NOT NULL CHECK (generation >= 1),
  home TEXT NOT NULL,
  PRIMARY KEY (room_id, member_id, task_id, generation)
);
CREATE TABLE IF NOT EXISTS router_claims (
  room_id TEXT NOT NULL,
  discussion TEXT NOT NULL,
  owner TEXT NOT NULL,
  expires_at INTEGER NOT NULL,
  PRIMARY KEY (room_id, discussion)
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
  room_id TEXT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE,
  authority TEXT NOT NULL,
  epoch INTEGER NOT NULL CHECK (epoch >= 1),
  revision INTEGER NOT NULL CHECK (revision >= 1),
  digest TEXT NOT NULL,
  record TEXT NOT NULL,
  disposition TEXT NOT NULL DEFAULT 'current' CHECK (disposition IN ('current', 'superseded', 'historical', 'invalid')),
  captured_at INTEGER NOT NULL,
  PRIMARY KEY (room_id, authority, epoch)
);
CREATE TABLE IF NOT EXISTS work_sends (
  room_id TEXT NOT NULL REFERENCES rooms(id) ON DELETE CASCADE,
  authority TEXT NOT NULL,
  epoch INTEGER NOT NULL CHECK (epoch >= 1),
  installation TEXT NOT NULL,
  route TEXT NOT NULL,
  revision INTEGER NOT NULL CHECK (revision >= 1),
  digest TEXT NOT NULL,
  record TEXT NOT NULL,
  status TEXT NOT NULL DEFAULT 'pending',
  disposition TEXT NOT NULL DEFAULT 'current' CHECK (disposition IN ('current', 'superseded', 'historical', 'invalid')),
  PRIMARY KEY (room_id, authority, epoch, installation)
);
CREATE TABLE IF NOT EXISTS work_invalid (
  id INTEGER PRIMARY KEY,
  source TEXT NOT NULL,
  room_id TEXT NOT NULL,
  revision INTEGER NOT NULL,
  digest TEXT NOT NULL,
  record TEXT NOT NULL,
  installation TEXT,
  route TEXT,
  status TEXT
);
CREATE INDEX IF NOT EXISTS rooms_listed ON rooms(updated_at DESC, id);
CREATE UNIQUE INDEX IF NOT EXISTS guest_files_in ON guest_files(scope, sha256) WHERE direction = 'in';
CREATE UNIQUE INDEX IF NOT EXISTS guest_files_out ON guest_files(scope, run_id, ordinal) WHERE direction = 'out';
CREATE INDEX IF NOT EXISTS guest_files_expiry ON guest_files(expires_at);
CREATE INDEX IF NOT EXISTS outbox_room ON outbox(room_id, acked, ordinal);
CREATE INDEX IF NOT EXISTS events_thread ON events(room_id, thread, seq) WHERE kind = 'message.user';
CREATE INDEX IF NOT EXISTS events_discussion ON events(room_id, discussion, seq) WHERE discussion != '';
CREATE INDEX IF NOT EXISTS events_task ON events(room_id, task, seq) WHERE task != '';
CREATE INDEX IF NOT EXISTS events_kind ON events(room_id, kind, seq);
CREATE INDEX IF NOT EXISTS tasks_status ON tasks(room_id, status, source_seq, created_at, id);
CREATE INDEX IF NOT EXISTS sessions_member ON sessions(room_id, member_id, seated_at);
CREATE INDEX IF NOT EXISTS threads_pending ON threads(room_id, user_seq, thread);
CREATE INDEX IF NOT EXISTS active_discussion ON active(room_id, discussion, seq);
CREATE INDEX IF NOT EXISTS attachments_room ON attachments(room_id, state, created_at);
CREATE INDEX IF NOT EXISTS attachments_expiry ON attachments(expires_at);
CREATE INDEX IF NOT EXISTS attachments_event ON attachments(room_id, event_id);
CREATE INDEX IF NOT EXISTS owed_due ON owed(held, next_at, created_at);
CREATE TRIGGER IF NOT EXISTS work_budget_insert BEFORE INSERT ON work WHEN (
  ((` + workSize + `) > (` + workKept + `) AND (` + workTotal + `) - (` + workKept + `) + (` + workSize + `) > ` + workBytes + `)
  OR ((SELECT COUNT(*) FROM work WHERE ` + workKey + `) = 0 AND ((` + workTotal + `) > ` + workBytes + ` OR (` + workRows + `) + 1 > ` +
	workCount + `)))
BEGIN SELECT RAISE(ABORT, 'The room work records are full.'); END;
CREATE TRIGGER IF NOT EXISTS work_budget_update BEFORE UPDATE ON work WHEN
  (` + workSize + `) > (` + workOld + `) AND (` + workTotal + `) - (` + workOld + `) + (` + workSize + `) > ` + workBytes + `
BEGIN SELECT RAISE(ABORT, 'The room work records are full.'); END;
CREATE TRIGGER IF NOT EXISTS work_immutable BEFORE UPDATE ON work WHEN NEW.room_id != OLD.room_id OR NEW.authority != OLD.authority
  OR NEW.epoch != OLD.epoch OR (OLD.disposition != 'current' AND (NEW.record != OLD.record OR NEW.revision != OLD.revision
  OR NEW.digest != OLD.digest OR NEW.disposition != OLD.disposition))
BEGIN SELECT RAISE(ABORT, 'A room work record from an earlier host never changes.'); END;
CREATE TRIGGER IF NOT EXISTS work_delete BEFORE DELETE ON work WHEN OLD.disposition != 'current' AND EXISTS (SELECT 1 FROM rooms
  WHERE id = OLD.room_id AND disbanded_at IS NULL)
BEGIN SELECT RAISE(ABORT, 'A room work record from an earlier host never changes.'); END;
CREATE TRIGGER IF NOT EXISTS work_replace BEFORE INSERT ON work WHEN EXISTS (SELECT 1 FROM work p WHERE p.room_id = NEW.room_id
  AND p.authority = NEW.authority AND p.epoch = NEW.epoch AND p.disposition != 'current')
BEGIN SELECT RAISE(ABORT, 'A room work record from an earlier host never changes.'); END;
CREATE TRIGGER IF NOT EXISTS work_sends_budget_insert BEFORE INSERT ON work_sends WHEN (
  ((` + sendSize + `) > (` + sendKept + `) AND (` + workTotal + `) - (` + sendKept + `) + (` + sendSize + `) > ` + workBytes + `)
  OR ((SELECT COUNT(*) FROM work_sends WHERE ` + sendKey + `) = 0 AND ((` + workTotal + `) > ` + workBytes + ` OR (` + workRows +
	`) + 1 > ` + workCount + `)))
BEGIN SELECT RAISE(ABORT, 'The room work records are full.'); END;
CREATE TRIGGER IF NOT EXISTS work_sends_budget_update BEFORE UPDATE ON work_sends WHEN
  (` + sendSize + `) > (` + sendOld + `) AND (` + workTotal + `) - (` + sendOld + `) + (` + sendSize + `) > ` + workBytes + `
BEGIN SELECT RAISE(ABORT, 'The room work records are full.'); END;
CREATE TRIGGER IF NOT EXISTS work_sends_immutable BEFORE UPDATE ON work_sends WHEN NEW.room_id != OLD.room_id
  OR NEW.authority != OLD.authority OR NEW.epoch != OLD.epoch OR (OLD.disposition != 'current' AND (NEW.record != OLD.record
  OR NEW.revision != OLD.revision OR NEW.digest != OLD.digest OR NEW.disposition != OLD.disposition))
BEGIN SELECT RAISE(ABORT, 'A room work record from an earlier host never changes.'); END;
CREATE TRIGGER IF NOT EXISTS work_sends_delete BEFORE DELETE ON work_sends WHEN OLD.disposition != 'current' AND EXISTS (SELECT 1
  FROM rooms WHERE id = OLD.room_id AND disbanded_at IS NULL)
BEGIN SELECT RAISE(ABORT, 'A room work record from an earlier host never changes.'); END;
CREATE TRIGGER IF NOT EXISTS work_sends_replace BEFORE INSERT ON work_sends WHEN EXISTS (SELECT 1 FROM work_sends p
  WHERE p.room_id = NEW.room_id AND p.authority = NEW.authority AND p.epoch = NEW.epoch AND p.installation = NEW.installation
  AND p.disposition != 'current')
BEGIN SELECT RAISE(ABORT, 'A room work record from an earlier host never changes.'); END;
CREATE TRIGGER IF NOT EXISTS work_sends_outcome BEFORE UPDATE ON work_sends WHEN OLD.disposition != 'current'
  AND (NEW.status != OLD.status OR NEW.route != OLD.route OR NEW.installation != OLD.installation)
BEGIN SELECT RAISE(ABORT, 'The delivery outcome for a room work record from an earlier host never changes.'); END;
CREATE TRIGGER IF NOT EXISTS work_authority AFTER UPDATE OF authority, epoch ON rooms BEGIN
  UPDATE work SET disposition = 'historical' WHERE room_id = NEW.id AND disposition = 'current'
    AND (authority != NEW.authority OR epoch != NEW.epoch);
  UPDATE work_sends SET disposition = CASE WHEN status = 'acked' THEN 'historical' ELSE 'superseded' END WHERE room_id = NEW.id
    AND disposition = 'current' AND (authority != NEW.authority OR epoch != NEW.epoch);
END;
CREATE TRIGGER IF NOT EXISTS work_invalid_insert BEFORE INSERT ON work_invalid
BEGIN SELECT RAISE(ABORT, 'Invalid room work evidence never changes.'); END;
CREATE TRIGGER IF NOT EXISTS work_invalid_update BEFORE UPDATE ON work_invalid
BEGIN SELECT RAISE(ABORT, 'Invalid room work evidence never changes.'); END;
CREATE TRIGGER IF NOT EXISTS work_invalid_delete BEFORE DELETE ON work_invalid
BEGIN SELECT RAISE(ABORT, 'Invalid room work evidence never changes.'); END;
`

// workBytes and workCount bound the work tables together: 4 MiB over every work record kept, and 512 rows. A record grows only while
// the total stays within the bytes, and a new record also needs a row free
const (
	workBytes = "4194304"
	workCount = "512"
)

// The work triggers measure each row the way the bound counts it: 20 bytes, then the bytes of every column a work record keeps. workSize,
// workOld and workKept size a row in the work table, sendSize, sendOld and sendKept a row in the work_sends table, and workTotal and
// workRows add up all three work tables
const (
	workSize = "20 + COALESCE(length(CAST(NEW.room_id AS BLOB)), 0) + COALESCE(length(CAST(NEW.revision AS BLOB)), 0) + " +
		"COALESCE(length(CAST(NEW.digest AS BLOB)), 0) + COALESCE(length(CAST(NEW.record AS BLOB)), 0) + " +
		"COALESCE(length(CAST(NEW.authority AS BLOB)), 0) + COALESCE(length(CAST(NEW.epoch AS BLOB)), 0)"
	workOld = "20 + COALESCE(length(CAST(OLD.room_id AS BLOB)), 0) + COALESCE(length(CAST(OLD.revision AS BLOB)), 0) + " +
		"COALESCE(length(CAST(OLD.digest AS BLOB)), 0) + COALESCE(length(CAST(OLD.record AS BLOB)), 0) + " +
		"COALESCE(length(CAST(OLD.authority AS BLOB)), 0) + COALESCE(length(CAST(OLD.epoch AS BLOB)), 0)"
	workKey  = "room_id = NEW.room_id AND authority = NEW.authority AND epoch = NEW.epoch"
	workKept = "COALESCE((SELECT " + workRow + " FROM work WHERE " + workKey + "), 0)"
	workRow  = "20 + COALESCE(length(CAST(room_id AS BLOB)), 0) + COALESCE(length(CAST(revision AS BLOB)), 0) + " +
		"COALESCE(length(CAST(digest AS BLOB)), 0) + COALESCE(length(CAST(record AS BLOB)), 0) + " +
		"COALESCE(length(CAST(authority AS BLOB)), 0) + COALESCE(length(CAST(epoch AS BLOB)), 0)"
	sendSize = workSize + " + COALESCE(length(CAST(NEW.installation AS BLOB)), 0) + COALESCE(length(CAST(NEW.route AS BLOB)), 0) + " +
		"COALESCE(length(CAST(NEW.status AS BLOB)), 0)"
	sendOld = workOld + " + COALESCE(length(CAST(OLD.installation AS BLOB)), 0) + COALESCE(length(CAST(OLD.route AS BLOB)), 0) + " +
		"COALESCE(length(CAST(OLD.status AS BLOB)), 0)"
	sendKey  = workKey + " AND installation = NEW.installation"
	sendKept = "COALESCE((SELECT " + sendRow + " FROM work_sends WHERE " + sendKey + "), 0)"
	sendRow  = workRow + " + COALESCE(length(CAST(installation AS BLOB)), 0) + COALESCE(length(CAST(route AS BLOB)), 0) + " +
		"COALESCE(length(CAST(status AS BLOB)), 0)"
	invalidRow = "20 + COALESCE(length(CAST(room_id AS BLOB)), 0) + COALESCE(length(CAST(revision AS BLOB)), 0) + " +
		"COALESCE(length(CAST(digest AS BLOB)), 0) + COALESCE(length(CAST(record AS BLOB)), 0) + " +
		"COALESCE(length(CAST(source AS BLOB)), 0) + COALESCE(length(CAST(installation AS BLOB)), 0) + " +
		"COALESCE(length(CAST(route AS BLOB)), 0) + COALESCE(length(CAST(status AS BLOB)), 0)"
	workTotal = "(SELECT COALESCE(SUM(" + workRow + "), 0) FROM work) + (SELECT COALESCE(SUM(" + sendRow + "), 0) FROM work_sends) + " +
		"(SELECT COALESCE(SUM(" + invalidRow + "), 0) FROM work_invalid)"
	workRows = "(SELECT COUNT(*) FROM work) + (SELECT COUNT(*) FROM work_sends) + (SELECT COUNT(*) FROM work_invalid)"
)
